package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rangertaha/mcpd/internal"
	"github.com/rangertaha/mcpd/internal/store"
)

// ToolResult is the outcome of an MCP tool call.
type ToolResult struct {
	Text       string `json:"text,omitempty"`
	Structured any    `json:"structured,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	// Truncated says the output was cut to the caller's limit.
	Truncated bool `json:"truncated,omitempty"`
}

// ToolError reports whether the tool itself reported an error.
func (r *ToolResult) ToolError() bool { return r != nil && r.IsError }

// Limit keeps at most n bytes of output in all. Text that only repeats
// the structured result (as servers are asked to send it) is dropped; a
// structured result over n is dropped in favour of the cut text; text
// beside a kept structured result gets what is left of n.
func (r *ToolResult) Limit(n int) {
	budget := n
	if r.Structured != nil {
		b, err := json.Marshal(r.Structured)
		if err == nil && sameJSON(b, r.Text) {
			r.Text = ""
		}
		if err != nil || len(b) > n {
			if r.Text == "" {
				r.Text = string(b)
			}
			r.Structured, r.Truncated = nil, true
		} else {
			budget = n - len(b)
		}
	}
	if len(r.Text) > budget {
		cut := budget
		for cut > 0 && !utf8.RuneStart(r.Text[cut]) {
			cut--
		}
		r.Text, r.Truncated = r.Text[:cut], true
	}
}

// sameJSON reports whether text is a JSON encoding of the same value as b.
func sameJSON(b []byte, text string) bool {
	var x, y any
	if json.Unmarshal(b, &x) != nil || json.Unmarshal([]byte(text), &y) != nil {
		return false
	}
	bx, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(bx) == string(by)
}

// Sessions keeps one MCP client session per managed server, opened on
// first use and reused across calls.
type Sessions struct {
	vault *Vault
	get   func(context.Context, string) (store.Plugin, error)

	mu         sync.Mutex
	sessions   map[string]*mcp.ClientSession
	connecting map[string]chan struct{} // closed when the connect attempt ends
	used       map[string]time.Time
	inflight   map[string]int
	gen        map[string]uint64 // bumped by Reset: older connects are stale
	epoch      map[string]int64  // Epoch when each session's settings were read
	fp         map[string]string // fingerprint of those settings
	stop       chan struct{}
	closed     bool

	// Epoch, if set, returns a number that changes whenever a secret or
	// plugin changes, in any process sharing the database. Before each
	// call a session whose epoch is old re-reads its settings and
	// reconnects if they changed, so a rotated or revoked secret is never
	// used again, wherever it was changed.
	Epoch func(context.Context) (int64, error)

	// Observe, if set, is told about every tool call.
	Observe func(server string, d time.Duration, failed bool)
}

// NewSessions returns a session pool. get looks up an installed plugin.
func NewSessions(v *Vault, get func(context.Context, string) (store.Plugin, error)) *Sessions {
	return &Sessions{vault: v, get: get, sessions: map[string]*mcp.ClientSession{}, connecting: map[string]chan struct{}{}, gen: map[string]uint64{},
		epoch: map[string]int64{}, fp: map[string]string{},
		used: map[string]time.Time{}, inflight: map[string]int{}}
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
		t := time.NewTicker(max(idle/4, time.Millisecond))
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

// HandshakeTimeout bounds connecting to an MCP server.
var HandshakeTimeout = time.Minute

// session returns the server's session, connecting if needed. Connecting
// happens outside the lock, so one slow server does not hold up calls to
// others; concurrent callers for the same server wait for one attempt.
func (s *Sessions) session(ctx context.Context, server string) (*mcp.ClientSession, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, errors.New("MCP sessions are closed")
		}
		if cs, ok := s.sessions[server]; ok {
			had := s.epoch[server]
			s.mu.Unlock()
			if s.current(ctx, server, cs, had) {
				return cs, nil
			}
			continue
		}
		if ch, ok := s.connecting[server]; ok {
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		s.connecting[server] = ch
		gen := s.gen[server]
		s.mu.Unlock()
		// The epoch is read before the settings, so a change made during
		// the handshake leaves the session with an old epoch: the next
		// call checks it again.
		var epoch int64
		var fp string
		if s.Epoch != nil {
			epoch, _ = s.Epoch(ctx)
			fp, _ = s.fingerprint(ctx, server)
		}
		cs, err := s.connect(ctx, server)
		s.mu.Lock()
		delete(s.connecting, server)
		if err == nil && !s.closed && s.gen[server] != gen {
			// Reset while connecting: the settings it used are stale.
			s.mu.Unlock()
			close(ch)
			cs.Close()
			continue
		}
		if err == nil {
			if s.closed {
				cs.Close()
				cs, err = nil, errors.New("MCP sessions are closed")
			} else {
				s.sessions[server] = cs
				s.used[server] = time.Now()
				s.epoch[server], s.fp[server] = epoch, fp
			}
		}
		s.mu.Unlock()
		close(ch)
		return cs, err
	}
}

// current reports whether session cs, opened at epoch had, may still be
// used. If the settings epoch moved, it re-reads the server's settings
// (secrets resolved) and drops the session when they differ.
func (s *Sessions) current(ctx context.Context, server string, cs *mcp.ClientSession, had int64) bool {
	if s.Epoch == nil {
		return true
	}
	now, err := s.Epoch(ctx)
	if err != nil || now == had {
		return true // a failed read keeps the session rather than failing calls
	}
	fp, err := s.fingerprint(ctx, server)
	s.mu.Lock()
	if s.sessions[server] != cs {
		s.mu.Unlock()
		return false // replaced meanwhile: look again
	}
	yes, sure := changed(fp, s.fp[server], err)
	if !sure {
		// Could not tell (a cancelled call, a failed read): keep the
		// session, shared with other callers, and check again next time.
		s.mu.Unlock()
		return true
	}
	if !yes {
		if s.epoch[server] < now {
			s.epoch[server] = now
		}
		s.mu.Unlock()
		return true
	}
	s.gen[server]++
	s.mu.Unlock()
	s.drop(server, cs)
	return false
}

// fingerprint hashes what a server's session is started with: its
// plugin settings and resolved env (secret values included).
func (s *Sessions) fingerprint(ctx context.Context, server string) (string, error) {
	p, err := s.get(ctx, server)
	if err != nil {
		return "", err
	}
	env, err := s.vault.Env(ctx, p)
	if err != nil {
		return "", err
	}
	return settingsHash(p, env)
}

func (s *Sessions) connect(ctx context.Context, server string) (*mcp.ClientSession, error) {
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
		cmd.Env = tfplugin.ChildEnv(env...)
		t = &mcp.CommandTransport{Command: cmd}
	default:
		return nil, fmt.Errorf("MCP server %s has neither a path nor a URL", server)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcpd", Version: internal.VERSION}, nil)
	type result struct {
		cs  *mcp.ClientSession
		err error
	}
	done := make(chan result, 1)
	go func() {
		// Not tied to ctx: the session outlives the request that opened it.
		cs, err := client.Connect(context.WithoutCancel(ctx), t, nil)
		done <- result{cs, err}
	}()
	abandon := func() {
		go func() {
			if r := <-done; r.cs != nil {
				r.cs.Close()
			}
		}()
	}
	timer := time.NewTimer(HandshakeTimeout)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("connect to MCP server %s: %w", server, r.err)
		}
		return r.cs, nil
	case <-timer.C:
		abandon()
		return nil, fmt.Errorf("connect to MCP server %s: no answer within %s", server, HandshakeTimeout)
	case <-ctx.Done():
		abandon()
		return nil, ctx.Err()
	}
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
func (s *Sessions) Tools(ctx context.Context, server string) (_ []*mcp.Tool, err error) {
	defer func() { err = redactErr(err) }()
	cs, release, err := s.acquire(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	var out []*mcp.Tool
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			// Only a closed connection is the session's fault: a server
			// without tools answers "method not found", and the session
			// may be serving another caller's long call.
			if errors.Is(err, mcp.ErrConnectionClosed) {
				s.drop(server, cs)
			}
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// Call calls a tool on a server.
func (s *Sessions) Call(ctx context.Context, server, tool string, args map[string]any) (_ *ToolResult, err error) {
	defer func() { err = redactErr(err) }()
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
			s.drop(server, cs)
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

// drop closes a server's session if it is still cs (nil: whatever it is),
// so a failed call does not close a session another caller just opened.
func (s *Sessions) drop(server string, cs *mcp.ClientSession) {
	s.mu.Lock()
	cur, ok := s.sessions[server]
	if !ok || (cs != nil && cur != cs) {
		s.mu.Unlock()
		return
	}
	delete(s.sessions, server)
	s.mu.Unlock()
	cur.Close()
}

// Reset closes a server's session so the next call reconnects, for
// example after its plugin settings change.
func (s *Sessions) Reset(server string) {
	s.mu.Lock()
	s.gen[server]++
	s.mu.Unlock()
	s.drop(server, nil)
}

// Close closes every session.
func (s *Sessions) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	for name, cs := range s.sessions {
		cs.Close()
		delete(s.sessions, name)
	}
}
