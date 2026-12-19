package k8scon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
)

// Size is a terminal window size.
type Size struct{ Cols, Rows int }

// ExecRequest runs a command in a pod's container.
type ExecRequest struct {
	Command []string // empty: a login shell (bash if present, else sh)
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	TTY     bool
	Size    Size
	Resize  <-chan Size
}

// DefaultShell starts bash where the image has it, sh otherwise.
var DefaultShell = []string{"/bin/sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash -l; else exec sh; fi"}

type sizeQueue struct {
	first *remotecommand.TerminalSize
	ch    <-chan Size
	done  <-chan struct{}
}

func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	if q.first != nil {
		f := q.first
		q.first = nil
		return f
	}
	select {
	case s, ok := <-q.ch:
		if !ok {
			return nil
		}
		return &remotecommand.TerminalSize{Width: uint16(s.Cols), Height: uint16(s.Rows)}
	case <-q.done:
		return nil
	}
}

// Exec runs a command (or a shell) in the pod a reference resolves to and
// returns its exit code. Cancelling ctx ends it.
func (m *Manager) Exec(ctx context.Context, t Target, ref PodRef, r ExecRequest) (code int, err error) {
	defer func(start time.Time) { m.observe("exec", t, start, err) }(time.Now())
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return -1, err
	}
	rctx, cancel := context.WithTimeout(ctx, t.timeout())
	res, err := c.resolve(rctx, ref)
	cancel()
	if err != nil {
		return -1, err
	}
	return c.exec(ctx, res, r)
}

func (c *cluster) exec(ctx context.Context, res *resolved, r ExecRequest) (int, error) {
	cmd := r.Command
	if len(cmd) == 0 {
		cmd = DefaultShell
	}
	opts := &corev1.PodExecOptions{Container: res.container, Command: cmd, Stdin: r.Stdin != nil,
		Stdout: r.Stdout != nil, Stderr: r.Stderr != nil && !r.TTY, TTY: r.TTY}
	req := c.core.Post().Namespace(res.pod.Namespace).Resource("pods").Name(res.pod.Name).SubResource("exec").VersionedParams(opts, c.params)
	ws, err := remotecommand.NewWebSocketExecutor(c.cfg, "GET", req.URL().String())
	if err != nil {
		return -1, err
	}
	sp, err := remotecommand.NewSPDYExecutor(c.cfg, "POST", req.URL())
	if err != nil {
		return -1, err
	}
	ex, err := remotecommand.NewFallbackExecutor(ws, sp, fallback)
	if err != nil {
		return -1, err
	}
	so := remotecommand.StreamOptions{Stdin: r.Stdin, Stdout: r.Stdout, Tty: r.TTY}
	if !r.TTY {
		so.Stderr = r.Stderr
	}
	done := make(chan struct{})
	defer close(done)
	if r.TTY {
		q := &sizeQueue{ch: r.Resize, done: done}
		if r.Size.Cols > 0 && r.Size.Rows > 0 {
			q.first = &remotecommand.TerminalSize{Width: uint16(r.Size.Cols), Height: uint16(r.Size.Rows)}
		}
		so.TerminalSizeQueue = q
	}
	err = ex.StreamWithContext(ctx, so)
	var ee interface{ ExitStatus() int }
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.ExitStatus(), nil
	case ctx.Err() != nil:
		return 130, ctx.Err()
	}
	return -1, fmt.Errorf("exec in %s/%s: %w", res.pod.Namespace, res.pod.Name, err)
}

// ExecResult is a finished command's output.
type ExecResult struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
}

// capped keeps at most n bytes.
type capped struct {
	mu  sync.Mutex
	b   bytes.Buffer
	n   int
	cut bool
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.n - c.b.Len(); room < len(p) {
		if room > 0 {
			c.b.Write(p[:room])
		}
		c.cut = true
		return len(p), nil
	}
	return c.b.Write(p)
}

const maxOut = 1 << 20

// MaxFile is the largest file read from a pod in one call, as on SSH and
// WinRM hosts.
const MaxFile = 64 << 20

// Run runs a shell command line (sh -c) and collects its output, up to
// 1 MiB of each stream.
func (m *Manager) Run(ctx context.Context, t Target, ref PodRef, line string, stdin io.Reader, timeout time.Duration) (*ExecResult, error) {
	return m.RunMax(ctx, t, ref, line, stdin, timeout, 0)
}

// MaxOutput is the most output of each stream a caller may ask for.
const MaxOutput = 16 << 20

