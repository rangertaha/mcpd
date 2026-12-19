package app

import (
	"context"
	"fmt"

	"github.com/rangertaha/mcpd/internal/catalog"
	"github.com/rangertaha/mcpd/internal/engine"
)

// CheckSpecSecrets refuses literal write-only and sensitive values before
// a spec is stored, for providers whose schema is cached, so no secret is
// saved in clear. The engine checks again at run time for the rest.
func (a *App) CheckSpecSecrets(ctx context.Context, spec *engine.Spec) error {
	for _, kind := range []string{"resource", "data"} {
		nodes := spec.Resources
		if kind == "data" {
			nodes = spec.Data
		}
		for name, n := range nodes {
			if n == nil {
				continue
			}
			plugin := engine.ProviderKey(n)
			if p, ok := spec.Providers[plugin]; ok && p.Plugin != "" {
				plugin = p.Plugin
			}
			cat, err := a.CachedCatalog(ctx, plugin)
			if err != nil || cat == nil {
				continue
			}
			t, err := cat.Type(n.Type)
			if err != nil {
				continue
			}
			attrs := t.Resource
			if kind == "data" {
				attrs = t.Data
			}
			view := engine.WriteOnlyView(spec, n.Config)
			for _, c := range []struct {
				what string
				find func([]*catalog.Attr, map[string]any) string
			}{{"write-only", catalog.WriteOnlyLiteral}, {"sensitive", catalog.SensitiveRefLiteral}} {
				p := c.find(attrs, view)
				if p == "" {
					continue
				}
				var err error = &engine.LiteralError{Path: p, What: c.what}
				if in := spec.DefaultSource(n.Config, p); in != "" {
					err = engine.DefaultLiteral(p, c.what, in)
				}
				return fmt.Errorf("%s.%s: %w", kind, name, err)
			}
		}
	}
	return nil
}
