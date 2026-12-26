package server

import (
	"context"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// An MCP server recorded by an earlier build is listed without the
// credentials its URL may carry, cannot be used as a provider, and can be
// removed.
func TestOldMCPServerRecord(t *testing.T) {
	c, a := start(t)
	if err := a.Store.PutPlugin(context.Background(), store.Plugin{Name: "q", Kind: store.KindMCP, URL: "https://example.test/mcp?api_key=k3y&team=x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	text, _ := c.call("plugin_list", map[string]any{})
	if strings.Contains(text, "k3y") || !strings.Contains(text, "redacted") {
		t.Fatalf("query secret shown: %s", text)
	}
	if text, isErr := c.call("plugin_schema", map[string]any{"name": "q"}); !isErr || !strings.Contains(text, "not a Terraform provider") {
		t.Fatalf("used as a provider: %s", text)
	}
	c.ok("plugin_remove", map[string]any{"name": "q"})
}
