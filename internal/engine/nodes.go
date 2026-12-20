package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/policy"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// forward plans or applies every node of the spec in dependency order,
// then deletes (or plans deleting) resources no longer in the spec.
func (r *runState) forward(ctx context.Context) {
	stored, err := r.e.Store.Resources(ctx, r.plan)
	if err != nil {
		r.errorf("load state: %v", err)
		return
	}
	byAddr := map[string]store.Resource{}
	for _, s := range stored {
		byAddr[s.Address] = s
	}
	status := walk(ctx, r.graph.Deps, r.par, func(ctx context.Context, addr string) error {
		release, err := r.slot(ctx)
		if err != nil {
			return err
		}
		defer release()
		return r.node(ctx, addr, byAddr)
	})
	for addr, st := range status {
		if st == StatusSkipped {
			r.result(&NodeResult{Address: addr, Action: "-", Status: StatusSkipped, Error: "a dependency failed"})
		}
	}

	// Orphans: in state, no longer in the spec. Data results are forgotten;
	// resources are destroyed, dependents first.
	orphans := map[string][]string{}
	orphanRes := map[string]store.Resource{}
	for _, s := range stored {
		if _, ok := r.graph.Deps[s.Address]; ok {
			continue
		}
		if s.Kind != store.NodeResource {
			if r.action == ActionApply {
				_ = r.e.Store.DeleteResource(context.WithoutCancel(ctx), r.plan, s.Address)
			}
			continue
		}
		orphanRes[s.Address] = s
		orphans[s.Address] = nil
	}
	for addr, s := range orphanRes {
		for _, d := range s.DependsOn {
			if _, ok := orphanRes[d]; ok {
				orphans[addr] = append(orphans[addr], d)
			}
		}
	}
	status = walk(ctx, reverse(orphans), r.par, func(ctx context.Context, addr string) error {
		return r.destroy(ctx, orphanRes[addr])
	})
	for addr, st := range status {
		if st == StatusSkipped {
			r.result(&NodeResult{Address: addr, Action: store.ActionDelete, Status: StatusSkipped, Error: "a dependent resource failed to delete"})
		}
	}
}

// node plans or applies one data source or resource.
func (r *runState) node(ctx context.Context, addr string, byAddr map[string]store.Resource) (err error) {
	start := time.Now()
	kind, name := splitAddr(addr)
	var n *Node
	if kind == "data" {
		n = r.spec.Data[name]
	} else {
		n = r.spec.Resources[name]
	}
	nr := &NodeResult{Address: addr, Type: n.Type, Status: StatusOK}
	defer func() {
		nr.Millis = time.Since(start).Milliseconds()
		if err != nil {
			nr.Status, nr.Error = StatusFailed, err.Error()
			r.logf("%s %s failed: %v", addr, nr.Action, err)
		} else {
			r.logf("%s %s %s", addr, nr.Action, nr.Status)
		}
		r.result(nr)
	}()

	key := ProviderKey(n)
	prov, _, err := r.provider(ctx, key)
	if err != nil {
		nr.Action = "configure"
		return err
	}
	var schema *tfplugin.Schema
	var ok bool
	if kind == "data" {
		schema, ok = prov.Schema().DataSources[n.Type]
	} else {
		schema, ok = prov.Schema().Resources[n.Type]
	}
	if !ok {
		nr.Action = "validate"
		return fmt.Errorf("provider %s has no %s type %q", key, map[bool]string{true: "data source", false: "resource"}[kind == "data"], n.Type)
	}
	b := schema.Block
	plugin := key
	if p, ok := r.spec.Providers[key]; ok && p.Plugin != "" {
		plugin = p.Plugin
	}
	if err := checkWriteOnly(WriteOnlyView(r.spec, n.Config), b, ""); err != nil {
		nr.Action = "validate"
		var le *LiteralError
		if errors.As(err, &le) {
			if in := r.spec.DefaultSource(n.Config, le.Path); in != "" {
				err = DefaultLiteral(le.Path, le.What, in)
			}
		}
		return fmt.Errorf("%s: %w", addr, err)
	}
	cfg, sens, err := r.evalConfig(ctx, n.Config, b, policy.Use{Sink: policy.SinkNode, Plugin: plugin})
	if err != nil {
		nr.Action = "validate"
		return err
	}
	r.mu.Lock()
	r.blocks[addr], r.sens[addr] = b, sens
	r.mu.Unlock()
	what := tfplugin.ValidateResource
	if kind == "data" {
		what = tfplugin.ValidateData
	}
	ds, err := prov.Validate(ctx, what, n.Type, cfg)
	if err == nil {
		err = ds.Err() // in-process providers report problems as diagnostics only
	}
	if err != nil {
		nr.Action, nr.Diagnostics = "validate", ds.String()
		return err
	}

	if kind == "data" {
		return r.readData(ctx, nr, prov, n, b, cfg, sens, key)
	}
	return r.resource(ctx, nr, prov, n, schema, cfg, sens, key, byAddr[addr])
}

