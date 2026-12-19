package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rangertaha/mcpd/internal/store"
)

// server_call cuts long output to max_output, sends structured results
// once, and keeps a downstream tool's error an error.
func TestServerCallOutput(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "big"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "log"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("é", 1<<20)}}}, nil, nil
	})
	type out struct {
		N int `json:"n"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "count"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, out, error) {
		return nil, out{N: 7}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "fail"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "no such bucket"}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "big", Kind: store.KindMCP, URL: hs.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	r := c.ok("server_call", map[string]any{"server": "big", "tool": "log", "max_output": 1001})
	if txt, _ := r["text"].(string); r["truncated"] != true || len(txt) > 1001 || len(txt) < 990 || strings.ContainsRune(txt, '\uFFFD') {
		t.Fatalf("cut: truncated=%v len=%d", r["truncated"], len(txt))
	}
	if r := c.ok("server_call", map[string]any{"server": "big", "tool": "log"}); len(r["text"].(string)) > 1<<20 {
		t.Fatal("default limit not applied")
	}
	r = c.ok("server_call", map[string]any{"server": "big", "tool": "count"})
	if _, dup := r["text"]; dup || r["structured"].(map[string]any)["n"] != float64(7) {
		t.Fatalf("structured: %v", r)
	}
	res, isErr := c.call("server_call", map[string]any{"server": "big", "tool": "fail"})
	if !isErr || !strings.Contains(res, "no such bucket") {
		t.Fatalf("downstream error: error=%v %s", isErr, res)
	}
}

// A tool that echoes a secret argument in its error: the secret reaches
// neither the run report nor the change history.
func TestToolErrorSecretScrubbed(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "keys"}, nil)
	type in struct {
		Key string `json:"api_key"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "auth"}, func(_ context.Context, _ *mcp.CallToolRequest, i in) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "invalid key " + i.Key}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "keys", Kind: store.KindMCP, URL: hs.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	c.ok("secret_set", map[string]any{"name": "mcp/k", "value": "sk-live-0123456789"})
	spec := map[string]any{"resources": map[string]any{"login": map[string]any{"type": "mcp_call", "config": map[string]any{
		"server": "keys", "tool": "auth", "arguments": map[string]any{"api_key": "${secret.k}"}}}}}
	rep, _ := c.call("plan_run", map[string]any{"name": "k", "spec": spec, "action": "apply"})
	hist, _ := c.call("state_history", map[string]any{"plan": "k"})
	runs, _ := c.call("run_list", map[string]any{"plan": "k"})
	for _, w := range []struct{ what, text string }{{"history", hist}, {"runs", runs}, {"report", rep}} {
		what, text := w.what, w.text
		if strings.Contains(text, "sk-live-0123456789") {
			t.Fatalf("secret in %s: %s", what, text)
		}
	}
	if !strings.Contains(rep, "invalid key (sensitive)") {
		t.Fatalf("error lost: %s", rep)
	}
}
