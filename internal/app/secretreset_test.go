package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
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

// A secret rotated or revoked by another process sharing the state (the
// CLI, while the daemon runs) reaches the daemon's open sessions.
func TestSecretChangeFromOtherProcess(t *testing.T) {
	base := t.TempDir()
	daemon, cli := openAt(t, base), openAt(t, base)
	ctx := context.Background()
	hs, auth := authServer(t, nil)
	if err := cli.Vault.Set(ctx, "", "tok", "Bearer old", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AddRemote(ctx, "gh", hs.URL, "http", map[string]string{"Authorization": "secret:tok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Sessions.Call(ctx, "gh", "echo", nil); err != nil || auth.Load() != "Bearer old" {
		t.Fatal(err, auth.Load())
	}
	if err := cli.Vault.Set(ctx, "", "tok", "Bearer new", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Sessions.Call(ctx, "gh", "echo", nil); err != nil || auth.Load() != "Bearer new" {
		t.Fatalf("daemon still sends %v (%v)", auth.Load(), err)
	}
	// An unrelated change does not reconnect.
	open := len(daemon.Sessions.Open())
	if err := cli.Vault.Set(ctx, "", "other", "x", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Sessions.Call(ctx, "gh", "echo", nil); err != nil || len(daemon.Sessions.Open()) != open {
		t.Fatal(err)
	}
	if err := cli.Vault.Delete(ctx, "", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Sessions.Call(ctx, "gh", "echo", nil); err == nil {
		t.Fatal("daemon call worked on a revoked secret")
	}
	daemon.Sessions.Close()
	cli.Sessions.Close()
}

// A secret changed while a session is still connecting is not used once
// the handshake ends.
func TestSecretChangeDuringConnect(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	gate, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hs, auth := authServer(t, func() {
		once.Do(func() { close(gate); <-release })
	})
	if err := a.Vault.Set(ctx, "", "tok", "Bearer old", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddRemote(ctx, "gh", hs.URL, "http", map[string]string{"Authorization": "secret:tok"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := a.Sessions.Call(ctx, "gh", "echo", nil); done <- err }()
	<-gate // the handshake has read the old value and is in flight
	if err := a.Vault.Set(ctx, "", "tok", "Bearer new", ""); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sessions.Call(ctx, "gh", "echo", nil); err != nil || auth.Load() != "Bearer new" {
		t.Fatalf("after the handshake the session sent %v (%v)", auth.Load(), err)
	}
	a.Sessions.Close()
}

// authServer is an MCP server with one echo tool that records the last
// Authorization header; hook, if set, runs before each request.
func authServer(t *testing.T, hook func()) (*httptest.Server, *atomic.Value) {
	t.Helper()
	var auth atomic.Value
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook != nil {
			hook()
		}
		auth.Store(r.Header.Get("Authorization"))
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { hs.CloseClientConnections(); hs.Close() })
	return hs, &auth
}