// slot takes one unit of the budget shared by concurrent runs.
func (r *runState) slot(ctx context.Context) (func(), error) {
	if r.slots == nil {
		return func() {}, nil
	}
	select {
	case r.slots <- struct{}{}:
		return func() { <-r.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *runState) setValue(addr string, v cty.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[addr] = v
}

func (r *runState) readData(ctx context.Context, nr *NodeResult, prov tfplugin.Interface, n *Node, b *tfplugin.Block, cfg cty.Value, sens map[string]bool, key string) error {
	nr.Action = store.ActionRead
	if !cfg.IsWhollyKnown() {
		// Depends on values not known until apply.
		nr.Status = StatusPlanned
		r.setValue(nr.Address, cty.UnknownVal(b.ImpliedType()))
		return nil
	}
	if r.action == ActionPlan {
		// As Terraform does: a read that depends_on something changing
		// would see it as it is now, not as the apply leaves it.
		if d := r.pendingDep(n.DependsOn); d != "" {
			nr.Status = StatusPlanned
			nr.Diagnostics = "read deferred to apply: it depends on " + d + ", which has changes"
			r.setValue(nr.Address, cty.UnknownVal(b.ImpliedType()))
			return nil
		}
	}
	if IsReadOnly(ctx) {
		guard := r.e.DataGuard
		if guard == nil {
			guard = CheckData
		}
		if err := guard(ctx, key, n.Type, cfg); err != nil {
			return err
		}
	}
	res, err := prov.ReadData(ctx, n.Type, cfg)
	nr.Diagnostics = res.Diagnostics.String()
	if err != nil {
		return err
	}
	if st, fixed := unknownAsNull(res.State); fixed {
		res.State = st
		nr.Diagnostics = joinLines(nr.Diagnostics, "provider returned unknown values; recorded as null")
	}
	r.setValue(nr.Address, res.State)
	v := view(b, res.State, sens)
	nr.After = v
	c := store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: store.ActionRead, Status: StatusOK, After: jsonOf(v), Output: nr.Diagnostics}
	if r.action != ActionApply {
		_, err := r.addChange(ctx, c)
		return err
	}
	state, err := tfplugin.StateJSON(b, res.State)
	if err != nil {
		return err
	}
	return r.commit(ctx, nr.Address, &store.Resource{
		Plan: r.plan, Address: nr.Address, Kind: store.NodeData, Plugin: key, ProviderDecl: r.decl(key), Type: n.Type,
		State: string(state), View: string(jsonOf(v)), DependsOn: r.graph.Deps[nr.Address],
	}, c)
}

// prior loads a resource's stored state, upgraded to the current schema.
func (r *runState) prior(ctx context.Context, prov tfplugin.Interface, s store.Resource, b *tfplugin.Block) (cty.Value, error) {
	if s.Address == "" {
		return cty.NullVal(b.ImpliedType()), nil
	}
	up, err := prov.Upgrade(ctx, s.Type, s.SchemaVersion, []byte(s.State))
	if err != nil {
		return cty.NilVal, fmt.Errorf("upgrade stored state: %w", err)
	}
	return up.State, nil
}

func (r *runState) resource(ctx context.Context, nr *NodeResult, prov tfplugin.Interface, n *Node, schema *tfplugin.Schema,
	cfg cty.Value, sens map[string]bool, key string, stored store.Resource) error {
	b := schema.Block
	lc := n.lifecycle()
	if err := r.cleanDeposed(ctx, stored, nr); err != nil {
		nr.Action = store.ActionDelete
		return err
	}
	if r.action != ActionPlan {
		stored.Deposed = "" // cleared in the store; a later commit must not write it back
	}
	protected := stored.Protected || lc.PreventDestroy
	typeChange := ""
	var typeOld *replaceCtx // the object of the old type, replaced below
	if stored.Address != "" && (stored.Type != n.Type || stored.Plugin != key) {
		// The node changed type or provider: the old object is replaced
		// by one of the new type, once that one plans cleanly.
		if protected {
			nr.Action = store.ActionReplace
			return errProtected(nr.Address, "replace")
		}
		// Shown as a replace in plans and applies alike, and checked
		// against a preview before the old object is touched.
		typeChange = fmt.Sprintf("replaced because it changed from %s (%s) to %s (%s)", stored.Type, stored.Plugin, n.Type, key)
		if r.action == ActionApply {
			if err := r.expected(nr.Address, store.ActionReplace); err != nil {
				nr.Action = store.ActionReplace
				return err
			}
			old, err := r.replaceCtxFor(ctx, stored)
			if err != nil {
				nr.Action = store.ActionReplace
				return err
			}
			old.nr = nr
			typeOld = old
		}
		stored = store.Resource{}
	}
	prior, err := r.prior(ctx, prov, stored, b)
	if err != nil {
		nr.Action = store.ActionUpdate
		return err
	}
	private := stored.Private
	// Refresh: plan against the object as it is now, so changes made
	// outside mcpd are seen and a deleted object is created again.
	refreshed := false
	// A tainted object is read too: if it is gone, a plain create.
	if r.refreshFirst && !prior.IsNull() {
		rr, err := prov.Read(ctx, n.Type, prior, private)
		if err != nil {
			nr.Action, nr.Diagnostics = store.ActionRead, rr.Diagnostics.String()
			return fmt.Errorf("refresh: %w", err)
		}
		if rr.State.IsNull() {
			nr.Diagnostics = "the object no longer exists; it will be created"
			// The row stays until the new object is committed: if the
			// create fails, its protection and settings are not lost.
			stored = store.Resource{}
		}
		refreshed = !rr.State.RawEquals(prior)
		prior, private = rr.State, rr.Private
	}
	cfg = ignoreChanges(b, cfg, prior, lc.IgnoreChanges)
	pr, err := prov.Plan(ctx, n.Type, prior, cfg, private)
	if err == nil {
		r.mu.Lock()
		if r.planned == nil {
			r.planned = map[string][2]cty.Value{}
		}
		r.planned[nr.Address] = [2]cty.Value{prior, pr.Planned}
		r.mu.Unlock()
	}
	nr.Diagnostics = joinLines(nr.Diagnostics, pr.Diagnostics.String())
	replace := stored.Tainted || needsReplace(prior, pr)
	if t := r.triggered(lc.ReplaceTriggeredBy); t != "" && !prior.IsNull() && !replace {
		replace = true
		nr.Diagnostics = joinLines(nr.Diagnostics, "replaced because "+t+" changed (replace_triggered_by)")
	}
	switch {
	case typeChange != "":
		nr.Action = store.ActionReplace
		nr.Diagnostics = joinLines(nr.Diagnostics, typeChange)
	case prior.IsNull():
		nr.Action = store.ActionCreate
	case replace:
		nr.Action = store.ActionReplace
	case err == nil && pr.Planned.RawEquals(prior):
		nr.Action = store.ActionNoop
	default:
		nr.Action = store.ActionUpdate
	}
	if err != nil {
		return err
	}
	if nr.Action == store.ActionReplace && protected {
		return errProtected(nr.Address, "replace")
	}
	if r.action == ActionPlan && nr.Action == store.ActionReplace && !prior.IsNull() {
		// Show the new object as apply will create it: planned from
		// nothing, not against the object it replaces, so values the
		// provider keeps from state (an id under UseStateForUnknown) show
		// as unknown and the nodes that use them are planned to change.
		cp, err := prov.Plan(ctx, n.Type, cty.NullVal(b.ImpliedType()), cfg, nil)
		nr.Diagnostics = joinLines(nr.Diagnostics, cp.Diagnostics.String())
		if err != nil {
			return err
		}
		pr.Planned = cp.Planned
		r.mu.Lock()
		r.planned[nr.Address] = [2]cty.Value{prior, cp.Planned}
		r.mu.Unlock()
	}
	if err := r.expected(nr.Address, nr.Action); err != nil {
		return err
	}
	before := view(b, prior, sens)
	if !prior.IsNull() {
		nr.Before = before
	}

	if r.action == ActionPlan {
		nr.After = view(b, pr.Planned, sens)
		if nr.Action == store.ActionNoop {
			r.setValue(nr.Address, prior)
			return nil
		}
		nr.Status = StatusPlanned
		r.setValue(nr.Address, pr.Planned)
		_, err := r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: nr.Action,
			Status: StatusPlanned, Before: jsonOf(nr.Before), After: jsonOf(nr.After), Output: nr.Diagnostics})
		return err
	}

	if nr.Action == store.ActionNoop {
		r.setValue(nr.Address, prior)
		if lc.PreventDestroy && !stored.Protected && stored.Address != "" {
			if err := r.e.Store.SetProtected(context.WithoutCancel(ctx), r.plan, nr.Address, true); err != nil {
				return err
			}
			stored.Protected = true
		}
		if refreshed && stored.Address != "" {
			// Nothing to change, but the refreshed state is newer.
			return r.saveRefreshed(ctx, nr, b, schema.Version, stored, prior, private, sens)
		}
		return nil
	}
	planned := pr.Planned
	private = pr.Private
	var deposed *replaceCtx // create_before_destroy: the old object, deleted after the create
	if typeOld != nil {
		// The new type planned cleanly (above): now the old object goes,
		// before the create or, with create_before_destroy, after it.
		if lc.CreateBeforeDestroy {
			deposed = typeOld
		} else {
			if err := r.destroyWith(ctx, store.Resource{}, typeOld); err != nil {
				return err
			}
			_ = r.e.Store.DeleteResource(context.WithoutCancel(ctx), r.plan, nr.Address)
		}
	}
	if nr.Action == store.ActionReplace && !prior.IsNull() {
		old := &replaceCtx{prov: prov, typ: n.Type, prior: prior, private: stored.Private, b: b, sens: sens, nr: nr,
			plugin: key, decl: r.decl(key), version: schema.Version}
		if lc.CreateBeforeDestroy {
			deposed = old
		} else {
			if err := r.destroyWith(ctx, store.Resource{}, old); err != nil {
				return err
			}
			// The old object is gone: forget it now, so a failed create below
			// does not leave state pointing at it.
			if stored.Address != "" {
				_ = r.e.Store.DeleteResource(context.WithoutCancel(ctx), r.plan, nr.Address)
			}
		}
		prior = cty.NullVal(b.ImpliedType())
		cp, err := prov.Plan(ctx, n.Type, prior, cfg, nil)
		if err != nil {
			_, _ = r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: nr.Action,
				Status: StatusFailed, Before: jsonOf(nr.Before), Output: nr.Diagnostics, Error: err.Error()})
			return err
		}
		planned, private = cp.Planned, cp.Private
	}
	res, applyErr := prov.Apply(ctx, n.Type, prior, planned, cfg, private)
	if d := res.Diagnostics.String(); d != "" {
		nr.Diagnostics = joinLines(nr.Diagnostics, d)
	}
	if applyErr != nil && (res.State == cty.NilVal || res.State.IsNull()) {
		_, _ = r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: nr.Action,
			Status: StatusFailed, Before: jsonOf(nr.Before), Output: nr.Diagnostics, Error: applyErr.Error()})
		return applyErr
	}
	if st, fixed := unknownAsNull(res.State); fixed {
		res.State = st
		nr.Diagnostics = joinLines(nr.Diagnostics, "provider returned unknown values in new state; recorded as null")
	}
	// A create that failed part way leaves a possibly broken object:
	// keep it, tainted, so the next apply replaces it.
	tainted := applyErr != nil && prior.IsNull()
	// Providers may return partial state with an error: keep it, as
	// Terraform does, so the object is not lost.
	state, err := tfplugin.StateJSON(b, res.State)
	if err != nil {
		return errors.Join(applyErr, err)
	}
	after := view(b, res.State, sens)
	nr.After = after
	depRec := ""
	if deposed != nil {
		if applyErr == nil {
			// The old object is deleted only once the replacement is
			// recorded, with the old one noted as deposed (below).
			if depRec, err = deposed.record(); err != nil {
				return err
			}
		} else {
			// The create failed part way and left a new object. Delete
			// it, so the old object and its state stay as they were.
			// The new object is of the new type and provider, which
			// differ from the old one's after a type change.
			partial := replaceCtx{prov: prov, typ: n.Type, prior: res.State, private: res.Private, b: b, sens: sens, nr: nr}
			if derr := r.destroyWith(ctx, store.Resource{}, &partial); derr == nil {
				_, _ = r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: nr.Action,
					Status: StatusFailed, Before: jsonOf(nr.Before), Output: nr.Diagnostics, Error: applyErr.Error()})
				return applyErr
			} else {
				// It could not be deleted: track it, tainted, so the next
				// apply replaces it; the old object is named for cleanup.
				applyErr = fmt.Errorf("%w; the partly created replacement could not be deleted (%v), so it is now recorded, tainted; the old object (%s) still exists: delete it by hand", applyErr, derr, idOf(deposed.prior))
			}
		}
	}
	c := store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: nr.Action, Status: StatusOK,
		Before: jsonOf(nr.Before), After: jsonOf(after), Output: nr.Diagnostics}
	if applyErr != nil {
		c.Status, c.Error = StatusFailed, applyErr.Error()
	}
	r.changed.Store(true) // the provider applied, wholly or in part
	err = r.commit(ctx, nr.Address, &store.Resource{
		Plan: r.plan, Address: nr.Address, Kind: store.NodeResource, Plugin: key, ProviderDecl: r.decl(key), Type: n.Type, SchemaVersion: schema.Version,
		State: string(state), View: string(jsonOf(after)), Private: res.Private, DependsOn: r.graph.Deps[nr.Address], Tainted: tainted,
		Protected: protected, Deposed: depRec,
		Author: r.author.Label(), // this run changed its configuration or target
	}, c)
	if err != nil {
		// The provider made the change but it is not recorded: say what
		// to do, or the next apply makes another one.
		err = fmt.Errorf("%s was changed (id %s) but could not be recorded: %w; if it is missing from state, adopt it with mcpd plan import %s %s %s",
			nr.Address, idOf(res.State), err, r.plan, strings.TrimPrefix(nr.Address, "resource."), idOf(res.State))
		r.logf("%v", err)
		return errors.Join(applyErr, err)
	}
	if applyErr != nil {
		return applyErr
	}
	r.setValue(nr.Address, res.State)
	if depRec != "" {
		if err := r.destroyWith(ctx, store.Resource{}, deposed); err != nil {
			return fmt.Errorf("created the replacement, but deleting the old object (%s) failed; the next apply tries again: %w", idOf(deposed.prior), err)
		}
		if err := r.e.Store.ClearDeposed(context.WithoutCancel(ctx), r.plan, nr.Address); err != nil {
			return err
		}
	}
	return nil
}

