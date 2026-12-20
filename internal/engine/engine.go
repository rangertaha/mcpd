package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/policy"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/runtime"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Actions.
const (
	ActionPlan    = "plan"    // preview: read data sources, plan resources, change nothing
	ActionApply   = "apply"   // converge: create, update, replace and delete
	ActionDestroy = "destroy" // delete every resource the plan manages
	ActionRefresh = "refresh" // re-read every resource from its provider
)

// sensitiveMark marks values that come from secrets or sensitive attributes.
const sensitiveMark = "sensitive"

// ProviderSource hands out configured providers. config builds the
// provider configuration once the provider's schema is known.
type ProviderSource interface {
	Acquire(ctx context.Context, plugin string, config func(*tfplugin.ProviderSchema) (cty.Value, error)) (tfplugin.Interface, store.Plugin, func(), error)
}

// ResolveFunc maps a plan's provider to the plugin reference to launch
// (such as aws@v6.2.0), installing and locking it if needed. decl is nil
// when the plan uses the provider without declaring it.
type ResolveFunc func(ctx context.Context, plan, plugin string, decl *Provider) (string, error)

// SecretFunc resolves a secret reference on behalf of a plugin.
// It reads who asks from ctx (actor.From) and refuses what they may not
// read.
type SecretFunc func(ctx context.Context, use policy.Use, ref string) (string, error)

// Engine executes plans.
type Engine struct {
	Store     *store.Store
	Providers ProviderSource
	Secret    SecretFunc
	// Active returns every secret value in use anywhere (plugin env,
	// headers, hosts); scrub hides them too, since a provider can echo a
	// credential the run never resolved itself.
	Active func() []string
	// Hold marks a run in progress for the active set: secrets replaced
	// during the run stay scrubbed until it ends.
	Hold    func() (release func())
	Resolve ResolveFunc // optional
	// DataGuard vets data sources for read-only callers (default CheckData).
	DataGuard   DataGuardFunc
	Parallelism int // default 10
	HistoryRuns int // runs kept per plan; 0 keeps all
}

// Options controls one execution.
type Options struct {
	Action      string
	Variables   map[string]any // override the spec's variable defaults
	Parallelism int
	// NoRefresh skips reading each resource from its provider before
	// planning. Faster, but changes made outside mcpd go unnoticed.
	NoRefresh bool
	// OnStart, if set, is called with the run id once the run is recorded.
	OnStart func(run int64)
	// Slots, if set, is a budget shared by concurrent runs: each provider
	// operation holds one slot.
	Slots chan struct{}
	// Spec, if set, is planned or applied instead of the stored spec (the
	// plan must exist): previewing a change before it is saved.
	Spec []byte
	// SwapFrom, with Spec, saves Spec as the plan's spec once the run
	// holds the plan's lock, if the stored spec is still SwapFrom; the
	// run fails, changing nothing, if not. A previewed change is saved
	// and applied as one step: if the run fails having changed nothing,
	// SwapFrom goes back, still under the lock.
	SwapFrom *string
	// Expect, if set, is the action previewed for each node (address ->
	// action). An apply refuses to act on a node whose planned action
	// differs, so nothing runs that the caller did not see.
	Expect map[string]string
	// Version, if set, runs the plan only at this version: the run is
	// refused if the stored plan has moved on, when read or once locked.
	Version int64
	// ReadOnly runs for a read-only caller, as if ctx were marked with
	// ReadOnly (for runs started on another context, like queued jobs).
	ReadOnly bool
	// Actor is who runs the plan, as if ctx carried it (actor.With):
	// secrets resolve by its rights. With neither, agent rights apply.
	Actor actor.Actor
}

// NodeResult is what happened to one node.
type NodeResult struct {
	Address     string `json:"address"`
	Type        string `json:"type,omitempty"`
	Action      string `json:"action"`
	Status      string `json:"status"`
	Before      any    `json:"before,omitempty"`
	After       any    `json:"after,omitempty"`
	Diagnostics string `json:"diagnostics,omitempty"`
	Error       string `json:"error,omitempty"`
	Millis      int64  `json:"ms"`
}

