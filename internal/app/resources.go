package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/catalog"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/k8sprovider"
	"github.com/rangertaha/mcpd/internal/mcpprovider"
	"github.com/rangertaha/mcpd/internal/rdpprovider"
	"github.com/rangertaha/mcpd/internal/sshprovider"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// DefaultProfile is the provider configuration used without --profile:
// the plugin's own config.
const DefaultProfile = "default"

var resourceNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// ProviderNames lists the Terraform providers usable from the provider
// commands: the built-in ones and every installed Terraform plugin.
func (a *App) ProviderNames(ctx context.Context) ([]string, error) {
	names := map[string]bool{mcpprovider.Name: true, sshprovider.Name: true, rdpprovider.Name: true, k8sprovider.Name: true}
	ps, err := a.Store.ListPlugins(ctx, store.KindTerraform, "")
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		names[p.Name] = true
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func builtinSchema(name string) *tfplugin.ProviderSchema {
	switch name {
	case mcpprovider.Name:
		return mcpprovider.Schema()
	case sshprovider.Name:
		return sshprovider.Schema()
	case rdpprovider.Name:
		return rdpprovider.Schema()
	case k8sprovider.Name:
		return k8sprovider.Schema()
	}
	return nil
}

// catalogKey is the plugin's identity for the cache.
func (a *App) catalogKey(ctx context.Context, provider string) (version string, builtin bool, err error) {
	p, err := a.Store.GetPlugin(ctx, provider)
	switch {
	case errors.Is(err, store.ErrNotFound) && builtinSchema(provider) != nil:
		return "", true, nil
	case err != nil:
		return "", false, fmt.Errorf("provider %q is not installed (mcpd plugin install SOURCE)", provider)
	case p.Kind != store.KindTerraform:
		return "", false, fmt.Errorf("%s is an MCP server, not a Terraform provider; call its tools with mcpd plugin or through agents", provider)
	}
	v := p.Version
	if v == "" {
		v = "path:" + p.Path
	}
	return v, false, nil
}

// CachedCatalog returns a provider's catalog without starting it, or
// store.ErrNotFound when it was never cached.
func (a *App) CachedCatalog(ctx context.Context, provider string) (*catalog.Provider, error) {
	version, builtin, err := a.catalogKey(ctx, provider)
	if err != nil {
		return nil, err
	}
	if builtin {
		return catalog.Build(provider, "builtin", builtinSchema(provider)), nil
	}
	data, err := a.Store.GetCatalog(ctx, provider, version)
	if err != nil {
		return nil, err
	}
	var c catalog.Provider
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Catalog returns a provider's catalog, starting the provider once to
// read its schema when the catalog is not cached yet.
func (a *App) Catalog(ctx context.Context, provider string) (*catalog.Provider, error) {
	c, err := a.CachedCatalog(ctx, provider)
	if !errors.Is(err, store.ErrNotFound) {
		return c, err
	}
	version, _, err := a.catalogKey(ctx, provider)
	if err != nil {
		return nil, err
	}
	s, err := a.Schema(ctx, provider)
	if err != nil {
		return nil, err
	}
	c = catalog.Build(provider, version, s)
	data, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return c, a.Store.PutCatalog(ctx, provider, version, string(data))
}

// ProviderConfig returns the named configuration of a provider, with
// overrides applied on top.
func (a *App) ProviderConfig(ctx context.Context, provider, profile string, overrides map[string]any) (map[string]any, error) {
	cfg := map[string]any{}
	if profile == "" || profile == DefaultProfile {
		if p, err := a.Store.GetPlugin(ctx, provider); err == nil {
			for k, v := range p.Config {
				cfg[k] = v
			}
		}
	} else {
		p, err := a.Store.GetProfile(ctx, provider, profile)
		if err != nil {
			return nil, fmt.Errorf("provider %s has no profile %q (save one with: mcpd plugin configure %s --profile %s ...)", provider, profile, provider, profile)
		}
		for k, v := range p.Config {
			cfg[k] = v
		}
	}
	if err := checkOverrides(actor.From(ctx), cfg, overrides); err != nil {
		return nil, err
	}
	for k, v := range overrides {
		cfg[k] = v
	}
	if c, err := a.CachedCatalog(ctx, provider); err == nil {
		catalog.EmptyBlocks(c.Config, cfg)
	}
	return cfg, nil
}

// Defaults returns the attribute defaults of a provider profile.
func (a *App) Defaults(ctx context.Context, provider, profile string) map[string]string {
	if profile == "" {
		profile = DefaultProfile
	}
	if p, err := a.Store.GetProfile(ctx, provider, profile); err == nil {
		return p.Defaults
	}
	return nil
}

// WithDefaults fills unset attributes from the profile's defaults and
// required empty blocks, for creating a resource or reading data.
func (a *App) WithDefaults(ctx context.Context, provider, profile string, attrs []*catalog.Attr, set map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for k, v := range set {
		out[k] = v
	}
	for k, v := range a.Defaults(ctx, provider, profile) {
		at := catalog.Find(attrs, k)
		if at == nil || !at.Settable() {
			continue
		}
		if _, ok := out[k]; ok {
			continue
		}
		val, err := catalog.Parse(at, []string{v})
		if err != nil {
			return nil, fmt.Errorf("default %s: %w", k, err)
		}
		out[k] = val
	}
	catalog.EmptyBlocks(attrs, out)
	return out, nil
}

// ResourceRequest names one resource managed by the provider commands.
type ResourceRequest struct {
	Provider string
	Type     string // full type name
	Name     string // mcpd's name for it
	Profile  string
	Config   map[string]any // provider configuration overrides
	Attrs    map[string]any // attributes to set
	Unset    []string       // attributes to clear (update)
	ID       string         // provider id (import)
	// Lifecycle settings to change; nil fields keep what the resource has.
	PreventDestroy      *bool
	IgnoreChanges       *[]string
	CreateBeforeDestroy *bool
	lifecycle           *engine.Lifecycle // merged result
}

// mergeLifecycle applies the request's lifecycle fields to old.
func (r *ResourceRequest) mergeLifecycle(old *engine.Lifecycle) {
	lc := engine.Lifecycle{}
	if old != nil {
		lc = *old
	}
	if r.PreventDestroy != nil {
		lc.PreventDestroy = *r.PreventDestroy
	}
	if r.IgnoreChanges != nil {
		lc.IgnoreChanges = *r.IgnoreChanges
	}
	if r.CreateBeforeDestroy != nil {
		lc.CreateBeforeDestroy = *r.CreateBeforeDestroy
	}
	r.lifecycle = nil
	if lc.PreventDestroy || len(lc.IgnoreChanges) > 0 || lc.CreateBeforeDestroy || len(lc.ReplaceTriggeredBy) > 0 {
		r.lifecycle = &lc
	}
}

// ResourcePlanName is the plan that holds one resource.
func ResourcePlanName(provider, typ, name string) string {
	return store.ResourcePlanPrefix + provider + "." + typ + "." + name
}

func (r ResourceRequest) plan() string { return ResourcePlanName(r.Provider, r.Type, r.Name) }

func (r ResourceRequest) check() error {
	if !resourceNameRE.MatchString(r.Name) {
		return fmt.Errorf("name %q: use letters, digits, _ and -, starting with a letter", r.Name)
	}
	return nil
}

// spec builds the one-resource plan.
func (a *App) resourceSpec(ctx context.Context, r ResourceRequest, attrs map[string]any, withNode bool) ([]byte, error) {
	cfg, err := a.ProviderConfig(ctx, r.Provider, r.Profile, r.Config)
	if err != nil {
		return nil, err
	}
	spec := map[string]any{
		"description": fmt.Sprintf("%s %s managed with: mcpd p %s %s", r.Type, r.Name, r.Provider, catalog.Short(r.Provider, r.Type)),
		"providers":   map[string]any{r.Provider: map[string]any{"plugin": r.Provider, "config": cfg}},
		"resources":   map[string]any{},
	}
	if withNode {
		node := map[string]any{"type": r.Type, "provider": r.Provider, "config": attrs}
		if r.lifecycle != nil {
			node["lifecycle"] = r.lifecycle
		}
		spec["resources"] = map[string]any{r.Name: node}
	}
	return json.Marshal(spec)
}

// ResourceItem is one resource in a listing.
type ResourceItem struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
}

// ResourceList lists the resources of a type managed by the provider
// commands, in name order, starting after the token given. filter keeps
// resources whose recorded attributes have the values given.
func (a *App) ResourceList(ctx context.Context, provider, typ, after string, limit int, filter map[string]string) ([]ResourceItem, string, error) {
	prefix := ResourcePlanName(provider, typ, "")
	start := ""
	if after != "" {
		start = prefix + after
	}
	fetch := limit
	if fetch > 0 && len(filter) == 0 {
		fetch++
	} else {
		fetch = 0
	}
	plans, err := a.Store.PlansWithPrefix(ctx, prefix, start, fetch)
	if err != nil {
		return nil, "", err
	}
	next := ""
	out := make([]ResourceItem, 0, len(plans))
	for _, p := range plans {
		name := strings.TrimPrefix(p.Name, prefix)
		it := ResourceItem{Name: name, Type: typ, Status: p.Status, UpdatedAt: p.UpdatedAt.UTC().Format("2006-01-02 15:04:05")}
		var view map[string]any
		if r, err := a.Store.GetResource(ctx, p.Name, "resource."+name); err == nil {
			if json.Unmarshal([]byte(r.View), &view) == nil {
				if id, ok := view["id"].(string); ok {
					it.ID = id
				}
			}
		} else {
			it.Status = "not created"
		}
		if !matches(view, filter) {
			continue
		}
		if limit > 0 && len(out) == limit {
			next = out[len(out)-1].Name
			break
		}
		out = append(out, it)
	}
	return out, next, nil
}

// ResourceGet returns a resource's recorded state, re-reading it from
// the provider first when refresh is set.
func (a *App) ResourceGet(ctx context.Context, r ResourceRequest, refresh bool) (map[string]any, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if refresh {
		if rep, err := a.Engine.Execute(ctx, r.plan(), engine.Options{Action: engine.ActionRefresh}); err != nil {
			return nil, err
		} else if rep.Status != engine.StatusOK {
			return nil, reportErr(rep)
		}
	}
	res, err := a.Store.GetResource(ctx, r.plan(), "resource."+r.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("no %s named %q (see: mcpd p %s %s list)", r.Type, r.Name, r.Provider, catalog.Short(r.Provider, r.Type))
		}
		return nil, err
	}
	// The view has sensitive values redacted: secrets are never read back.
	// Numbers stay exact: large integers do not round through float64.
	var m map[string]any
	d := json.NewDecoder(strings.NewReader(res.View))
	d.UseNumber()
	return m, d.Decode(&m)
}

