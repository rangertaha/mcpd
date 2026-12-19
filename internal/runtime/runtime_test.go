package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal/secrets"
	"github.com/rangertaha/mcpd/internal/store"
)

func vault(t *testing.T) (*Vault, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	s, _ := secrets.New(key)
	return NewVault(st, s), st
}

func TestVault(t *testing.T) {
	v, _ := vault(t)
	ctx := context.Background()
	if err := v.Set(ctx, "", "token", "global", ""); err != nil {
		t.Fatal(err)
	}
	v.Set(ctx, "gh", "token", "scoped", "for gh")
	if got, _ := v.Lookup(ctx, "gh", "token"); got != "scoped" {
		t.Fatalf("scoped lookup %q", got)
	}
	if got, _ := v.Lookup(ctx, "other", "token"); got != "global" {
		t.Fatalf("global fallback %q", got)
	}
	env, err := v.Env(ctx, store.Plugin{Name: "gh", Env: map[string]string{"A": "secret:token", "B": "plain"}})
	if err != nil || strings.Join(env, ",") != "A=scoped,B=plain" && strings.Join(env, ",") != "B=plain,A=scoped" {
		t.Fatalf("env %v %v", env, err)
	}
	if _, err := v.Env(ctx, store.Plugin{Name: "gh", Env: map[string]string{"A": "secret:missing"}}); err == nil {
		t.Fatal("missing secret accepted")
	}
	list, _ := v.List(ctx, "", true)
	if len(list) != 2 {
		t.Fatalf("list %d", len(list))
	}
	for _, s := range list {
		if len(s.Value) > 0 {
			t.Fatal("list returned a value")
		}
	}
	for _, bad := range []string{"", "a/b/c", "/x", "x/"} {
		if _, _, err := SplitName(bad); err == nil {
			t.Errorf("SplitName(%q) accepted", bad)
		}
	}
	if err := v.Delete(ctx, "gh", "token"); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.Lookup(ctx, "gh", "token"); got != "global" {
		t.Fatalf("after delete %q", got)
	}
}

func TestSessionsRemote(t *testing.T) {
	v, st := vault(t)
	ctx := context.Background()
	var auth atomic.Value
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo"}, nil)
	type in struct {
		Text string `json:"text"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, i in) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: i.Text}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		h.ServeHTTP(w, r)
	}))
	defer hs.Close()
	v.Set(ctx, "", "tok", "Bearer xyz", "")
	st.PutPlugin(ctx, store.Plugin{Name: "echo", Kind: store.KindMCP, URL: hs.URL, Env: map[string]string{"Authorization": "secret:tok"}, Enabled: true})
	st.PutPlugin(ctx, store.Plugin{Name: "off", Kind: store.KindMCP, URL: hs.URL})
	st.PutPlugin(ctx, store.Plugin{Name: "tf", Kind: store.KindTerraform, Path: "/bin/true", Enabled: true})

	s := NewSessions(v, st.GetPlugin)
	defer s.Close()
	var calls atomic.Int32
	s.Observe = func(string, time.Duration, bool) { calls.Add(1) }
	tools, err := s.Tools(ctx, "echo")
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools %v %v", tools, err)
	}
	res, err := s.Call(ctx, "echo", "echo", map[string]any{"text": "hi"})
	if err != nil || res.Text != "hi" || calls.Load() != 1 {
		t.Fatalf("call %+v %v", res, err)
	}
	if auth.Load() != "Bearer xyz" {
		t.Fatalf("header %v", auth.Load())
	}
	for _, name := range []string{"off", "tf", "missing"} {
		if _, err := s.Call(ctx, name, "echo", nil); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(s.Open()) != 1 || s.Reap(time.Now().Add(-time.Hour)) != 0 {
		t.Fatal("reaped a fresh session")
	}
	if s.Reap(time.Now().Add(time.Hour)) != 1 || len(s.Open()) != 0 {
		t.Fatal("idle session not reaped")
	}
	// Reconnects on next use.
	if res, err := s.Call(ctx, "echo", "echo", map[string]any{"text": "again"}); err != nil || res.Text != "again" {
		t.Fatalf("reconnect %+v %v", res, err)
	}
	s.StartReaper(40 * time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	if len(s.Open()) != 0 {
		t.Fatal("reaper did not close the idle session")
	}
}
