package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal"
	"github.com/rangertaha/mcpd/internal/store"
)

// ToolResult is the outcome of an MCP tool call.
type ToolResult struct {
	Text       string `json:"text,omitempty"`
	Structured any    `json:"structured,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
}

// Sessions keeps one MCP client session per managed server, opened on
// first use and reused across calls.
type Sessions struct {
	vault *Vault
	get   func(context.Context, string) (store.Plugin, error)

	mu       sync.Mutex
	sessions map[string]*mcp.ClientSession
	used     map[string]time.Time
	inflight map[string]int
	stop     chan struct{}

	// Observe, if set, is told about every tool call.
	Observe func(server string, d time.Duration, failed bool)
}

// NewSessions returns a session pool. get looks up an installed plugin.
func NewSessions(v *Vault, get func(context.Context, string) (store.Plugin, error)) *Sessions {
	return &Sessions{vault: v, get: get, sessions: map[string]*mcp.ClientSession{}, used: map[string]time.Time{}, inflight: map[string]int{}}
}

// acquire returns a session and marks it in use until release.
func (s *Sessions) acquire(ctx context.Context, server string) (*mcp.ClientSession, func(), error) {
	cs, err := s.session(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	s.inflight[server]++
	s.used[server] = time.Now()
	s.mu.Unlock()
	return cs, func() {
		s.mu.Lock()
		s.inflight[server]--
		s.used[server] = time.Now()
		s.mu.Unlock()
	}, nil
}

// StartReaper closes sessions unused for idle, checking every idle/4,
// until Close.
func (s *Sessions) StartReaper(idle time.Duration) {
	if idle <= 0 {
		return
	}
	s.mu.Lock()
	if s.stop != nil {
		s.mu.Unlock()
		return
	}
	s.stop = make(chan struct{})
	stop := s.stop
	s.mu.Unlock()
	go func() {
		t := time.NewTicker(idle / 4)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.Reap(time.Now().Add(-idle))
			}
		}
	}()
}

// Reap closes sessions not used since before and not in use.
func (s *Sessions) Reap(before time.Time) int {
	s.mu.Lock()
	var closing []*mcp.ClientSession
	for name, cs := range s.sessions {
		if s.inflight[name] == 0 && s.used[name].Before(before) {
			closing = append(closing, cs)
			delete(s.sessions, name)
			delete(s.used, name)
		}
	}
	s.mu.Unlock()
	for _, cs := range closing {
		cs.Close()
	}
	return len(closing)
}

// Open lists servers with an open session.
func (s *Sessions) Open() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sessions))
	for n := range s.sessions {
		out = append(out, n)
	}
	return out
}

func (s *Sessions) session(ctx context.Context, server string) (*mcp.ClientSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs, ok := s.sessions[server]; ok {
		return cs, nil
	}
	p, err := s.get(ctx, server)
	if err != nil {
		return nil, err
	}
	if p.Kind != store.KindMCP {
		return nil, fmt.Errorf("plugin %s is a %s plugin, not an MCP server", server, p.Kind)
	}
	if !p.Enabled {
		return nil, fmt.Errorf("MCP server %s is disabled (mcpd plugin enable %s)", server, server)
	}
	env, err := s.vault.Env(ctx, p)
	if err != nil {
		return nil, err
	}
	var t mcp.Transport
	switch {
	case p.URL != "":
		// For remote servers, env entries are sent as HTTP headers.
		hdr := http.Header{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			hdr.Set(k, v)
		}
		hc := &http.Client{Transport: headerRT{hdr}}
		if p.Transport == "sse" {
			t = &mcp.SSEClientTransport{Endpoint: p.URL, HTTPClient: hc}
		} else {
			t = &mcp.StreamableClientTransport{Endpoint: p.URL, HTTPClient: hc}
		}
	case p.Path != "":
		// Not tied to ctx: the session outlives the request that opened it.
		cmd := exec.Command(p.Path, p.Args...)
		cmd.Env = append(cmd.Environ(), env...)
		t = &mcp.CommandTransport{Command: cmd}
	default:
		return nil, fmt.Errorf("MCP server %s has neither a path nor a URL", server)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcpd", Version: internal.VERSION}, nil)
	cs, err := client.Connect(context.WithoutCancel(ctx), t, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to MCP server %s: %w", server, err)
	}
	s.sessions[server] = cs
	s.used[server] = time.Now()
	return cs, nil
}

type headerRT struct{ h http.Header }

func (rt headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range rt.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Tools lists a server's tools.
func (s *Sessions) Tools(ctx context.Context, server string) ([]*mcp.Tool, error) {
	cs, release, err := s.acquire(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	var out []*mcp.Tool
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			s.drop(server)
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// Call calls a tool on a server.
func (s *Sessions) Call(ctx context.Context, server, tool string, args map[string]any) (*ToolResult, error) {
	cs, release, err := s.acquire(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	start := time.Now()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if s.Observe != nil {
		s.Observe(server, time.Since(start), err != nil || res.IsError)
	}
	if err != nil {
		if errors.Is(err, mcp.ErrConnectionClosed) {
			s.drop(server)
		}
		return nil, fmt.Errorf("%s.%s: %w", server, tool, err)
	}
	return Result(res), nil
}

// Result flattens a CallToolResult.
func Result(res *mcp.CallToolResult) *ToolResult {
	out := &ToolResult{Structured: res.StructuredContent, IsError: res.IsError}
	var parts []string
	for _, c := range res.Content {
		switch x := c.(type) {
		case *mcp.TextContent:
			parts = append(parts, x.Text)
		default:
			if b, err := json.Marshal(c); err == nil {
				parts = append(parts, string(b))
			}
		}
	}
	out.Text = strings.Join(parts, "\n")
	return out
}

func (s *Sessions) drop(server string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs, ok := s.sessions[server]; ok {
		cs.Close()
		delete(s.sessions, server)
	}
}

// Reset closes a server's session so the next call reconnects, for
// example after its plugin settings change.
func (s *Sessions) Reset(server string) { s.drop(server) }

// Close closes every session.
func (s *Sessions) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	for name, cs := range s.sessions {
		cs.Close()
		delete(s.sessions, name)
	}
}