// needsReplace keeps only the provider's requires-replace paths whose
// value actually changes between prior and planned, as Terraform does.
func needsReplace(prior cty.Value, pr tfplugin.PlanResult) bool {
	if prior.IsNull() || len(pr.RequiresReplace) == 0 {
		return false
	}
	for _, path := range pr.RequiresReplace {
		a, errA := tfplugin.GetAttr(prior, path)
		b, errB := tfplugin.GetAttr(pr.Planned, path)
		if errA != nil || errB != nil || !b.IsWhollyKnown() || !a.RawEquals(b) {
			return true
		}
	}
	return false
}

// saveRefreshed records state that changed on refresh when no apply
// follows.
func (r *runState) saveRefreshed(ctx context.Context, nr *NodeResult, b *tfplugin.Block, version int64, s store.Resource, v cty.Value, private []byte, sens map[string]bool) error {
	if r.action != ActionApply {
		return nil
	}
	v, _ = unknownAsNull(v)
	state, err := tfplugin.StateJSON(b, v)
	if err != nil {
		return err
	}
	after := view(b, v, sens)
	before := store.JSON(s.View)
	s.State, s.View, s.Private, s.SchemaVersion = string(state), string(jsonOf(after)), private, version
	return r.commit(ctx, s.Address, &s, store.Change{Run: r.run, Plan: r.plan, Address: s.Address,
		Action: store.ActionRead, Status: StatusOK, Before: before, After: jsonOf(after), Output: nr.Diagnostics})
}

