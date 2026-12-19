package server

import (
	"strings"
	"testing"
)

// Agents never see credentials a remote MCP URL may carry.
func TestRemoteURLRedacted(t *testing.T) {
	c, _ := start(t)
	if text, isErr := c.call("plugin_add_remote", map[string]any{"name": "u", "url": "https://bob:pw@example.test/mcp"}); !isErr || strings.Contains(text, "pw") {
		t.Fatalf("URL with credentials accepted or echoed: %s", text)
	}
	c.ok("plugin_add_remote", map[string]any{"name": "q", "url": "https://example.test/mcp?api_key=k3y&team=x"})
	text, _ := c.call("plugin_list", map[string]any{})
	if strings.Contains(text, "k3y") || !strings.Contains(text, "redacted") {
		t.Fatalf("query secret shown: %s", text)
	}
}
