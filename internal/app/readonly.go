package app

import (
	"context"
	"fmt"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/engine"
)

// dataGuard vets data sources for read-only agents. Besides the engine's
// command-running types, mcp_read may only call tools their server marks
// read-only (readOnlyHint).
func (a *App) dataGuard(ctx context.Context, provider, typ string, cfg cty.Value) error {
	if err := engine.CheckData(ctx, provider, typ, cfg); err != nil {
		return err
	}
	if typ != "mcp_read" {
		return nil
	}
	server, tool := attrString(cfg, "server"), attrString(cfg, "tool")
	tools, err := a.Sessions.Tools(ctx, server)
	if err != nil {
		return err
	}
	for _, t := range tools {
		if t.Name == tool {
			if t.Annotations != nil && t.Annotations.ReadOnlyHint {
				return nil
			}
			return fmt.Errorf("%w: %s tool %s is not marked read-only by its server", engine.ErrReadOnly, server, tool)
		}
	}
	return fmt.Errorf("%s has no tool %q", server, tool)
}

func attrString(v cty.Value, name string) string {
	if v.IsNull() || !v.IsKnown() || !v.Type().IsObjectType() || !v.Type().HasAttribute(name) {
		return ""
	}
	a := v.GetAttr(name)
	if a.IsNull() || !a.IsKnown() || a.Type() != cty.String {
		return ""
	}
	return a.AsString()
}
