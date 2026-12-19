package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A rotated or revoked secret is not used by an MCP session opened with
// its old value; sessions that do not use it are left open.
func TestSecretChangeResetsSessions(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	var auth atomic.Value
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		h.ServeHTTP(w, r)
	}))
	defer hs.Close()
	defer a.Sessions.Close() // before the server, which waits for open streams
	if err := a.Vault.Set(ctx, "", "tok", "Bearer old", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddRemote(ctx, "gh", hs.URL, "http", map[string]string{"Authorization": "secret:tok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddRemote(ctx, "other", hs.URL, "http", nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"gh", "other"} {
		if _, err := a.Sessions.Call(ctx, s, "echo", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Vault.Set(ctx, "", "tok", "Bearer new", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sessions.Call(ctx, "gh", "echo", nil); err != nil {
		t.Fatal(err)
	}
	if got := auth.Load(); got != "Bearer new" {
		t.Fatalf("after rotation the session sent %v", got)
	}
	open := map[string]bool{}
	for _, s := range a.Sessions.Open() {
		open[s] = true
	}
	if !open["other"] {
		t.Fatal("a session not using the secret was reset")
	}
	if err := a.Vault.Delete(ctx, "", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sessions.Call(ctx, "gh", "echo", nil); err == nil {
		t.Fatal("call worked on a revoked secret")
	}
}