// RunMax is Run keeping up to max bytes of each stream (0: 1 MiB; at
// most MaxOutput).
func (m *Manager) RunMax(ctx context.Context, t Target, ref PodRef, line string, stdin io.Reader, timeout time.Duration, max int) (_ *ExecResult, err error) {
	defer func(start time.Time) { m.observe("run", t, start, err) }(time.Now()) // connect and resolve included
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return nil, err
	}
	res, err := c.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if max <= 0 {
		max = maxOut
	}
	max = min(max, MaxOutput)
	var out, errb capped
	out.n, errb.n = max, max
	code, err := c.exec(ctx, res, ExecRequest{Command: []string{"/bin/sh", "-c", line}, Stdin: stdin, Stdout: &out, Stderr: &errb})
	r := &ExecResult{Pod: res.pod.Namespace + "/" + res.pod.Name, Container: res.container, ExitCode: code,
		Stdout: out.b.String(), Stderr: errb.b.String(), Truncated: out.cut || errb.cut}
	return r, err
}

// ReadFile reads a file from a pod's container (up to limit bytes).
func (m *Manager) ReadFile(ctx context.Context, t Target, ref PodRef, path string, limit int) (_ []byte, err error) {
	defer func(start time.Time) { m.observe("read_file", t, start, err) }(time.Now())
	if limit <= 0 {
		limit = 10 << 20
	}
	limit = min(limit, MaxFile) // the whole file is held in memory
	ctx, cancel := context.WithTimeout(ctx, fileTimeout(t))
	defer cancel()
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return nil, err
	}
	res, err := c.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	// head stops after limit+1 bytes, so an endless or huge file (such
	// as /dev/zero) ends there instead of streaming to the end.
	out := &capped{n: limit + 1}
	var errb capped
	errb.n = 4096
	code, err := c.exec(ctx, res, ExecRequest{Command: []string{"head", "-c", strconv.Itoa(limit + 1), "--", path}, Stdout: out, Stderr: &errb})
	if out.b.Len() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("read %s: %s", path, strings.TrimSpace(errb.b.String()))
	}
	if out.b.Len() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return out.b.Bytes(), nil
}

// WriteFile writes a file in a pod's container, replacing it in one step.
func (m *Manager) WriteFile(ctx context.Context, t Target, ref PodRef, path string, data []byte, mode uint32) (err error) {
	defer func(start time.Time) { m.observe("write_file", t, start, err) }(time.Now())
	ctx, cancel := context.WithTimeout(ctx, fileTimeout(t))
	defer cancel()
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return err
	}
	res, err := c.resolve(ctx, ref)
	if err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o644
	}
	q := shQuote(path)
	// umask 077: the temp file is never readable by others, even before
	// chmod. noclobber (-C): a file or link already at the temp name is
	// not written through. The trap removes the temp file on failure.
	// mv onto a directory (or a link to one) would move the file into it
	// and succeed: refuse that first.
	script := fmt.Sprintf("set -eC; if [ -d %s ]; then echo 'is a directory' >&2; exit 1; fi; "+
		"umask 077; t=%s.mcpd-$$; trap 'rm -f \"$t\"' EXIT; cat > \"$t\"; chmod %o \"$t\"; mv -f \"$t\" %s; trap - EXIT", q, q, mode, q)
	var errb capped
	errb.n = 4096
	code, err := c.exec(ctx, res, ExecRequest{Command: []string{"/bin/sh", "-c", script}, Stdin: bytes.NewReader(data), Stderr: &errb})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("write %s: %s", path, strings.TrimSpace(errb.b.String()))
	}
	return nil
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// PortSpec is one port forward into a pod.
type PortSpec struct {
	Bind   string `json:"bind"`   // local address, 127.0.0.1 unless given
	Local  int    `json:"local"`  // 0 picks a free port
	Remote string `json:"remote"` // number, or a service/container port name
}

func (p PortSpec) String() string {
	return fmt.Sprintf("%s:%d -> %s", p.Bind, p.Local, p.Remote)
}

// ParsePort reads [BIND:]LPORT:PORT, where PORT may be a port name.
func ParsePort(s string) (PortSpec, error) {
	parts := strings.Split(s, ":")
	p := PortSpec{Bind: "127.0.0.1"}
	switch len(parts) {
	case 2:
	case 3:
		p.Bind = parts[0]
		parts = parts[1:]
		if p.Bind == "" {
			// An empty address would listen on every interface.
			return p, fmt.Errorf("port %q: empty bind address (give 127.0.0.1, or 0.0.0.0 to listen on all)", s)
		}
	default:
		return p, fmt.Errorf("port %q: want [BIND:]LPORT:PORT (PORT may be a name)", s)
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil || n < 0 || n > 65535 {
		return p, fmt.Errorf("port %q: %q is not a local port", s, parts[0])
	}
	p.Local, p.Remote = n, parts[1]
	if p.Remote == "" {
		return p, fmt.Errorf("port %q: no remote port", s)
	}
	return p, nil
}

// Forwarder holds port forwards into a pod until closed. If the pod goes
// away, it finds a ready pod again (for services and deployments, any
// ready pod they select) and carries on with the same local ports.
type Forwarder struct {
	m      *Manager
	t      Target
	ref    PodRef
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	log    func(format string, args ...any)
	// Active are the forwards with their actual local ports.
	Active []PortSpec
	pod    string
}

// Pod is the pod currently forwarded to (it changes when the forward
// moves to another ready pod).
func (f *Forwarder) Pod() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pod
}

