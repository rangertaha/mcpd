package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/paths"
)

func openDirs(t *testing.T, base string) *app.App {
	t.Helper()
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	a, err := app.Open(context.Background(), paths.Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s"),
		Cache: filepath.Join(base, "k"), Runtime: filepath.Join(base, "r")}, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func answers(sock string) bool {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// A second serve never takes a live daemon's socket, and a daemon's
// shutdown removes only its own.
func TestServeKeepsLiveSocket(t *testing.T) {
	base := t.TempDir()
	first, second := openDirs(t, base), openDirs(t, base)
	sock := first.Dirs.Socket()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, first, log, "") }()
	for i := 0; !answers(sock); i++ {
		if i > 200 {
			t.Fatal("daemon not serving")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := serve(context.Background(), second, log, ""); !errors.Is(err, errServing) {
		t.Fatalf("second serve: %v", err)
	}
	if !answers(sock) {
		t.Fatal("second serve took the daemon's socket")
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if answers(sock) {
		t.Fatal("socket still answers after shutdown")
	}
	// A listener from a daemon that takes no lock (an older mcpd) is
	// left alone too.
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if err := serve(context.Background(), second, log, ""); !errors.Is(err, errServing) {
		t.Fatalf("serve over an answering socket: %v", err)
	}
	if !answers(sock) {
		t.Fatal("serve removed an answering socket")
	}
}

// syncBuf is a goroutine-safe log buffer.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// Serving over HTTP logs where the bearer token is, a file that exists
// and holds it, not a command that does not.
func TestServeLogsTokenFile(t *testing.T) {
	a := openDirs(t, t.TempDir())
	var buf syncBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, a, log, "127.0.0.1:0") }()
	for i := 0; !strings.Contains(buf.String(), "serving MCP over HTTP"); i++ {
		if i > 300 {
			t.Fatalf("not serving over HTTP: %s", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(a.Dirs.State, "http.token")
	if out := buf.String(); !strings.Contains(out, "token_file="+p) || strings.Contains(out, "mcpd token") {
		t.Fatalf("log: %s", out)
	}
	if b, err := os.ReadFile(p); err != nil || len(strings.TrimSpace(string(b))) != 64 {
		t.Fatalf("token file: %q %v", b, err)
	}
}

// An agent's open event stream does not hold up shutdown.
func TestServeShutdownEndsStreams(t *testing.T) {
	a := openDirs(t, t.TempDir())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, a, log, "") }()
	sock := a.Dirs.Socket()
	for i := 0; !answers(sock); i++ {
		if i > 300 {
			t.Fatal("daemon not serving")
		}
		time.Sleep(10 * time.Millisecond)
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	post := func(sid, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", "http://mcpd/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}
	res := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	sid := res.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatalf("no session: %s", res.Status)
	}
	post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	req, _ := http.NewRequest("GET", "http://mcpd/mcp", nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Session-Id", sid)
	stream, err := hc.Do(req)
	if err != nil || stream.StatusCode != http.StatusOK {
		t.Fatalf("stream: %v %v", err, stream)
	}
	defer stream.Body.Close()
	start := time.Now()
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for the event stream")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
}

// The bearer scheme is case-insensitive; the token is not.
func TestBearerScheme(t *testing.T) {
	h := bearer("0123456789abcdef", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for auth, want := range map[string]int{
		"Bearer 0123456789abcdef": 200, "bearer 0123456789abcdef": 200, "BEARER 0123456789abcdef": 200,
		"Bearer  0123456789abcdef": 200, "Bearer 0123456789ABCDEF": 401, "Basic 0123456789abcdef": 401,
		"Bearer": 401, "": 401, "Bearer 0123456789abcde": 401, "0123456789abcdef": 401,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/mcp", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%q: %d, want %d", auth, rec.Code, want)
		}
	}
}
