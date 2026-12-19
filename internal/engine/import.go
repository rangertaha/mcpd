package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/zclconf/go-cty/cty"
)

// ActionImport adopts an existing object into a plan.
const ActionImport = "import"

type importer interface {
	Import(ctx context.Context, typ, id string) ([]tfplugin.Imported, tfplugin.Diagnostics, error)
}

type unwrapper interface{ Unwrap() tfplugin.Interface }

// Import adopts the existing object id as resource name of plan: the
// provider imports and reads it, and its state is recorded so the next
// apply manages it instead of creating a new one. The resource must be
// declared in the plan; one inside a module is named MODULE/NAME. vars
// sets the plan's inputs, as for a run.
func (e *Engine) Import(ctx context.Context, plan, name, id string, given map[string]any) (*Report, error) {
	p, err := e.Store.GetPlan(ctx, plan)
	if err != nil {
		return nil, err
	}
	spec, err := e.Prepare(ctx, []byte(p.Spec))
	if err != nil {
		return nil, err
	}
	n, ok := spec.Resources[name]
	if !ok {
		return nil, fmt.Errorf("plan %s declares no resource %q; add it to the plan first", plan, name)
	}
	addr := "resource." + name
	g, err := spec.Graph()
	if err != nil {
		return nil, err
	}
	vars, err := variables(spec, given)
	if err != nil {
		return nil, err
	}
	run, err := e.Store.StartRun(ctx, plan, ActionImport)
	if err != nil {
		return nil, err
	}
	if err := e.Store.LockPlan(ctx, plan, run); err != nil {
		_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, StatusFailed, err.Error(), "", "")
		return nil, err
	}
	defer e.Store.UnlockPlan(context.WithoutCancel(ctx), plan, run)
	// Checked under the lock: an apply running meanwhile may have created
	// it, and the import would overwrite that object's state.
	if _, err := e.Store.GetResource(ctx, plan, addr); err == nil {
		err = fmt.Errorf("%s is already managed by plan %s", addr, plan)
		_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, StatusFailed, err.Error(), "", "")
		return nil, err
	}
	// The same object at another address (a module or resource renamed):
	// adopting it again would leave the old entry, and the next apply
	// would delete the object along with it.
	if other, err := e.trackedAt(ctx, plan, n.Type, id); err != nil || other != "" {
		if err == nil {
			err = fmt.Errorf("%s already tracks %s %q: importing it at %s too would have the next apply delete it with the old entry; keep the old address (moving state between addresses is not supported yet)", other, n.Type, id, addr)
		}
		_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, StatusFailed, err.Error(), "", "")
		return nil, err
	}
	ctx, stopKeepAlive := e.keepAlive(ctx, run)
	defer stopKeepAlive()
	start := time.Now()
	r := &runState{e: e, spec: spec, graph: g, plan: plan, run: run, action: ActionImport, vars: vars, par: 1,
		values: map[string]cty.Value{}, sens: map[string]map[string]bool{}, blocks: map[string]*tfplugin.Block{},
		provs: map[string]*provEntry{}, results: map[string]*NodeResult{}, used: map[string]any{}}
	defer r.releaseProviders()
	nr := &NodeResult{Address: addr, Type: n.Type, Action: ActionImport, Status: StatusOK}
	rep := &Report{Run: run, Plan: plan, Action: ActionImport, Status: StatusOK}
	err = r.importNode(ctx, n, nr, id)
	if err != nil {
		nr.Status, nr.Error = StatusFailed, err.Error()
		rep.Status = StatusFailed
	}
	nr.Millis = time.Since(start).Milliseconds()
	rep.Nodes, rep.Millis = []NodeResult{*nr}, nr.Millis
	rep.Summary = fmt.Sprintf("import %s %s: %s", addr, id, rep.Status)
	_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, rep.Status, rep.Summary, "", "")
	return rep, err
}

func (r *runState) importNode(ctx context.Context, n *Node, nr *NodeResult, id string) error {
	key := ProviderKey(n)
	prov, _, err := r.provider(ctx, key)
	if err != nil {
		return err
	}
	raw := prov
	for {
		u, ok := raw.(unwrapper)
		if !ok {
			break
		}
		raw = u.Unwrap()
	}
	imp, ok := raw.(importer)
	if !ok {
		return fmt.Errorf("provider %s does not support import", key)
	}
	schema, ok := prov.Schema().Resources[n.Type]
	if !ok {
		return fmt.Errorf("provider %s has no resource type %q", key, n.Type)
	}
	objs, ds, err := imp.Import(ctx, n.Type, id)
	nr.Diagnostics = ds.String()
	if err != nil {
		return err
	}
	var obj *tfplugin.Imported
	for i := range objs {
		if objs[i].Type == n.Type {
			obj = &objs[i]
			break
		}
	}
	if obj == nil {
		return fmt.Errorf("provider %s imported no %s for id %q", key, n.Type, id)
	}
	rr, err := prov.Read(ctx, n.Type, obj.State, obj.Private)
	nr.Diagnostics = joinLines(nr.Diagnostics, rr.Diagnostics.String())
	if err != nil {
		return err
	}
	if rr.State.IsNull() {
		return fmt.Errorf("%s %q does not exist", n.Type, id)
	}
	b := schema.Block
	v, _ := unknownAsNull(rr.State)
	state, err := tfplugin.StateJSON(b, v)
	if err != nil {
		return err
	}
	sens := map[string]bool{}
	for name, a := range b.Attributes {
		if a.Sensitive {
			sens[name] = true
		}
	}
	after := view(b, v, sens)
	nr.After = after
	return r.e.Store.Commit(context.WithoutCancel(ctx), r.plan, nr.Address, &store.Resource{
		Plan: r.plan, Address: nr.Address, Kind: store.NodeResource, Plugin: key, ProviderDecl: r.decl(key), Type: n.Type, SchemaVersion: schema.Version,
		State: string(state), View: string(jsonOf(after)), Private: rr.Private, DependsOn: r.graph.Deps[nr.Address],
		Protected: true, // imported objects existed before mcpd: protect them
	}, store.Change{Run: r.run, Plan: r.plan, Address: nr.Address, Action: ActionImport, Status: StatusOK, After: jsonOf(after), Output: nr.Diagnostics})
}

// trackedAt returns the address of a resource of type typ in plan whose
// recorded id is id, or "".
func (e *Engine) trackedAt(ctx context.Context, plan, typ, id string) (string, error) {
	res, err := e.Store.Resources(ctx, plan)
	if err != nil {
		return "", err
	}
	for _, r := range res {
		if r.Kind != store.NodeResource || r.Type != typ {
			continue
		}
		var st struct {
			ID any `json:"id"`
		}
		if json.Unmarshal([]byte(r.State), &st) == nil && st.ID != nil && fmt.Sprint(st.ID) == id {
			return r.Address, nil
		}
	}
	return "", nil
}
