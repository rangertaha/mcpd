package server

import (
	"context"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/store"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/catalog"
)

type typeListIn struct {
	Provider string `json:"provider"`
	Search   string `json:"search,omitempty" jsonschema:"only types whose name or description contains this"`
}

type typeIn struct {
	Provider string `json:"provider"`
	Type     string `json:"type" jsonschema:"type name, with or without the provider prefix"`
}

type resIn struct {
	Provider string         `json:"provider"`
	Type     string         `json:"type" jsonschema:"type name, with or without the provider prefix"`
	Name     string         `json:"name" jsonschema:"mcpd's name for the resource"`
	Profile  string         `json:"profile,omitempty" jsonschema:"stored provider configuration (default: the plugin's own)"`
	Config   map[string]any `json:"provider_config,omitempty" jsonschema:"provider settings overriding the profile"`
}

type resListIn struct {
	Provider      string            `json:"provider"`
	Type          string            `json:"type"`
	MaxItems      int               `json:"max_items,omitempty"`
	StartingToken string            `json:"starting_token,omitempty"`
	Filter        map[string]string `json:"filter,omitempty" jsonschema:"only resources whose attributes have these values (tags.Env reaches into maps)"`
}

type resGetIn struct {
	resIn
	Refresh bool `json:"refresh,omitempty" jsonschema:"read it from the provider first"`
}

type resChangeIn struct {
	resIn
	Attributes   map[string]any `json:"attributes,omitempty" jsonschema:"attributes to set (see type_describe); sensitive ones as ${secret.NAME}"`
	Unset        []string       `json:"unset,omitempty" jsonschema:"update: attributes to clear"`
	DryRun       bool           `json:"dry_run,omitempty" jsonschema:"plan only: show the change, change nothing"`
	AllowReplace bool           `json:"allow_replace,omitempty" jsonschema:"update: allow a change that destroys and recreates the resource"`
	Lifecycle    *lifecycleIn   `json:"lifecycle,omitempty" jsonschema:"create/update: lifecycle settings to change (others are kept)"`
}

type lifecycleIn struct {
	PreventDestroy      *bool     `json:"prevent_destroy,omitempty" jsonschema:"refuse deleting or replacing it; agents cannot lift this, only a person can"`
	IgnoreChanges       *[]string `json:"ignore_changes,omitempty" jsonschema:"attributes whose changes are ignored: name, name.key or all"`
	CreateBeforeDestroy *bool     `json:"create_before_destroy,omitempty" jsonschema:"on replacement, create the new object before deleting the old"`
}