// replaceCtx carries the old object of a resource being replaced.
type replaceCtx struct {
	prov    tfplugin.Interface
	typ     string
	prior   cty.Value
	private []byte
	b       *tfplugin.Block
	sens    map[string]bool
	nr      *NodeResult
	plugin  string // provider key and declaration, to record it as deposed
	decl    string
	version int64
}

// deposedRec is a replaced object kept until it is deleted.
type deposedRec struct {
	Plugin        string `json:"plugin"`
	ProviderDecl  string `json:"provider_decl,omitempty"`
	Type          string `json:"type"`
	SchemaVersion int64  `json:"schema_version"`
	State         string `json:"state"`
	Private       []byte `json:"private,omitempty"`
}

// record is rc as a deposed record.
func (rc *replaceCtx) record() (string, error) {
	state, err := tfplugin.StateJSON(rc.b, rc.prior)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(deposedRec{Plugin: rc.plugin, ProviderDecl: rc.decl, Type: rc.typ, SchemaVersion: rc.version, State: string(state), Private: rc.private})
	return string(b), err
}

// cleanDeposed deletes the object a create_before_destroy left behind
// (the run that replaced it stopped, or its delete failed), then forgets
// it. Planning only reports it.
func (r *runState) cleanDeposed(ctx context.Context, s store.Resource, nr *NodeResult) error {
	if s.Deposed == "" {
		return nil
	}
	var d deposedRec
	if err := json.Unmarshal([]byte(s.Deposed), &d); err != nil {
		return fmt.Errorf("deposed object of %s: %w", s.Address, err)
	}
	old := store.Resource{Plan: s.Plan, Address: s.Address, Plugin: d.Plugin, ProviderDecl: d.ProviderDecl, Type: d.Type,
		SchemaVersion: d.SchemaVersion, State: d.State, Private: d.Private}
	if r.action == ActionPlan {
		nr.Diagnostics = joinLines(nr.Diagnostics, fmt.Sprintf("the object it replaced (%s) is still to be deleted", idOfJSON(d.State)))
		return nil
	}
	// Deleted as a replacement's old object: the row is the replacement's.
	rc, err := r.replaceCtxFor(ctx, old)
	if err == nil {
		err = r.destroyWith(ctx, store.Resource{}, rc)
	}
	if err != nil {
		return fmt.Errorf("the object it replaced earlier (%s) could not be deleted: %w", idOfJSON(d.State), err)
	}
	r.changed.Store(true)
	_, _ = r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: s.Address, Action: store.ActionDelete, Status: StatusOK,
		Before: store.JSON(d.State), Output: "deleted the object replaced earlier (create_before_destroy)"})
	return r.e.Store.ClearDeposed(context.WithoutCancel(ctx), r.plan, s.Address)
}

