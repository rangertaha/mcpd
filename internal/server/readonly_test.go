package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal/store"
)

// Read-only agents can't run commands or tools through data sources,
// plans or refreshes.
func TestReadOnlyDataSources(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()

	var writes atomic.Int32
	srv := mcp.NewServer(&mcp.Implementation{Name: "tools"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "look", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "seen"}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "wipe"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		writes.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "wiped"}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "tools", Kind: store.KindMCP, URL: hs.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// A plan with a data source that would run a command.
	c.ok("plan_create", map[string]any{"name": "probe", "spec": map[string]any{
		"data": map[string]any{"x": map[string]any{"type": "ssh_exec", "config": map[string]any{
			"connection": map[string]any{"host": "127.0.0.1", "user": "u", "port": 1, "password_secret": "pw"}, "command": "rm -rf /tmp/x"}}},
	}})

	a.Config.ReadOnly = true
	ro := startWith(t, a)
	expectRefused := func(tool string, in map[string]any) {
		t.Helper()
		res, isErr := ro.call(tool, in)
		if !strings.Contains(res, "read-only") {
			t.Fatalf("%s not refused (error=%v): %s", tool, isErr, res)
		}
	}
	expectRefused("data_read", map[string]any{"provider": "ssh", "type": "exec", "attributes": map[string]any{
		"connection": map[string]any{"host": "127.0.0.1", "user": "u", "port": 1, "password_secret": "pw"}, "command": "id"}})
	expectRefused("plan_run", map[string]any{"name": "probe", "action": "plan"})
	expectRefused("data_read", map[string]any{"provider": "mcp", "type": "read", "attributes": map[string]any{"server": "tools", "tool": "wipe"}})
	if writes.Load() != 0 {
		t.Fatal("the unmarked tool ran")
	}
	// Tools their server marks read-only are fine.
	if r := ro.ok("data_read", map[string]any{"provider": "mcp", "type": "read", "attributes": map[string]any{"server": "tools", "tool": "look"}}); r["text"] != "seen" {
		t.Fatalf("read-only tool: %v", r)
	}

	// Refresh writes state: refused.
	a.Config.ReadOnly = false
	dir := t.TempDir()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f", "attributes": map[string]any{"filename": dir + "/f", "content": "x"}})
	expectRefused("resource_get", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f", "refresh": true})
	ro.ok("resource_get", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f"})
}