func reportErr(rep *engine.Report) error {
	if len(rep.Errors) > 0 {
		return errors.New(strings.Join(rep.Errors, "; "))
	}
	for _, n := range rep.Nodes {
		if n.Error != "" {
			return errors.New(n.Error)
		}
	}
	return fmt.Errorf("%s: %s", rep.Action, rep.Status)
}

// Change is a planned or applied change to one resource.
type Change struct {
	Report *engine.Report
	Commit func(context.Context) (*engine.Report, error) // applies the plan; nil after a dry run
	Cancel func(context.Context) error                   // undoes the planning step
}

// ResourceChange plans creating, updating or deleting one resource. The
// caller shows the plan, then calls Commit to apply it or Cancel.
func (a *App) ResourceChange(ctx context.Context, verb string, r ResourceRequest) (*Change, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	name := r.plan()
	old, getErr := a.Store.GetPlan(ctx, name)
	exists := getErr == nil
	var attrs map[string]any
	switch verb {
	case catalog.VerbCreate:
		if exists {
			if res, _ := a.Store.Resources(ctx, name); len(res) > 0 {
				return nil, fmt.Errorf("%s %q already exists; change it with update", r.Type, r.Name)
			}
		}
		attrs = r.Attrs
		r.mergeLifecycle(nil)
	case catalog.VerbUpdate:
		if !exists {
			return nil, fmt.Errorf("no %s named %q; create it first", r.Type, r.Name)
		}
		spec, err := engine.Parse([]byte(old.Spec))
		if err != nil {
			return nil, err
		}
		attrs = map[string]any{}
		var oldLC *engine.Lifecycle
		if n, ok := spec.Resources[r.Name]; ok {
			for k, v := range n.Config {
				attrs[k] = v
			}
			oldLC = n.Lifecycle
		}
		r.mergeLifecycle(oldLC)
		for k, v := range r.Attrs {
			attrs[k] = v
		}
		for _, k := range r.Unset {
			delete(attrs, k)
		}
		if r.Profile == "" && len(r.Config) == 0 {
			if p, ok := spec.Providers[r.Provider]; ok {
				r.Config = p.Config // keep the configuration it was created with
			}
		}
	case catalog.VerbDelete:
		if !exists {
			return nil, fmt.Errorf("no %s named %q", r.Type, r.Name)
		}
		if r.Profile == "" && len(r.Config) == 0 {
			if spec, err := engine.Parse([]byte(old.Spec)); err == nil {
				if p, ok := spec.Providers[r.Provider]; ok {
					r.Config = p.Config
				}
			}
		}
	default:
		return nil, fmt.Errorf("unknown verb %q", verb)
	}
	if verb != catalog.VerbDelete {
		// One check for every way in (flags, -f files, agent tools): no
		// unknown or computed attributes, and no secret in clear.
		cat, err := a.Catalog(ctx, r.Provider)
		if err != nil {
			return nil, err
		}
		t, err := cat.Type(r.Type)
		if err != nil {
			return nil, err
		}
		if err := catalog.CheckAttrs(t.Resource, r.Attrs); err != nil {
			return nil, fmt.Errorf("%s %s: %w", r.Type, r.Name, err)
		}
		// The merged values too: a clear value stored before this check
		// existed must not be carried into a new spec.
		if p := catalog.SensitiveLiteral(t.Resource, attrs); p != "" {
			return nil, fmt.Errorf("%s %s: %s is stored in clear: set it again as a stored secret (secret://NAME, or ${secret.NAME} for agents)", r.Type, r.Name, p)
		}
	}
	raw, err := a.resourceSpec(ctx, r, attrs, verb != catalog.VerbDelete)
	if err != nil {
		return nil, err
	}
	if _, err := a.Engine.PrepareAs(ctx, name, raw); err != nil {
		return nil, err
	}
	// Preview against the stored plan without saving the change: a new
	// spec is saved only when the change is committed, and only if nobody
	// changed the plan in between.
	p := store.Plan{Name: name, Description: fmt.Sprintf("%s %s", r.Type, r.Name), Spec: string(raw)}
	if !exists {
		if err := a.Store.CreatePlan(ctx, store.Plan{Name: name, Description: p.Description, Spec: "{}"}); err != nil {
			return nil, err
		}
		if old, err = a.Store.GetPlan(ctx, name); err != nil {
			return nil, err
		}
	}
	cancel := func(ctx context.Context) error {
		if exists {
			return nil
		}
		return a.Store.DeletePlaceholder(context.WithoutCancel(ctx), name)
	}
	rep, err := a.Engine.Execute(ctx, name, engine.Options{Action: engine.ActionPlan, Spec: raw})
	if err != nil || rep.Status != engine.StatusOK {
		_ = cancel(ctx)
		if err == nil {
			err = reportErr(rep)
		}
		return &Change{Report: rep}, err
	}
	preview := map[string]string{}
	for _, n := range rep.Nodes {
		if n.Action != store.ActionNoop && n.Action != store.ActionRead {
			preview[n.Address] = n.Action
		}
	}
	commit := func(ctx context.Context) (*engine.Report, error) {
		// The engine saves the new spec under the run's lock, only if the
		// plan is still what was previewed, and applies only what the
		// preview showed.
		rep, err := a.Engine.Execute(ctx, name, engine.Options{Action: engine.ActionApply, Spec: []byte(p.Spec), SwapFrom: &old.Spec, Expect: preview})
		if err == nil && rep.Status == engine.StatusOK {
			if verb == catalog.VerbDelete {
				return rep, a.Store.DeletePlan(context.WithoutCancel(ctx), name)
			}
			return rep, nil
		}
		if rep == nil || !rep.Changed {
			// Nothing was changed. The engine put the old spec back if
			// this run saved the new one; a new resource's empty
			// placeholder goes away.
			_ = cancel(ctx)
		}
		if errors.Is(err, store.ErrPlanChanged) || errors.Is(err, store.ErrPlanLocked) {
			return rep, fmt.Errorf("%s %q changed or is being changed since this plan was made; run the command again", r.Type, r.Name)
		}
		if err != nil {
			return rep, err
		}
		return rep, reportErr(rep)
	}
	return &Change{Report: rep, Commit: commit, Cancel: cancel}, nil
}