// Report is the result of one execution, returned to the agent in full.
type Report struct {
	Run     int64          `json:"run"`
	Plan    string         `json:"plan"`
	Action  string         `json:"action"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Millis  int64          `json:"ms"`
	Nodes   []NodeResult   `json:"nodes"`
	Outputs map[string]any `json:"outputs,omitempty"`
	Errors  []string       `json:"errors,omitempty"`
	// Changed reports whether the run changed any infrastructure: an
	// apply or a delete went through, wholly or in part.
	Changed bool `json:"changed,omitempty"`
}

// Execute runs action on the stored plan name.
func (e *Engine) Execute(ctx context.Context, name string, o Options) (*Report, error) {
	switch o.Action {
	case ActionPlan, ActionApply, ActionDestroy, ActionRefresh:
	default:
		return nil, fmt.Errorf("unknown action %q (want plan, apply, destroy or refresh)", o.Action)
	}
	if o.ReadOnly {
		ctx = ReadOnly(ctx)
	}
	if o.Actor != (actor.Actor{}) {
		ctx = actor.With(ctx, o.Actor)
	}
	if IsReadOnly(ctx) && o.Action != ActionPlan {
		return nil, fmt.Errorf("%w: %s changes state; only plan is allowed", ErrReadOnly, o.Action)
	}
	p, err := e.Store.GetPlan(ctx, name)
	if err != nil {
		return nil, err
	}
	if o.Version != 0 && p.Version != o.Version {
		return nil, fmt.Errorf("%w: plan %s is at version %d, not %d", store.ErrPlanChanged, name, p.Version, o.Version)
	}
	raw := []byte(p.Spec)
	if o.Spec != nil {
		raw = o.Spec
	}
	spec, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	var fallback string
	rs := NewReadSet()
	if expanded, err := expandAs(ctx, name, spec, e.loaderWith(name, spec, rs)); err == nil {
		spec = expanded
	} else if o.Action == ActionDestroy {
		// Destroy needs only state (each object's provider declaration is
		// recorded): a module plan deleted or changed since must not
		// strand the objects made from it.
		fallback = fmt.Sprintf("modules could not be expanded (%v); destroying from state", err)
		spec = &Spec{Providers: spec.Providers, Inputs: spec.Inputs}
	} else {
		return nil, err
	}
	for _, c := range spec.Context {
		if c.Required {
			if _, err := e.Store.GetEntry(ctx, c.Scope, c.Key); err != nil {
				return nil, fmt.Errorf("plan needs context %s.%s: %w", c.Scope, c.Key, err)
			}
		}
	}
	g, err := spec.Graph()
	if err != nil {
		return nil, err
	}
	vars, err := variables(spec, o.Variables)
	if err != nil {
		return nil, err
	}
	run, err := e.Store.StartRun(ctx, name, o.Action)
	if err != nil {
		return nil, err
	}
	if o.OnStart != nil {
		o.OnStart(run)
	}
	start := time.Now()
	rep := &Report{Run: run, Plan: name, Action: o.Action, Nodes: []NodeResult{}}
	if err := e.Store.LockPlan(ctx, name, run); err != nil {
		rep.Status, rep.Errors = StatusFailed, []string{err.Error()}
		_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, StatusFailed, err.Error(), "", "")
		return rep, err
	}
	defer e.Store.UnlockPlan(context.WithoutCancel(ctx), name, run)
	// The spec was read before the lock: make sure it is still the one
	// stored, or swap in the given one, so the run applies what is saved.
	var startErr error
	switch {
	case o.SwapFrom != nil:
		startErr = e.Store.SwapSpecLocked(ctx, name, run, *o.SwapFrom, string(o.Spec))
	case o.Spec == nil:
		if cur, err := e.Store.GetPlan(ctx, name); err != nil {
			startErr = err
		} else if cur.Spec != p.Spec || (o.Version != 0 && cur.Version != o.Version) {
			startErr = fmt.Errorf("%w: plan %s changed while the run was starting; run it again", store.ErrPlanChanged, name)
		}
	}
	if startErr == nil && o.SwapFrom != nil {
		// Runs before the unlock (deferred later): nobody sees the new
		// spec of a change that did not happen.
		defer func() {
			if rep.Status != StatusOK && !rep.Changed {
				_ = e.Store.SwapSpecLocked(context.WithoutCancel(ctx), name, run, string(o.Spec), *o.SwapFrom)
			}
		}()
	}
	if startErr != nil {
		rep.Status, rep.Errors = StatusFailed, []string{startErr.Error()}
		_ = e.Store.FinishRun(context.WithoutCancel(ctx), run, StatusFailed, startErr.Error(), "", "")
		return rep, startErr
	}
	ctx, stopKeepAlive := e.keepAlive(ctx, run)
	defer stopKeepAlive()

	par := o.Parallelism
	if par <= 0 {
		par = e.Parallelism
	}
	if par <= 0 {
		par = 10
	}
	r := &runState{
		e: e, spec: spec, graph: g, plan: name, run: run, action: o.Action, vars: vars, par: par,
		values: map[string]cty.Value{}, sens: map[string]map[string]bool{}, blocks: map[string]*tfplugin.Block{},
		results: map[string]*NodeResult{}, provs: map[string]*provEntry{}, used: map[string]any{}, slots: o.Slots,
		refreshFirst: !o.NoRefresh, expect: o.Expect, author: authorOf(ctx, p, rs),
	}
	ctx = actor.WithRunAuthor(ctx, r.author)
	defer r.releaseProviders()
	defer r.hold()()
	if fallback != "" {
		r.logf("%s", fallback)
	}

	switch o.Action {
	case ActionPlan, ActionApply:
		r.forward(ctx)
	case ActionDestroy:
		r.destroyAll(ctx)
	case ActionRefresh:
		r.refreshAll(ctx)
	}
	dbctx := context.WithoutCancel(ctx) // record what happened even when cancelled
	if o.Action == ActionApply && r.failures() == 0 && ctx.Err() == nil {
		rep.Outputs = r.outputs(ctx)
		if err := e.Store.SetPlanOutputs(dbctx, name, rep.Outputs); err != nil {
			r.errorf("save outputs: %v", err)
		}
	}
	if o.Action == ActionApply || o.Action == ActionPlan {
		if err := e.Store.SetEdges(dbctx, name, edges(spec, g)); err != nil {
			r.errorf("save graph: %v", err)
		}
	}

	rep.Nodes = r.sortedResults()
	rep.Errors = r.errs
	rep.Status = StatusOK
	if r.failures() > 0 || len(r.errs) > 0 {
		rep.Status = StatusFailed
	}
	if ctx.Err() != nil {
		rep.Status = StatusCancelled
		rep.Errors = append(rep.Errors, "run cancelled: "+context.Cause(ctx).Error())
	}
	for i := range rep.Nodes {
		nr := &rep.Nodes[i]
		nr.Error, nr.Diagnostics = r.scrub(nr.Error), r.scrub(nr.Diagnostics)
	}
	for i := range rep.Errors {
		rep.Errors[i] = r.scrub(rep.Errors[i])
	}
	rep.Summary = summarize(o.Action, rep.Nodes)
	rep.Changed = r.changed.Load()
	rep.Millis = time.Since(start).Milliseconds()

	switch {
	case o.Action == ActionApply && rep.Status == StatusOK:
		_ = e.Store.SetPlanStatus(dbctx, name, store.StatusApplied)
	case o.Action == ActionDestroy && rep.Status == StatusOK:
		_ = e.Store.SetPlanStatus(dbctx, name, store.StatusDestroyed)
		// Nothing is left: outputs of the destroyed objects are stale.
		if err := e.Store.SetPlanOutputs(dbctx, name, map[string]any{}); err != nil {
			rep.Errors = append(rep.Errors, r.scrub("clear outputs: "+err.Error())) // the report is built already
		}
	case (o.Action == ActionApply || o.Action == ActionDestroy) && rep.Status != StatusOK:
		_ = e.Store.SetPlanStatus(dbctx, name, store.StatusFailed)
	}
	used, _ := json.Marshal(r.used)
	if err := e.Store.FinishRun(context.WithoutCancel(ctx), run, rep.Status, rep.Summary, r.scrub(r.logText()), store.JSON(used)); err != nil {
		return rep, err
	}
	if e.HistoryRuns > 0 {
		_ = e.Store.Prune(context.WithoutCancel(ctx), e.HistoryRuns)
	}
	return rep, nil
}

// variables binds the plan's inputs: given values, else defaults,
// converted to their declared types and validated.
func variables(spec *Spec, given map[string]any) (map[string]cty.Value, error) {
	for k := range given {
		if _, ok := spec.Inputs[k]; !ok {
			return nil, fmt.Errorf("input %s is not declared in the plan (inputs: %s)", k, strings.Join(sortedKeys(spec.Inputs), ", "))
		}
	}
	out := map[string]cty.Value{}
	var errs []string
	for _, k := range sortedKeys(spec.Inputs) {
		in := spec.Inputs[k]
		v, ok := given[k]
		if !ok {
			// A default is spec text: its escapes resolve, as they do when
			// the plan is used as a module. Given values are data.
			v = unescapeDeep(in.Default)
		}
		if v == nil && in.Required {
			errs = append(errs, fmt.Sprintf("input %s is required", k))
			continue
		}
		cv, err := in.Value(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("input %s: %v", k, err))
			continue
		}
		out[k] = cv
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// Prepare parses a spec and expands its modules, as a run would.
func (e *Engine) Prepare(ctx context.Context, raw []byte) (*Spec, error) {
	s, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	return e.expandPlan(ctx, "", s)
}

// PrepareAs is Prepare for a spec about to be saved as plan name: the
// modules see the new spec for that plan, so a module that leads back
// to it (or the plan using itself) is refused now, not at run time.
func (e *Engine) PrepareAs(ctx context.Context, name string, raw []byte) (*Spec, error) {
	return e.PrepareAsRead(ctx, name, raw, nil)
}

// PrepareAsRead is PrepareAs recording the plans it reads in rs (name
// none: only checked).
func (e *Engine) PrepareAsRead(ctx context.Context, name string, raw []byte, rs *ReadSet) (*Spec, error) {
	s, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	return expandAs(ctx, name, s, e.loaderWith(name, s, rs))
}

// expandPlan expands spec as plan name (none: a spec only checked): the
// one entry point that saves, previews, checks and runs all use, so they
// count depth, find cycles and read modules the same way (name itself is
// read as spec).
func (e *Engine) expandPlan(ctx context.Context, name string, spec *Spec) (*Spec, error) {
	return expandAs(ctx, name, spec, e.loaderWith(name, spec, nil))
}

// loaderWith is loader, with plan name read as s, recording the plans
// it reads from the store in rs (nil: not recorded).
func (e *Engine) loaderWith(name string, s *Spec, rs *ReadSet) Loader {
	load := loadFrom(e.Store, rs)
	return func(ctx context.Context, plan string) (*Spec, error) {
		if plan == name {
			return s, nil
		}
		return load(ctx, plan)
	}
}

// ErrWouldBreak marks a CheckUsers error as real breakage: a plan using
// this one would no longer expand. Other errors (the store, a cancelled
// context) are returned as they are.
var ErrWouldBreak = errors.New("would break a plan using it")

type wouldBreak struct{ err error }

func (e wouldBreak) Error() string        { return e.err.Error() }
func (e wouldBreak) Unwrap() error        { return e.err }
func (e wouldBreak) Is(target error) bool { return target == ErrWouldBreak }

// CheckUsers checks that every saved plan using plan name as a module,
// directly or through others, and expanding now, still expands with raw
// as name's spec.
func (e *Engine) CheckUsers(ctx context.Context, name string, raw []byte) error {
	return e.CheckUsersRead(ctx, name, raw, nil)
}

// CheckUsersRead is CheckUsers recording what it reads in rs: the plans
// using name, and their specs and modules.
func (e *Engine) CheckUsersRead(ctx context.Context, name string, raw []byte, rs *ReadSet) error {
	s, err := Parse(raw)
	if err != nil {
		return err
	}
	// A dependant counts as broken by this change only if it expands
	// with name's stored spec and does not with the new one.
	load, old := e.loaderWith(name, s, rs), loadFrom(e.Store, rs)
	seen := map[string]bool{name: true}
	queue := []string{name}
	for len(queue) > 0 {
		users, err := e.ModuleUsers(ctx, queue[0])
		if err != nil {
			return err
		}
		rs.usersOf(queue[0], users)
		queue = queue[1:]
		for _, u := range users {
			if seen[u] {
				continue
			}
			seen[u] = true
			queue = append(queue, u)
			us, err := old(ctx, u)
			if err != nil {
				continue // cannot be read now: not this change's doing
			}
			if _, err := expandAs(ctx, u, us, old); err != nil {
				continue // already broken (a deleted module, an old cycle)
			}
			if _, err := expandAs(ctx, u, us, load); err != nil {
				return fmt.Errorf("would break plan %s: %w", u, wouldBreak{err})
			}
		}
	}
	return nil
}

func edges(spec *Spec, g *Graph) []store.Edge {
	explicit := map[string]map[string]bool{}
	add := func(addr string, ds []string) {
		explicit[addr] = map[string]bool{}
		for _, d := range ds {
			explicit[addr][d] = true
		}
	}
	for n, d := range spec.Data {
		add("data."+n, d.DependsOn)
	}
	for n, r := range spec.Resources {
		add("resource."+n, r.DependsOn)
	}
	var out []store.Edge
	for from, ds := range g.Deps {
		for _, to := range ds {
			kind := store.EdgeReference
			if explicit[from][to] {
				kind = store.EdgeDependsOn
			}
			out = append(out, store.Edge{From: from, To: to, Kind: kind})
		}
	}
	return out
}

// runState is one execution in progress.
type runState struct {
	e      *Engine
	spec   *Spec
	graph  *Graph
	plan   string
	run    int64
	action string
	vars   map[string]cty.Value
	par    int
	// author is the most restrictive author of what runs (authorOf);
	// who asks is on ctx (actor.From).
	author actor.Actor

	mu           sync.Mutex
	values       map[string]cty.Value       // node values for references
	sens         map[string]map[string]bool // sensitive top-level attributes per node
	blocks       map[string]*tfplugin.Block // schema per node
	results      map[string]*NodeResult
	expect       map[string]string
	changed      atomic.Bool             // infrastructure was changed
	planned      map[string][2]cty.Value // prior and planned values of each resource, for replace_triggered_by
	provs        map[string]*provEntry
	used         map[string]any // context entries read, for the run record
	slots        chan struct{}  // shared budget across runs; nil: unlimited
	refreshFirst bool           // read resources before planning
	errs         []string
	log          []string
	secrets      map[string]struct{} // sensitive values resolved, scrubbed from recorded text
}

type provEntry struct {
	once    sync.Once
	prov    tfplugin.Interface
	plugin  string
	release func()
	err     error
}

func (r *runState) errorf(f string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, fmt.Sprintf(f, a...))
}

func (r *runState) logf(f string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, time.Now().UTC().Format(time.RFC3339)+" "+fmt.Sprintf(f, a...))
}

func (r *runState) logText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.log, "\n")
}

func (r *runState) result(nr *NodeResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results[nr.Address] = nr
}

func (r *runState) failures() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, nr := range r.results {
		if nr.Status == StatusFailed || nr.Status == StatusSkipped {
			n++
		}
	}
	return n
}

func (r *runState) sortedResults() []NodeResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]NodeResult, 0, len(r.results))
	for _, nr := range r.results {
		out = append(out, *nr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// ProviderKey is the provider a node uses: its provider field or the
// type's prefix (aws_instance -> aws).
func ProviderKey(n *Node) string {
	if n.Provider != "" {
		return n.Provider
	}
	key, _, _ := strings.Cut(n.Type, "_")
	return key
}

// provider returns the configured provider for key, starting it once per run.
func (r *runState) provider(ctx context.Context, key string) (tfplugin.Interface, string, error) {
	r.mu.Lock()
	pe, ok := r.provs[key]
	if !ok {
		pe = &provEntry{}
		r.provs[key] = pe
	}
	r.mu.Unlock()
	pe.once.Do(func() {
		plugin := key
		var cfg map[string]any
		hasCfg := false
		decl, declared := r.spec.Providers[key]
		if !declared {
			// Gone from the plan (an alias or module removed): use the
			// declaration its objects were made with, to delete them.
			if raw, err := r.e.Store.ProviderDecl(ctx, r.plan, key); err == nil && raw != "" {
				var p Provider
				if json.Unmarshal([]byte(raw), &p) == nil {
					decl, declared = &p, true
				}
			}
		}
		if p, ok := decl, declared; ok {
			if p.Plugin != "" {
				plugin = p.Plugin
			}
			if p.Config != nil {
				cfg, hasCfg = p.Config, true
			}
		}
		provUse := policy.Use{Sink: policy.SinkPlanProvider, Plugin: plugin}
		if !hasCfg {
			if stored, err := r.e.Store.GetPlugin(ctx, plugin); err == nil {
				cfg = stored.Config
				provUse = policy.Use{Sink: policy.SinkStoredConfig, Plugin: plugin, SetBy: actor.ParseLabel(stored.ConfigBy)}
			}
		}
		pe.plugin = plugin
		ref := plugin
		if r.e.Resolve != nil {
			if ref, pe.err = r.e.Resolve(ctx, r.plan, plugin, decl); pe.err != nil {
				pe.err = fmt.Errorf("provider %s: %w", key, pe.err)
				return
			}
		}
		pe.prov, _, pe.release, pe.err = r.e.Providers.Acquire(ctx, ref, func(s *tfplugin.ProviderSchema) (cty.Value, error) {
			v, _, err := r.evalConfig(ctx, cfg, s.Provider.Block, provUse)
			if err != nil {
				return cty.NilVal, fmt.Errorf("provider %s config: %w", key, err)
			}
			return v, nil
		})
	})
	return pe.prov, pe.plugin, pe.err
}

func (r *runState) releaseProviders() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pe := range r.provs {
		if pe.release != nil {
			pe.release()
		}
	}
}

// resolver resolves references for a node using plugin's secret scope.
// Every sensitive value it hands out is remembered, so provider errors
// and output that echo it back are scrubbed before they are recorded.
func (r *runState) resolver(ctx context.Context, use policy.Use) Resolver {
	inner := r.resolve(ctx, use)
	return func(ref Ref) (cty.Value, error) {
		v, err := inner(ref)
		if err == nil {
			r.remember(v, r.sensitiveIn(ref))
		}
		return v, err
	}
}

// sensitiveIn says which parts of a whole resource or data value are
// sensitive (its sensitive attributes), so only those are remembered, not
// its ids and names; nil means every part of a sensitive value.
func (r *runState) sensitiveIn(ref Ref) func(cty.Path) bool {
	switch ref.Kind {
	case "var", "secret", "context":
		return nil
	}
	addr := ref.Address()
	r.mu.Lock()
	sens, blk := r.sens[addr], r.blocks[addr]
	r.mu.Unlock()
	if len(ref.Path) > 0 && (sens[ref.Path[0]] || blk != nil && blk.SensitivePath(ref.Path)) {
		return nil // the value itself is sensitive: all of it
	}
	return func(p cty.Path) bool {
		names := append(make([]string, 0, len(ref.Path)+len(p)), ref.Path...)
		for _, step := range p {
			switch s := step.(type) {
			case cty.GetAttrStep:
				names = append(names, s.Name)
			case cty.IndexStep:
				names = append(names, fmt.Sprint(s.Key))
			}
		}
		return len(names) > 0 && (sens[names[0]] || blk != nil && blk.SensitivePath(names))
	}
}

// remember records the strings of a sensitive value; with in, only those
// at paths it reports sensitive.
func (r *runState) remember(v cty.Value, in func(cty.Path) bool) {
	if !v.IsMarked() && !v.ContainsMarked() {
		return
	}
	plain, _ := v.UnmarkDeep()
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = cty.Walk(plain, func(p cty.Path, x cty.Value) (bool, error) {
		if in != nil && !in(p) {
			return true, nil
		}
		if x.IsKnown() && !x.IsNull() && x.Type() == cty.String {
			if s := x.AsString(); len(s) >= minSecret {
				if r.secrets == nil {
					r.secrets = map[string]struct{}{}
				}
				r.secrets[s] = struct{}{}
			}
		}
		return true, nil
	})
}

// minSecret is the shortest value scrubbed: shorter ones would blank out
// ordinary words. Storing a shorter secret is refused.
const minSecret = runtime.MinSecretLen

// maxRecorded caps one error or output text kept in history and reports.
const maxRecorded = 64 << 10

// scrub hides the run's sensitive values in text bound for history or a
// report, and caps its length.
func (r *runState) scrub(s string) string {
	if s == "" {
		return s
	}
	r.mu.Lock()
	vals := make([]string, 0, len(r.secrets))
	for v := range r.secrets {
		vals = append(vals, v)
	}
	r.mu.Unlock()
	if r.e != nil && r.e.Active != nil {
		vals = append(vals, r.e.Active()...)
	}
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, "(sensitive)")
	}
	if len(s) > maxRecorded {
		cut := maxRecorded
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "\n... (truncated)"
	}
	return s
}

// scrubErr is err with the run's sensitive values hidden in its text; it
// still unwraps to err, so errors.Is keeps working.
func (r *runState) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	if msg := r.scrub(err.Error()); msg != err.Error() {
		return &scrubbedError{msg: msg, err: err}
	}
	return err
}

type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// addChange records a change with its error and output scrubbed.
func (r *runState) addChange(ctx context.Context, c store.Change) (int64, error) {
	c.Error, c.Output = r.scrub(c.Error), r.scrub(c.Output)
	return r.e.Store.AddChange(context.WithoutCancel(ctx), c)
}

// commit records an object's state and its change together, with the
// change's error and output scrubbed. Every change the engine records goes
// through addChange or commit.
func (r *runState) commit(ctx context.Context, address string, put *store.Resource, c store.Change) error {
	c.Error, c.Output = r.scrub(c.Error), r.scrub(c.Output)
	var err error
	// The object has changed already: a database busy with other writers
	// (the daemon and a CLI run) is waited out rather than losing track of
	// it. A rolled-back commit is safe to repeat.
	for attempt := 0; attempt < commitTries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		if err = r.e.Store.Commit(context.WithoutCancel(ctx), r.plan, address, put, c); err == nil || !busy(err) {
			return err
		}
	}
	return err
}

// commitTries bounds the attempts to record a change while the database
// is busy (each already waits busy_timeout).
const commitTries = 4

// busy reports whether err is the database being locked by another writer.
func busy(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "SQLITE_BUSY")
}

// hold marks the run in progress for the vault's active set; call the
// result when the run ends.
func (r *runState) hold() func() {
	if r.e.Hold == nil {
		return func() {}
	}
	return r.e.Hold()
}

// use describes a secret's use in this run: sink and the rest as given,
// with who asks and the run's author filled in.
func (r *runState) use(ctx context.Context, u policy.Use) policy.Use {
	u.Requester, u.Author = actor.From(ctx), r.author
	return u
}

// resolve resolves one reference, a secret for use; see resolver.
func (r *runState) resolve(ctx context.Context, use policy.Use) Resolver {
	return func(ref Ref) (cty.Value, error) {
		switch ref.Kind {
		case "var":
			v, ok := r.vars[ref.Name]
			if !ok {
				return cty.NilVal, fmt.Errorf("undeclared variable %q", ref.Name)
			}
			return tfplugin.GetAttr(v, ref.Path)
		case "secret":
			if r.e.Secret == nil {
				return cty.NilVal, errors.New("no secret store")
			}
			s, err := r.e.Secret(ctx, r.use(ctx, use), ref.Name)
			if err != nil {
				return cty.NilVal, fmt.Errorf("${%s}: %w", ref, err)
			}
			return cty.StringVal(s).Mark(sensitiveMark), nil
		case "context":
			ent, err := r.e.Store.GetEntry(ctx, ref.Name, ref.Path[0])
			if err != nil {
				return cty.NilVal, fmt.Errorf("${%s}: %w", ref, err)
			}
			var raw any
			if err := json.Unmarshal([]byte(ent.Value), &raw); err != nil {
				return cty.NilVal, fmt.Errorf("${%s}: %w", ref, err)
			}
			r.mu.Lock()
			r.used[ent.Scope+"."+ent.Key] = map[string]any{"version": ent.Version, "value": raw}
			r.mu.Unlock()
			v, err := tfplugin.FromJSONValue(raw)
			if err != nil {
				return cty.NilVal, err
			}
			return tfplugin.GetAttr(v, ref.Path[1:])
		default:
			addr := ref.Address()
			r.mu.Lock()
			v, ok := r.values[addr]
			sens := r.sens[addr]
			blk := r.blocks[addr]
			r.mu.Unlock()
			if !ok {
				return cty.NilVal, fmt.Errorf("${%s}: %s has no value", ref, addr)
			}
			out, err := tfplugin.GetAttr(v, ref.Path)
			if err != nil {
				return cty.NilVal, fmt.Errorf("${%s}: %w", ref, err)
			}
			if len(ref.Path) == 0 && (len(sens) > 0 || blk.HasSensitive()) ||
				len(ref.Path) > 0 && (sens[ref.Path[0]] || blk != nil && blk.SensitiveWithin(ref.Path)) {
				out = out.Mark(sensitiveMark)
			}
			return out, nil
		}
	}
}

// evalConfig evaluates a node's config against block, returning the
// value and the top-level attributes that carry sensitive data.
func (r *runState) evalConfig(ctx context.Context, cfg map[string]any, b *tfplugin.Block, use policy.Use) (cty.Value, map[string]bool, error) {
	if cfg == nil {
		cfg = map[string]any{}
	}
	var v cty.Value
	var err error
	if use.Sink == policy.SinkNode {
		// Each attribute is its own destination: a secret may go only
		// into a sensitive or write-only one.
		v, err = r.evalAttrs(ctx, cfg, b, use)
	} else {
		v, err = Eval(cfg, r.resolver(ctx, use))
	}
	if err != nil {
		return cty.NilVal, nil, err
	}
	v, pvm := v.UnmarkDeepWithPaths()
	sens := map[string]bool{}
	for _, pm := range pvm {
		if len(pm.Path) == 0 {
			continue
		}
		if step, ok := pm.Path[0].(cty.GetAttrStep); ok {
			sens[step.Name] = true
		}
	}
	for name, a := range b.Attributes {
		if a.Sensitive {
			sens[name] = true
		}
	}
	out, err := Conform(v, b.ImpliedType())
	if err != nil {
		return cty.NilVal, nil, err
	}
	out = tfplugin.Normalize(b, out)
	if err := b.CheckConfig(out).Err(); err != nil {
		return cty.NilVal, nil, err
	}
	return out, sens, nil
}

// evalAttrs evaluates a node's configuration attribute by attribute, each
// with its schema's sensitivity, as one object.
func (r *runState) evalAttrs(ctx context.Context, cfg map[string]any, b *tfplugin.Block, use policy.Use) (cty.Value, error) {
	m := make(map[string]cty.Value, len(cfg))
	for k, e := range cfg {
		u := use
		if a, ok := b.Attributes[k]; ok {
			u.Sensitive = a.Sensitive || a.WriteOnly
		}
		v, err := Eval(e, r.resolver(ctx, u))
		if err != nil {
			return cty.NilVal, err
		}
		m[k] = v
	}
	return cty.ObjectVal(m), nil
}

// view renders a value for agents, redacting sensitive attributes.
func view(b *tfplugin.Block, v cty.Value, sens map[string]bool) any {
	d := tfplugin.Describe(b, v)
	if m, ok := d.(map[string]any); ok {
		for k := range sens {
			if m[k] != nil {
				m[k] = tfplugin.Sensitive
			}
		}
	}
	return d
}

func jsonOf(v any) store.JSON {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return store.JSON(b)
}

func splitAddr(addr string) (kind, name string) {
	kind, name, _ = strings.Cut(addr, ".")
	return kind, name
}

func summarize(action string, nodes []NodeResult) string {
	counts := map[string]int{}
	for _, n := range nodes {
		switch n.Status {
		case StatusFailed, StatusSkipped:
			counts[n.Status]++
		default:
			counts[n.Action]++
		}
	}
	var parts []string
	for _, k := range []string{store.ActionCreate, store.ActionUpdate, store.ActionReplace, store.ActionDelete, store.ActionForget, store.ActionRead, store.ActionNoop, StatusFailed, StatusSkipped} {
		if counts[k] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[k], k))
		}
	}
	if len(parts) == 0 {
		return action + ": nothing to do"
	}
	return action + ": " + strings.Join(parts, ", ")
}

// unknownAsNull replaces unknown values a provider should not have
// returned in new state, so the object is still recorded.
func unknownAsNull(v cty.Value) (cty.Value, bool) {
	if v == cty.NilVal || v.IsWhollyKnown() {
		return v, false
	}
	return cty.UnknownAsNull(v), true
}

// TestProvider starts and configures one provider of a stored plan, as a
// run would, and releases it. Nothing is recorded.
func (e *Engine) TestProvider(ctx context.Context, plan, provider string) error {
	p, err := e.Store.GetPlan(ctx, plan)
	if err != nil {
		return err
	}
	rs := NewReadSet()
	spec, err := e.PrepareAsRead(ctx, plan, []byte(p.Spec), rs)
	if err != nil {
		return err
	}
	vars, err := variables(spec, nil)
	if err != nil {
		return err
	}
	r := &runState{e: e, spec: spec, plan: plan, action: ActionPlan, vars: vars, par: 1, author: authorOf(ctx, p, rs),
		values: map[string]cty.Value{}, sens: map[string]map[string]bool{}, blocks: map[string]*tfplugin.Block{},
		results: map[string]*NodeResult{}, provs: map[string]*provEntry{}, used: map[string]any{}}
	ctx = actor.WithRunAuthor(ctx, r.author)
	defer r.releaseProviders()
	defer r.hold()()
	if _, _, err = r.provider(ctx, provider); err != nil {
		// Configure errors can echo the configuration back.
		return errors.New(r.scrub(err.Error()))
	}
	return nil
}

// keepAlive records heartbeats for a run until the returned func is
// called, so a daemon starting meanwhile does not take it for dead.
// keepAlive sends heartbeats for run until stopped. If the run is found
// to have lost its plan (marked interrupted), the returned context is
// cancelled, so the run stops instead of applying without a lock.
func (e *Engine) keepAlive(ctx context.Context, run int64) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(store.HeartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if err := e.Store.Heartbeat(context.WithoutCancel(ctx), run); errors.Is(err, store.ErrRunLost) {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, func() { close(done); cancel(nil) }
}

// decl is the provider declaration recorded with objects made through
// key: the plan's own, with the plugin name filled in.
func (r *runState) decl(key string) string {
	p := Provider{Plugin: key}
	if d, ok := r.spec.Providers[key]; ok && d != nil {
		p = *d
		if p.Plugin == "" {
			p.Plugin = key
		}
	}
	// Recorded to configure the provider later (a destroy after its module
	// or alias is gone), so keep the expressions themselves: a sensitive
	// module value would otherwise marshal as "(sensitive)". They are the
	// parent's references (${var.X}, ${secret.X}) as stored in its spec,
	// never resolved values.
	p.Config, _ = unwrapExprs(p.Config).(map[string]any)
	b, _ := json.Marshal(p)
	return string(b)
}

// unwrapExprs replaces module expressions with the expression written.
func unwrapExprs(v any) any {
	switch x := v.(type) {
	case moduleExpr:
		return unwrapExprs(x.V)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = unwrapExprs(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = unwrapExprs(e)
		}
		return l
	}
	return v
}

// ModuleUsers lists the saved plans that use plan name as a module.
func (e *Engine) ModuleUsers(ctx context.Context, name string) ([]string, error) {
	return moduleUsers(ctx, e.Store, name)
}

func moduleUsers(ctx context.Context, st *store.Store, name string) ([]string, error) {
	return st.ModuleUsers(ctx, name)
}
