package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/policy"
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
	ctx := actor.With(context.Background(), actor.DefaultPerson)
	if err := v.Set(ctx, "", "token", "global", ""); err != nil {
		t.Fatal(err)
	}
	v.Set(ctx, "gh", "token", "scoped", "for gh")
	use := func(plugin string) policy.Use {
		return policy.Use{Requester: actor.DefaultPerson, Author: actor.DefaultPerson, Sink: policy.SinkStoredConfig, SetBy: actor.DefaultPerson, Plugin: plugin}
	}
	if got, _ := v.Resolve(ctx, use("gh"), "token"); got != "scoped" {
		t.Fatalf("scoped lookup %q", got)
	}
	if got, _ := v.Resolve(ctx, use("other"), "token"); got != "global" {
		t.Fatalf("global fallback %q", got)
	}
	env, err := v.Env(ctx, store.Plugin{Name: "gh", ConfigBy: "person:default", Env: map[string]string{"A": "secret:token", "B": "plain"}})
	if err != nil || strings.Join(env, ",") != "A=scoped,B=plain" && strings.Join(env, ",") != "B=plain,A=scoped" {
		t.Fatalf("env %v %v", env, err)
	}
	if _, err := v.Env(ctx, store.Plugin{Name: "gh", ConfigBy: "person:default", Env: map[string]string{"A": "secret:missing"}}); err == nil {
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
	if got, _ := v.Resolve(ctx, use("gh"), "token"); got != "global" {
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

// One MCP server that never answers must not hold up calls to others,
// and its connect attempt times out.
func TestSessionsHungServer(t *testing.T) {
	v, st := vault(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	ok := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer func() { close(release); hung.CloseClientConnections(); hung.Close() }()
	st.PutPlugin(ctx, store.Plugin{Name: "ok", Kind: store.KindMCP, URL: ok.URL, Enabled: true})
	st.PutPlugin(ctx, store.Plugin{Name: "hung", Kind: store.KindMCP, URL: hung.URL, Enabled: true})

	old := HandshakeTimeout
	HandshakeTimeout = 700 * time.Millisecond
	defer func() { HandshakeTimeout = old }()
	s := NewSessions(v, st.GetPlugin)
	defer func() { s.Close(); ok.CloseClientConnections(); ok.Close() }()

	hungErr := make(chan error, 1)
	go func() {
		_, err := s.Call(ctx, "hung", "x", nil)
		hungErr <- err
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if res, err := s.Call(ctx, "ok", "echo", nil); err != nil || res.Text != "ok" {
		t.Fatalf("ok server: %v", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("a hung server held up another for %s", d)
	}
	select {
	case err := <-hungErr:
		if err == nil || !strings.Contains(err.Error(), "no answer") {
			t.Fatalf("hung: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hung connect never timed out")
	}

	// Dropping a stale session leaves the current one alone.
	s.mu.Lock()
	cur := s.sessions["ok"]
	s.mu.Unlock()
	s.drop("ok", &mcp.ClientSession{})
	s.mu.Lock()
	same := s.sessions["ok"] == cur
	s.mu.Unlock()
	if !same {
		t.Fatal("dropped another caller's session")
	}
	// A cancelled call does not drop a healthy session.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = s.Tools(cctx, "ok")
	s.mu.Lock()
	same = s.sessions["ok"] == cur
	s.mu.Unlock()
	if !same {
		t.Fatal("a cancelled call dropped the session")
	}
}

// A Reset while a session is connecting is not lost: the session made
// with the old settings is discarded and the new settings are used.
func TestSessionsResetWhileConnecting(t *testing.T) {
	v, st := vault(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var auth atomic.Value
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("X-Key"))
		h.ServeHTTP(w, r)
	}))
	defer hs.Close()
	st.PutPlugin(ctx, store.Plugin{Name: "echo", Kind: store.KindMCP, URL: hs.URL, Env: map[string]string{"X-Key": "old"}, Enabled: true})

	reading, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	get := func(ctx context.Context, name string) (store.Plugin, error) {
		p, err := st.GetPlugin(ctx, name)
		if first.CompareAndSwap(false, true) {
			close(reading)
			<-release // settings change and Reset happen now
		}
		return p, err
	}
	s := NewSessions(v, get)
	defer s.Close()
	done := make(chan error, 1)
	go func() { _, err := s.Tools(ctx, "echo"); done <- err }()
	<-reading
	st.PutPlugin(ctx, store.Plugin{Name: "echo", Kind: store.KindMCP, URL: hs.URL, Env: map[string]string{"X-Key": "new"}, Enabled: true})
	s.Reset("echo")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(ctx, "echo", "echo", nil); err != nil || auth.Load() != "new" {
		t.Fatalf("stale session kept: key %v %v", auth.Load(), err)
	}
}

// Errors from a remote MCP server never show the API key in its URL.
func TestSessionErrorsRedactURL(t *testing.T) {
	v, st := vault(t)
	ctx := context.Background()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := hs.URL + "/mcp?api_key=k3y"
	hs.Close() // connection refused: the HTTP error prints the URL
	st.PutPlugin(ctx, store.Plugin{Name: "r", Kind: store.KindMCP, URL: url, Enabled: true})
	s := NewSessions(v, st.GetPlugin)
	defer s.Close()
	_, err := s.Tools(ctx, "r")
	if err == nil || strings.Contains(err.Error(), "k3y") {
		t.Fatalf("tools error: %v", err)
	}
	if _, err := s.Call(ctx, "r", "x", nil); err == nil || strings.Contains(err.Error(), "k3y") {
		t.Fatalf("call error: %v", err)
	}
	if RedactURL("https://u:p@h/x?a=1") != "https://redacted@h/x?a=redacted" {
		t.Fatal(RedactURL("https://u:p@h/x?a=1"))
	}
}

// A server without tools answers tools/list with an error; that is no
// reason to close the session another caller may be using.
func TestSessionsToolsErrorKeepsSession(t *testing.T) {
	v, st := vault(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "docs"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "t"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				return nil, errors.New("method not found")
			}
			return next(ctx, method, req)
		}
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { hs.CloseClientConnections(); hs.Close() }()
	st.PutPlugin(ctx, store.Plugin{Name: "docs", Kind: store.KindMCP, URL: hs.URL, Enabled: true})
	s := NewSessions(v, st.GetPlugin)
	defer s.Close()
	if _, err := s.Tools(ctx, "docs"); err == nil {
		t.Fatal("tools/list error not reported")
	}
	if len(s.Open()) != 1 {
		t.Fatal("tools/list error closed the session")
	}
}

// Limit bounds the whole result: structured output plus text beside it.
func TestToolResultLimitTotal(t *testing.T) {
	r := &ToolResult{Structured: map[string]any{"rows": strings.Repeat("x", 600)}, Text: strings.Repeat("y", 1000)}
	r.Limit(1000)
	b, _ := json.Marshal(r.Structured)
	if r.Structured == nil || len(b)+len(r.Text) > 1000 || !r.Truncated {
		t.Fatalf("total %d (structured %d, text %d), truncated=%v", len(b)+len(r.Text), len(b), len(r.Text), r.Truncated)
	}
	small := &ToolResult{Structured: map[string]any{"n": 1}, Text: "done"}
	if small.Limit(1000); small.Text != "done" || small.Truncated {
		t.Fatalf("small result changed: %+v", small)
	}
}