// destroy deletes (or plans deleting) a stored resource and reports it.
func (r *runState) destroy(ctx context.Context, s store.Resource) (err error) {
	start := time.Now()
	nr := &NodeResult{Address: s.Address, Type: s.Type, Action: store.ActionDelete, Status: StatusOK}
	if s.View != "" {
		nr.Before = rawJSON(s.View)
	}
	defer func() {
		nr.Millis = time.Since(start).Milliseconds()
		if err != nil {
			nr.Status, nr.Error = StatusFailed, err.Error()
			r.logf("%s delete failed: %v", s.Address, err)
		} else {
			r.logf("%s delete %s", s.Address, nr.Status)
		}
		r.result(nr)
	}()
	if r.protected(s) {
		return errProtected(s.Address, "delete")
	}
	// An object a create_before_destroy replaced goes first: deleting the
	// row would lose track of it.
	if err := r.cleanDeposed(ctx, s, nr); err != nil {
		return err
	}
	// Refresh first: an object already deleted outside mcpd is only
	// forgotten, rather than sent a delete the provider may refuse.
	var rc *replaceCtx
	if r.refreshFirst {
		var err error
		if rc, err = r.replaceCtxFor(ctx, s); err != nil {
			return err
		}
		rr, err := rc.prov.Read(ctx, rc.typ, rc.prior, rc.private)
		if err != nil {
			nr.Diagnostics = rr.Diagnostics.String()
			return fmt.Errorf("refresh: %w", err)
		}
		if rr.State.IsNull() {
			// A change of its own (state loses a row), so front ends that
			// skip no-op plans still commit it.
			nr.Action = store.ActionForget
			if err := r.expected(s.Address, store.ActionForget); err != nil {
				return err
			}
			if r.action == ActionPlan {
				nr.Status = StatusPlanned
				nr.Diagnostics = "already deleted outside mcpd; it will be removed from state"
				_, err := r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: s.Address, Action: store.ActionForget,
					Status: StatusPlanned, Before: store.JSON(s.View), Output: nr.Diagnostics})
				return err
			}
			nr.Diagnostics = "already deleted outside mcpd; removed from state"
			r.changed.Store(true)
			return r.commit(ctx, s.Address, nil, store.Change{Run: r.run, Plan: r.plan, Address: s.Address,
				Action: store.ActionForget, Status: StatusOK, Before: store.JSON(s.View), Output: nr.Diagnostics})
		}
		rc.prior, rc.private = rr.State, rr.Private
	}
	if err := r.expected(s.Address, store.ActionDelete); err != nil {
		return err
	}
	if r.action == ActionPlan {
		nr.Status = StatusPlanned
		_, err := r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: s.Address, Action: store.ActionDelete,
			Status: StatusPlanned, Before: store.JSON(s.View)})
		return err
	}
	return r.destroyWith(ctx, s, rc)
}