// Replaces reports whether a planned change replaces (destroys and
// recreates) a resource.
func Replaces(rep *engine.Report) bool {
	for _, n := range rep.Nodes {
		if n.Action == "replace" {
			return true
		}
	}
	return false
}

// ResourceImport brings an existing object under management by id. The
// attributes it reads become its configuration, so the next update
// changes only what is asked.
func (a *App) ResourceImport(ctx context.Context, r ResourceRequest, cat *catalog.Type) (*engine.Report, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if r.ID == "" {
		return nil, errors.New("give --id: the provider's id of the object to import")
	}
	name := r.plan()
	if _, err := a.Store.GetPlan(ctx, name); err == nil {
		return nil, fmt.Errorf("%s %q already exists", r.Type, r.Name)
	}
	raw, err := a.resourceSpec(ctx, r, r.Attrs, true)
	if err != nil {
		return nil, err
	}
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: name, Description: fmt.Sprintf("%s %s", r.Type, r.Name), Spec: string(raw)}); err != nil {
		return nil, err
	}
	rep, err := a.Engine.Import(ctx, name, r.Name, r.ID, nil)
	if err == nil && rep.Status != engine.StatusOK {
		err = reportErr(rep)
	}
	if err != nil {
		_ = a.Store.DeletePlan(context.WithoutCancel(ctx), name)
		return rep, err
	}
	// Adopt the imported values as the configuration.
	res, err := a.Store.GetResource(ctx, name, "resource."+r.Name)
	if err != nil {
		return rep, err
	}
	// Values as the provider holds them: numbers keep every digit, and
	// text such as a script's ${HOSTNAME} stays text, not a reference.
	var st map[string]any
	d := json.NewDecoder(strings.NewReader(res.State))
	d.UseNumber()
	if err := d.Decode(&st); err != nil {
		return rep, err
	}
	attrs, _ := catalog.LiteralDeep(catalog.Settable(cat.Resource, st)).(map[string]any)
	for k, v := range r.Attrs {
		attrs[k] = v
	}
	raw, err = a.resourceSpec(ctx, r, attrs, true)
	if err != nil {
		return rep, err
	}
	return rep, a.Store.UpdatePlan(ctx, store.Plan{Name: name, Description: fmt.Sprintf("%s %s", r.Type, r.Name), Spec: string(raw)})
}