// SetLog sets where the forwarder reports pod changes and errors.
func (f *Forwarder) SetLog(fn func(format string, args ...any)) {
	f.mu.Lock()
	f.log = fn
	f.mu.Unlock()
}

func (f *Forwarder) logf(format string, args ...any) {
	f.mu.Lock()
	fn := f.log
	f.mu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

// Forward starts port forwards into the pod a reference resolves to.
func (m *Manager) Forward(ctx context.Context, t Target, ref PodRef, specs []PortSpec) (*Forwarder, error) {
	if len(specs) == 0 {
		return nil, errors.New("nothing to forward")
	}
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return nil, err
	}
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &Forwarder{m: m, t: t, ref: ref, cancel: cancel, done: make(chan struct{})}
	ready := make(chan error, 1)
	go f.loop(fctx, c, specs, ready)
	select {
	case err := <-ready:
		if err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	case <-ctx.Done():
		f.Close()
		return nil, ctx.Err()
	}
}

func (f *Forwarder) loop(ctx context.Context, c *cluster, specs []PortSpec, ready chan<- error) {
	defer close(f.done)
	first := true
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		if !first {
			// Each reconnect takes the current client: rotated credentials
			// are read again, and an expired client is rebuilt.
			nc, err := f.m.connect(ctx, f.t, false)
			if err != nil {
				f.logf("forward to %s: %v; retrying", f.ref, err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 10*time.Second {
					backoff *= 2
				}
				continue
			}
			c = nc
		}
		err := f.once(ctx, c, specs, func(active []PortSpec, pod string) {
			f.mu.Lock()
			f.Active, f.pod = active, pod
			f.mu.Unlock()
			for i := range specs {
				specs[i].Local = active[i].Local // keep the ports on later rounds
			}
			if first {
				first = false
				ready <- nil
			} else {
				f.logf("forwarding to pod %s again", pod)
				backoff = 500 * time.Millisecond
			}
		})
		if unauthorized(err) {
			f.m.Disconnect(f.t) // build the client anew from current secrets
		}
		if first {
			ready <- err
			return
		}
		if ctx.Err() != nil {
			return
		}
		f.logf("forward to %s stopped (%v); finding a ready pod", f.ref, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

// once forwards until the connection to the pod ends.
func (f *Forwarder) once(ctx context.Context, c *cluster, specs []PortSpec, onReady func([]PortSpec, string)) error {
	rctx, cancel := context.WithTimeout(ctx, f.t.timeout())
	res, err := c.resolve(rctx, f.ref)
	cancel()
	if err != nil {
		return err
	}
	// Group by bind address: portforward listens on a set of addresses.
	var ports []string
	bind := specs[0].Bind
	for _, s := range specs {
		if s.Bind != bind {
			return errors.New("forwards into one pod must share a bind address")
		}
		rp, err := res.remotePort(s.Remote)
		if err != nil {
			return err
		}
		ports = append(ports, fmt.Sprintf("%d:%d", s.Local, rp))
	}
	req := c.core.Post().Namespace(res.pod.Namespace).Resource("pods").Name(res.pod.Name).SubResource("portforward")
	rt, up, err := spdy.RoundTripperFor(c.cfg)
	if err != nil {
		return err
	}
	sd := spdy.NewDialer(up, &http.Client{Transport: rt}, "POST", req.URL())
	wd, err := portforward.NewSPDYOverWebsocketDialer(req.URL(), c.cfg)
	if err != nil {
		return err
	}
	d := portforward.NewFallbackDialer(wd, sd, fallback)
	readyCh := make(chan struct{})
	pf, err := portforward.NewOnAddressesWithContext(ctx, d, []string{bind}, ports, readyCh, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- pf.ForwardPorts() }()
	select {
	case err := <-errc:
		if err == nil {
			err = errors.New("stopped")
		}
		return err
	case <-readyCh:
	}
	got, err := pf.GetPorts()
	if err != nil {
		return err
	}
	active := make([]PortSpec, len(specs))
	for i, s := range specs {
		active[i] = s
		if i < len(got) {
			active[i].Local = int(got[i].Local)
		}
	}
	onReady(active, res.pod.Namespace+"/"+res.pod.Name)
	err = <-errc
	if err == nil {
		err = errors.New("connection to the pod closed")
	}
	return err
}

// Close stops the forwards.
func (f *Forwarder) Close() {
	f.cancel()
	<-f.done
}

// fallback says whether a WebSocket attempt failed in a way SPDY may not:
// the server (or a proxy) refused the upgrade. client-go reports these
// with k8s.io/streaming's error types.
func fallback(err error) bool {
	return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
}

// fileTimeout bounds a file transfer: the cluster timeout, but at least
// two minutes, since files take longer than API calls.
func fileTimeout(t Target) time.Duration { return max(t.timeout(), 2*time.Minute) }