// destroyWith deletes a stored resource, or the old object of a resource
// being replaced (rc). Stored deletions commit the state removal and the
// change in one transaction.
// replaceCtxFor loads a stored object with its own provider and schema.
func (r *runState) replaceCtxFor(ctx context.Context, s store.Resource) (*replaceCtx, error) {
	prov, _, err := r.provider(ctx, s.Plugin)
	if err != nil {
		return nil, err
	}
	schema, ok := prov.Schema().Resources[s.Type]
	if !ok {
		return nil, fmt.Errorf("provider %s has no resource type %q", s.Plugin, s.Type)
	}
	prior, err := r.prior(ctx, prov, s, schema.Block)
	if err != nil {
		return nil, err
	}
	return &replaceCtx{prov: prov, typ: s.Type, prior: prior, private: s.Private, b: schema.Block,
		plugin: s.Plugin, decl: s.ProviderDecl, version: schema.Version}, nil
}

func (r *runState) destroyWith(ctx context.Context, s store.Resource, rc *replaceCtx) error {
	if rc == nil {
		var err error
		if rc, err = r.replaceCtxFor(ctx, s); err != nil {
			return err
		}
	}
	null := cty.NullVal(rc.b.ImpliedType())
	dp, err := rc.prov.Plan(ctx, rc.typ, rc.prior, null, rc.private)
	if err != nil {
		return err
	}
	res, err := rc.prov.Apply(ctx, rc.typ, rc.prior, dp.Planned, null, dp.Private)
	if rc.nr != nil {
		rc.nr.Diagnostics = joinLines(rc.nr.Diagnostics, res.Diagnostics.String())
	}
	if err != nil {
		if s.Address != "" {
			_, _ = r.addChange(ctx, store.Change{Run: r.run, Plan: r.plan, Address: s.Address, Action: store.ActionDelete,
				Status: StatusFailed, Before: store.JSON(s.View), Output: res.Diagnostics.String(), Error: err.Error()})
		}
		return err
	}
	r.changed.Store(true)
	if s.Address == "" {
		return nil // replacement: the create that follows commits
	}
	return r.commit(ctx, s.Address, nil, store.Change{Run: r.run, Plan: r.plan, Address: s.Address,
		Action: store.ActionDelete, Status: StatusOK, Before: store.JSON(s.View), Output: res.Diagnostics.String()})
}