// DataRead reads a data source once, with nothing stored.
func (a *App) DataRead(ctx context.Context, r ResourceRequest) (map[string]any, error) {
	cfg, err := a.ProviderConfig(ctx, r.Provider, r.Profile, r.Config)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s_data.%s.%s.%s", store.ResourcePlanPrefix, r.Provider, r.Type, scratchID())
	raw, err := json.Marshal(map[string]any{
		"providers": map[string]any{r.Provider: map[string]any{"plugin": r.Provider, "config": cfg}},
		"data":      map[string]any{"q": map[string]any{"type": r.Type, "provider": r.Provider, "config": r.Attrs}},
	})
	if err != nil {
		return nil, err
	}
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: name, Spec: string(raw)}); err != nil {
		return nil, err
	}
	defer a.Store.DeletePlan(context.WithoutCancel(ctx), name)
	rep, err := a.Engine.Execute(ctx, name, engine.Options{Action: engine.ActionPlan})
	if err != nil {
		return nil, err
	}
	if rep.Status != engine.StatusOK {
		return nil, reportErr(rep)
	}
	for _, n := range rep.Nodes {
		if n.Address == "data.q" {
			if m, ok := n.After.(map[string]any); ok {
				return m, nil
			}
			b, _ := json.Marshal(n.After)
			var m map[string]any
			return m, json.Unmarshal(b, &m)
		}
	}
	return nil, errors.New("the data source returned nothing")
}

