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
			if p := catalog.WriteOnlyLiteral(attrs, engine.WriteOnlyView(spec, n.Config)); p != "" {
				return fmt.Errorf("%s.%s: %s is write-only: give it as ${secret.NAME} or a variable, not a literal value (plans are stored; write-only values never are)", kind, name, p)
			}
			if p := catalog.SensitiveRefLiteral(attrs, engine.WriteOnlyView(spec, n.Config)); p != "" {
				return fmt.Errorf("%s.%s: %s is sensitive: give it as ${secret.NAME} or a variable, not a literal value (plans and state are stored)", kind, name, p)
			}
		}
	}
	return nil
}