// destroyAll deletes every resource of the plan, dependents first.
func (r *runState) destroyAll(ctx context.Context) {
	stored, err := r.e.Store.Resources(ctx, r.plan)
	if err != nil {
		r.errorf("load state: %v", err)
		return
	}
	res := map[string]store.Resource{}
	deps := map[string][]string{}
	for _, s := range stored {
		if s.Kind != store.NodeResource {
			_ = r.e.Store.DeleteResource(context.WithoutCancel(ctx), r.plan, s.Address)
			continue
		}
		res[s.Address] = s
	}
	for addr, s := range res {
		deps[addr] = nil
		for _, d := range s.DependsOn {
			if _, ok := res[d]; ok {
				deps[addr] = append(deps[addr], d)
			}
		}
	}
	status := walk(ctx, reverse(deps), r.par, func(ctx context.Context, addr string) error { return r.destroy(ctx, res[addr]) })
	for addr, st := range status {
		if st == StatusSkipped {
			r.result(&NodeResult{Address: addr, Type: res[addr].Type, Action: store.ActionDelete, Status: StatusSkipped,
				Error: "a dependent resource failed to delete"})
		}
	}
}

// refreshAll re-reads every resource from its provider, in parallel.
func (r *runState) refreshAll(ctx context.Context) {
	stored, err := r.e.Store.Resources(ctx, r.plan)
	if err != nil {
		r.errorf("load state: %v", err)
		return
	}
	res := map[string]store.Resource{}
	deps := map[string][]string{}
	for _, s := range stored {
		if s.Kind == store.NodeResource {
			res[s.Address], deps[s.Address] = s, nil
		}
	}
	walk(ctx, deps, r.par, func(ctx context.Context, addr string) error { return r.refresh(ctx, res[addr]) })
}