// ProviderTest starts a provider with a configuration and validates it:
// a quick check that settings and credentials are accepted.
func (a *App) ProviderTest(ctx context.Context, provider, profile string, overrides map[string]any) error {
	cfg, err := a.ProviderConfig(ctx, provider, profile, overrides)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s_test.%s.%s", store.ResourcePlanPrefix, provider, scratchID())
	raw, _ := json.Marshal(map[string]any{
		"providers": map[string]any{provider: map[string]any{"plugin": provider, "config": cfg}},
		"outputs":   map[string]any{"ok": "yes"},
	})
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: name, Spec: string(raw)}); err != nil {
		return err
	}
	defer a.Store.DeletePlan(context.WithoutCancel(ctx), name)
	if _, err := a.Catalog(ctx, provider); err != nil {
		return err
	}
	return a.Engine.TestProvider(ctx, name, provider)
}

// scratchID names a short-lived plan. Random, not a counter: the CLI and
// the daemon share one database, and their counters would collide.
func scratchID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// matches reports whether every filter key has the value given; a path
// such as tags.Env reaches into maps.
func matches(view map[string]any, filter map[string]string) bool {
	for k, want := range filter {
		var cur any = view
		for _, part := range strings.Split(k, ".") {
			m, ok := cur.(map[string]any)
			if !ok {
				return false
			}
			cur = m[part]
		}
		if fmt.Sprint(cur) != want {
			return false
		}
	}
	return true
}