type resImportIn struct {
	resIn
	ID         string         `json:"id" jsonschema:"the provider's id of the existing object"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

type dataIn struct {
	Provider   string         `json:"provider"`
	Type       string         `json:"type"`
	Attributes map[string]any `json:"attributes,omitempty"`
	Profile    string         `json:"profile,omitempty"`
	Config     map[string]any `json:"provider_config,omitempty"`
}

type provTestIn struct {
	Provider string         `json:"provider"`
	Profile  string         `json:"profile,omitempty"`
	Config   map[string]any `json:"provider_config,omitempty"`
}

func (h *handlers) typeOf(ctx context.Context, provider, typ string) (*catalog.Provider, *catalog.Type, error) {
	cat, err := h.a.Catalog(ctx, provider)
	if err != nil {
		return nil, nil, err
	}
	t, err := cat.Type(typ)
	return cat, t, err
}

// checkConfig applies the attribute rules to provider settings.
func (h *handlers) checkConfig(ctx context.Context, provider string, cfg map[string]any) error {
	if len(cfg) == 0 {
		return nil
	}
	cat, err := h.a.Catalog(ctx, provider)
	if err != nil {
		return err
	}
	if err := checkAttrs(cat.Config, cfg); err != nil {
		return fmt.Errorf("provider_config: %w", err)
	}
	return nil
}

func (in resIn) request(t *catalog.Type) app.ResourceRequest {
	return app.ResourceRequest{Provider: in.Provider, Type: t.Name, Name: in.Name, Profile: in.Profile, Config: in.Config}
}

// checkAttrs refuses unknown, computed-only and plain sensitive values.
func checkAttrs(attrs []*catalog.Attr, set map[string]any) error {
	by := map[string]*catalog.Attr{}
	for _, a := range attrs {
		by[a.Name] = a
	}
	for k, v := range set {
		a, ok := by[k]
		switch {
		case !ok:
			return fmt.Errorf("unknown attribute %q (see type_describe)", k)
		case !a.Settable():
			return fmt.Errorf("%s is computed by the provider and cannot be set", k)
		case a.Sensitive:
			if s, _ := v.(string); !strings.HasPrefix(s, "${secret.") {
				return fmt.Errorf("%s is sensitive: give ${secret.NAME} (store it with secret_set), never the value", k)
			}
		}
	}
	return nil
}

func (h *handlers) registerProviders(s *mcp.Server) {
	a := h.a
	tool(s, "provider_list", "List Terraform providers (built-in and installed) whose resources agents can manage with resource_* tools. Start here, then type_list.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (any, error) {
			names, err := a.ProviderNames(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]map[string]any, 0, len(names))
			for _, n := range names {
				e := map[string]any{"name": n}
				if c, err := a.CachedCatalog(ctx, n); err == nil {
					e["version"], e["types"] = c.Version, len(c.Types)
				}
				out = append(out, e)
			}
			return out, nil
		})
	tool(s, "type_list", "List a provider's resource types and data sources, with the verbs each supports. Then type_describe one.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in typeListIn) (any, error) {
			cat, err := a.Catalog(ctx, in.Provider)
			if err != nil {
				return nil, err
			}
			q := strings.ToLower(in.Search)
			var out []map[string]any
			for _, t := range cat.Types {
				if q != "" && !strings.Contains(strings.ToLower(t.Name+" "+t.Description), q) {
					continue
				}
				out = append(out, map[string]any{"type": t.Name, "verbs": t.Verbs(), "description": firstLine(t.Description)})
			}
			return out, nil
		})
	tool(s, "type_describe", "Describe one type: a JSON Schema of the attributes to set, computed attributes, verbs and their safety (read-only, mutating, destructive).", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in typeIn) (any, error) {
			cat, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			out := map[string]any{"provider": cat.Name, "type": t.Name, "description": t.Description}
			safety := map[string]string{}
			for _, v := range t.Verbs() {
				safety[v] = catalog.Safety(v)
			}
			out["verbs"] = safety
			if t.IsResource {
				out["resource_schema"] = catalog.JSONSchema(t.Resource)
			}
			if t.IsData {
				out["data_schema"] = catalog.JSONSchema(t.Data)
			}
			out["provider_config_schema"] = catalog.JSONSchema(cat.Config)
			return out, nil
		})
	tool(s, "provider_test", "Start a provider with a configuration and check that it is accepted.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in provTestIn) (any, error) {
			if err := h.checkConfig(ctx, in.Provider, in.Config); err != nil {
				return nil, err
			}
			if err := a.ProviderTest(ctx, in.Provider, in.Profile, in.Config); err != nil {
				return nil, err
			}
			return map[string]any{"provider": in.Provider, "ok": true}, nil
		})
	tool(s, "resource_list", "List resources of a type that mcpd manages (from state; no provider calls). Paged with max_items and starting_token.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in resListIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			items, next, err := a.ResourceList(ctx, in.Provider, t.Name, in.StartingToken, in.MaxItems, in.Filter)
			if err != nil {
				return nil, err
			}
			return map[string]any{"items": items, "next_token": next}, nil
		})
	tool(s, "resource_get", "A managed resource's recorded attributes (sensitive values masked). With refresh, read from the provider first.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in resGetIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			return a.ResourceGet(ctx, in.request(t), in.Refresh)
		})
	change := func(verb string) func(context.Context, *mcp.CallToolRequest, resChangeIn) (any, error) {
		return func(ctx context.Context, _ *mcp.CallToolRequest, in resChangeIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			if !t.IsResource {
				return nil, fmt.Errorf("%s is a data source; use data_read", t.Name)
			}
			if err := checkAttrs(t.Resource, in.Attributes); err != nil {
				return nil, err
			}
			if err := h.checkConfig(ctx, in.Provider, in.Config); err != nil {
				return nil, err
			}
			r := in.request(t)
			r.Attrs, r.Unset = in.Attributes, in.Unset
			lcChange := false
			if lc := in.Lifecycle; lc != nil && verb != "delete" {
				if lc.PreventDestroy != nil && !*lc.PreventDestroy {
					if p, err := a.Store.GetResource(ctx, app.ResourcePlanName(in.Provider, t.Name, in.Name), "resource."+in.Name); err == nil && p.Protected {
						return nil, errors.New("prevent_destroy can only be lifted by a person (mcpd p PROVIDER TYPE unprotect)")
					}
				}
				r.PreventDestroy, r.IgnoreChanges, r.CreateBeforeDestroy = lc.PreventDestroy, lc.IgnoreChanges, lc.CreateBeforeDestroy
				lcChange = true
			}
			if verb == "create" {
				if r.Attrs, err = a.WithDefaults(ctx, in.Provider, in.Profile, t.Resource, in.Attributes); err != nil {
					return nil, err
				}
			}
			ch, err := a.ResourceChange(ctx, verb, r)
			if err != nil {
				if ch != nil && ch.Report != nil {
					return nil, fmt.Errorf("%w (plan: %s)", err, ch.Report.Summary)
				}
				return nil, err
			}
			if in.DryRun {
				return ch.Report, ch.Cancel(ctx)
			}
			if app.Replaces(ch.Report) && verb == "update" && !in.AllowReplace {
				_ = ch.Cancel(ctx)
				return map[string]any{"refused": "this update replaces the resource (destroys and recreates it); call again with allow_replace=true to proceed", "plan": ch.Report}, nil
			}
			if !lcChange && noChanges(ch.Report) {
				_ = ch.Cancel(ctx)
				return ch.Report, nil
			}
			return ch.Commit(ctx)
		}
	}
	tool(s, "resource_create", "Create a resource of any provider type in one call: mcpd plans and applies it and records its state. dry_run shows the plan only.", write, change("create"))
	tool(s, "resource_update", "Change a managed resource's attributes; others keep their values. Refuses a replacement unless allow_replace. dry_run shows the plan only.", write, change("update"))
	tool(s, "resource_protect", "Protect a managed resource: deletes and replacements are refused until a person lifts it. Agents cannot unprotect.", write,
		func(ctx context.Context, _ *mcp.CallToolRequest, in resIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			if err := a.ResourceProtect(ctx, in.request(t), true); err != nil {
				return nil, err
			}
			return map[string]any{"protected": in.Name}, nil
		})
	tool(s, "resource_delete", "Delete a managed resource from its provider and forget it. dry_run shows the plan only.", destructive, change("delete"))
	tool(s, "resource_import", "Manage an existing object by its provider id; its current attributes become its configuration.", write,
		func(ctx context.Context, _ *mcp.CallToolRequest, in resImportIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			if err := checkAttrs(t.Resource, in.Attributes); err != nil {
				return nil, err
			}
			r := in.request(t)
			r.Attrs, r.ID = in.Attributes, in.ID
			return a.ResourceImport(ctx, r, t)
		})
	tool(s, "data_read", "Read a data source once (nothing is stored). Returns all its attributes.", readOnly,
		func(ctx context.Context, _ *mcp.CallToolRequest, in dataIn) (any, error) {
			_, t, err := h.typeOf(ctx, in.Provider, in.Type)
			if err != nil {
				return nil, err
			}
			if !t.IsData {
				return nil, errors.New(t.Name + " is not a data source; use resource_get for managed resources")
			}
			if err := checkAttrs(t.Data, in.Attributes); err != nil {
				return nil, err
			}
			if err := h.checkConfig(ctx, in.Provider, in.Config); err != nil {
				return nil, err
			}
			attrs, err := a.WithDefaults(ctx, in.Provider, in.Profile, t.Data, in.Attributes)
			if err != nil {
				return nil, err
			}
			return a.DataRead(ctx, app.ResourceRequest{Provider: in.Provider, Type: t.Name, Profile: in.Profile, Config: in.Config, Attrs: attrs})
		})
}

// noChanges reports whether a plan changes nothing.
func noChanges(rep *engine.Report) bool {
	if rep == nil {
		return false
	}
	for _, n := range rep.Nodes {
		if n.Action != store.ActionNoop && n.Action != store.ActionRead {
			return false
		}
	}
	return true
}