func (r *runState) refresh(ctx context.Context, s store.Resource) (err error) {
	start := time.Now()
	nr := &NodeResult{Address: s.Address, Type: s.Type, Action: store.ActionRead, Status: StatusOK, Before: rawJSON(s.View)}
	defer func() {
		nr.Millis = time.Since(start).Milliseconds()
		if err != nil {
			nr.Status, nr.Error = StatusFailed, err.Error()
		}
		r.result(nr)
	}()
	prov, _, err := r.provider(ctx, s.Plugin)
	if err != nil {
		return err
	}
	schema, ok := prov.Schema().Resources[s.Type]
	if !ok {
		return fmt.Errorf("provider %s has no resource type %q", s.Plugin, s.Type)
	}
	b := schema.Block
	prior, err := r.prior(ctx, prov, s, b)
	if err != nil {
		return err
	}
	rr, err := prov.Read(ctx, s.Type, prior, s.Private)
	nr.Diagnostics = rr.Diagnostics.String()
	if err != nil {
		return err
	}
	sens := sensitiveFromView(s.View)
	for name, a := range b.Attributes {
		if a.Sensitive {
			sens[name] = true
		}
	}
	c := store.Change{Run: r.run, Plan: r.plan, Address: s.Address, Action: store.ActionRead, Status: StatusOK,
		Before: store.JSON(s.View), Output: nr.Diagnostics}
	if rr.State.IsNull() {
		if s.Deposed != "" {
			// The row also tracks the object a create_before_destroy
			// replaced: dropping it would leave that object untracked.
			// The next apply deletes it, then creates this one again.
			nr.Diagnostics = joinLines(nr.Diagnostics, "the object no longer exists; kept in state until the object it replaced is deleted (next apply)")
			c.Output = nr.Diagnostics
			_, err := r.addChange(ctx, c)
			return err
		}
		nr.Diagnostics = joinLines(nr.Diagnostics, "the object no longer exists; removed from state")
		c.Output = nr.Diagnostics
		return r.commit(ctx, s.Address, nil, c)
	}
	rr.State, _ = unknownAsNull(rr.State)
	state, err := tfplugin.StateJSON(b, rr.State)
	if err != nil {
		return err
	}
	after := view(b, rr.State, sens)
	nr.After, c.After = after, jsonOf(after)
	s.State, s.View, s.Private, s.SchemaVersion = string(state), string(c.After), rr.Private, schema.Version
	return r.commit(ctx, s.Address, &s, c)
}

// outputs evaluates the spec's outputs against the applied values.
func (r *runState) outputs(ctx context.Context) map[string]any {
	out := map[string]any{}
	for name, o := range r.spec.Outputs {
		v, err := Eval(o.Value, r.resolver(ctx, policy.Use{Sink: policy.SinkOutput}))
		if err != nil {
			r.errorf("output %s: %v", name, err)
			continue
		}
		uv, pvm := v.UnmarkDeepWithPaths()
		if o.Type != "" {
			// Checked as an input is: converted to the declared type.
			cv, err := (&Input{Type: o.Type}).Convert(uv)
			if err != nil {
				r.errorf("output %s: %v", name, err)
				continue
			}
			uv = cv
		}
		if o.Sensitive || len(pvm) > 0 {
			out[name] = tfplugin.Sensitive
			continue
		}
		out[name] = tfplugin.ToGo(uv)
	}
	return out
}

// expected refuses, in an apply with a preview, an action the preview
// did not show.
func (r *runState) expected(addr, action string) error {
	if r.expect == nil || (r.action != ActionApply && r.action != ActionDestroy) || action == store.ActionNoop {
		return nil // doing nothing never exceeds the preview
	}
	want, ok := r.expect[addr]
	if !ok {
		want = store.ActionNoop
	}
	if action == store.ActionForget && want == store.ActionDelete {
		return nil // deleted outside mcpd since the preview: only forgotten
	}
	if want != action {
		return fmt.Errorf("now planned to %s, but the preview showed %s; nothing was changed: run the command again", action, want)
	}
	return nil
}

// idOf returns an object's id attribute, for messages.
// idOfJSON is the id in a recorded state, or "unknown id".
func idOfJSON(state string) string {
	var m map[string]any
	if json.Unmarshal([]byte(state), &m) == nil && m["id"] != nil {
		return fmt.Sprint(m["id"])
	}
	return "unknown id"
}

func idOf(v cty.Value) string {
	v, _ = v.UnmarkDeep()
	if v.IsNull() || !v.IsKnown() || !v.Type().IsObjectType() || !v.Type().HasAttribute("id") {
		return "id unknown"
	}
	id := v.GetAttr("id")
	if id.IsNull() || !id.IsKnown() || id.Type() != cty.String {
		return "id unknown"
	}
	return id.AsString()
}

// pendingDep returns the first of deps (explicit depends_on) that this
// plan changes, or whose read was itself deferred to apply.
func (r *runState) pendingDep(deps []string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range deps {
		addr := d
		if ref, err := parseRef(d); err == nil {
			addr = ref.Address()
		}
		nr := r.results[addr]
		if nr == nil || nr.Status != StatusPlanned {
			continue
		}
		if nr.Action != store.ActionNoop {
			return addr
		}
	}
	return ""
}