// ResourceProtect protects a resource from deletion and replacement, or
// lifts the protection (also dropping prevent_destroy from its plan).
func (a *App) ResourceProtect(ctx context.Context, r ResourceRequest, on bool) error {
	plan := ResourcePlanName(r.Provider, r.Type, r.Name)
	p, err := a.Store.GetPlan(ctx, plan)
	if err != nil {
		return fmt.Errorf("no %s named %q", r.Type, r.Name)
	}
	if !on {
		spec, err := engine.Parse([]byte(p.Spec))
		if err != nil {
			return err
		}
		if n := spec.Resources[r.Name]; n != nil && n.Lifecycle != nil && n.Lifecycle.PreventDestroy {
			n.Lifecycle.PreventDestroy = false
			raw, err := json.Marshal(spec)
			if err != nil {
				return err
			}
			p.Spec = string(raw)
			if err := a.Store.UpdatePlan(ctx, p); err != nil {
				return err
			}
		}
	}
	return a.Engine.Protect(ctx, plan, "resource."+r.Name, on)
}

// ErrOverrideSecrets refuses an agent's provider settings that would use
// or redirect stored credentials.
var ErrOverrideSecrets = errors.New("agents may not override settings of a provider configuration that holds secrets, or name secrets in overrides")

// checkOverrides refuses, for anyone but a person, overrides that name
// secrets, and any override of a stored configuration that names
// secrets: an agent changing an endpoint would send the stored
// credentials wherever it points.
func checkOverrides(who actor.Actor, stored, overrides map[string]any) error {
	if who.IsPerson() || len(overrides) == 0 {
		return nil
	}
	if engine.HasSecretRef(overrides) {
		return fmt.Errorf("provider settings name a secret: %w", ErrOverrideSecrets)
	}
	if engine.HasSecretRef(stored) {
		return fmt.Errorf("the stored configuration holds secrets; test or use it as is: %w", ErrOverrideSecrets)
	}
	return nil
}
