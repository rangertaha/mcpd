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
