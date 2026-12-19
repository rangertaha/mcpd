package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Forward kinds.
const (
	ForwardLocal   = "local"   // -L: a local port reaches a host:port seen from the target
	ForwardDynamic = "dynamic" // -D: a local SOCKS5 proxy whose connections leave from the target
)

// ForwardSpec is one forward.
type ForwardSpec struct {
	Kind       string `json:"kind"`
	Bind       string `json:"bind"` // local address, 127.0.0.1 unless given
	Port       int    `json:"port"` // local port; 0 picks one
	RemoteHost string `json:"remote_host,omitempty"`
	RemotePort int    `json:"remote_port,omitempty"`
}

// Exposed reports whether the forward listens beyond this machine.
func (f ForwardSpec) Exposed() bool {
	ip := net.ParseIP(f.Bind)
	return f.Bind != "localhost" && (ip == nil || !ip.IsLoopback())
}

func (f ForwardSpec) String() string {
	local := net.JoinHostPort(f.Bind, strconv.Itoa(f.Port))
	if f.Kind == ForwardDynamic {
		return local + " (SOCKS5)"
	}
	return local + " -> " + net.JoinHostPort(f.RemoteHost, strconv.Itoa(f.RemotePort))
}

func port(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 65535 {
		return 0, fmt.Errorf("%q is not a port", s)
	}
	return n, nil
}

// ParseForward reads -L style specs: [bind:]LPORT:RHOST:RPORT, or
// LPORT:RPORT for a port on the target itself.
func ParseForward(s string) (ForwardSpec, error) {
	f := ForwardSpec{Kind: ForwardLocal, Bind: "127.0.0.1"}
	parts := splitHostPorts(s)
	var err error
	switch len(parts) {
	case 2:
		f.RemoteHost = "localhost"
		if f.Port, err = port(parts[0]); err == nil {
			f.RemotePort, err = port(parts[1])
		}
	case 3:
		if f.Port, err = port(parts[0]); err == nil {
			f.RemoteHost = parts[1]
			f.RemotePort, err = port(parts[2])
		}
	case 4:
		if f.Bind = parts[0]; f.Bind == "" {
			return f, fmt.Errorf("forward %q: empty bind address; give 127.0.0.1, or 0.0.0.0 to listen on every interface", s)
		}
		if f.Port, err = port(parts[1]); err == nil {
			f.RemoteHost = parts[2]
			f.RemotePort, err = port(parts[3])
		}
	default:
		return f, fmt.Errorf("forward %q: want [BIND:]LPORT:HOST:PORT or LPORT:PORT", s)
	}
	if err != nil {
		return f, fmt.Errorf("forward %q: %w", s, err)
	}
	if f.RemotePort == 0 || f.RemoteHost == "" {
		return f, fmt.Errorf("forward %q: the remote side needs a host and a port", s)
	}
	return f, nil
}

// ParseDynamic reads -D specs: [bind:]PORT.
func ParseDynamic(s string) (ForwardSpec, error) {
	f := ForwardSpec{Kind: ForwardDynamic, Bind: "127.0.0.1"}
	parts := splitHostPorts(s)
	var err error
	switch len(parts) {
	case 1:
		f.Port, err = port(parts[0])
	case 2:
		if f.Bind = parts[0]; f.Bind == "" {
			err = errors.New("empty bind address; give 127.0.0.1, or 0.0.0.0 to listen on every interface")
		} else {
			f.Port, err = port(parts[1])
		}
	default:
		err = errors.New("want [BIND:]PORT")
	}
	if err != nil {
		return f, fmt.Errorf("proxy %q: %w", s, err)
	}
	return f, nil
}

// splitHostPorts splits on colons outside [IPv6] brackets.
func splitHostPorts(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range s {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		case ':':
			if depth == 0 {
				out = append(out, strings.Trim(s[start:i], "[]"))
				start = i + 1
			}
		}
	}
	return append(out, strings.Trim(s[start:], "[]"))
}

// Forwarder runs forwards through one target until closed.
type Forwarder struct {
	m      *Manager
	t      Target
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	lns    []net.Listener
	conns  map[net.Conn]bool
	log    func(format string, args ...any)
	// Active are the forwards with their actual local ports.
	Active []ForwardSpec
}

// Forward starts listening for every spec. Connections reach the target
// over the manager's pooled SSH connection: if it drops, the next local
// connection dials it again.
func (m *Manager) Forward(ctx context.Context, t Target, specs []ForwardSpec) (*Forwarder, error) {
	if len(specs) == 0 {
		return nil, errors.New("nothing to forward")
	}
	// Connect once now, so a bad target fails before any port opens.
	_, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	release()
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &Forwarder{m: m, t: t, ctx: fctx, cancel: cancel, conns: map[net.Conn]bool{}}
	for _, s := range specs {
		ln, err := net.Listen("tcp", net.JoinHostPort(s.Bind, strconv.Itoa(s.Port)))
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("listen %s: %w", net.JoinHostPort(s.Bind, strconv.Itoa(s.Port)), err)
		}
		s.Port = ln.Addr().(*net.TCPAddr).Port
		f.lns = append(f.lns, ln)
		f.Active = append(f.Active, s)
		f.wg.Add(1)
		go f.accept(ln, s)
	}
	return f, nil
}

// SetLog sets where each connection's failure is reported.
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

func (f *Forwarder) track(c net.Conn, on bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if on {
		if f.ctx.Err() != nil {
			return false
		}
		f.conns[c] = true
	} else {
		delete(f.conns, c)
	}
	return true
}

func (f *Forwarder) accept(ln net.Listener, s ForwardSpec) {
	defer f.wg.Done()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		if !f.track(c, true) {
			c.Close()
			return
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer f.track(c, false)
			defer c.Close()
			host, p := s.RemoteHost, s.RemotePort
			if s.Kind == ForwardDynamic {
				var err error
				if host, p, err = socksHandshake(c); err != nil {
					f.logf("socks %s: %v", c.RemoteAddr(), err)
					return
				}
			}
			remote, err := f.dial(host, p)
			if s.Kind == ForwardDynamic {
				socksReply(c, socksCode(err))
			}
			if err != nil {
				f.logf("%s: %v", s, err)
				return
			}
			defer remote.Close()
			// Close ends live connections too, whichever side is idle.
			stop := context.AfterFunc(f.ctx, func() { remote.Close(); c.Close() })
			defer stop()
			pipe(c, remote)
		}()
	}
}

// dial opens a channel to host:port from the target, dialling the
// target again (with backoff) if its connection dropped.
func (f *Forwarder) dial(host string, p int) (net.Conn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(p))
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-f.ctx.Done():
				return nil, f.ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 250 * time.Millisecond):
			}
		}
		c, release, err := f.m.acquire(f.ctx, f.t)
		if err != nil {
			last = err
			continue
		}
		rc, err := c.client.Dial("tcp", addr)
		if err != nil {
			release()
			last = err
			var oce *ssh.OpenChannelError
			if errors.As(err, &oce) {
				// The server answered and refused this channel (port
				// closed, forwarding not allowed): the link is fine.
				return nil, fmt.Errorf("%s refused %s: %w", f.t, addr, err)
			}
			// The link itself failed: the next acquire finds it dead
			// and dials a new one. Other users' shells and forwards on
			// this host are left alone.
			continue
		}
		return &releasingConn{Conn: rc, release: release}, nil
	}
	return nil, fmt.Errorf("reach %s through %s: %w", addr, f.t, last)
}

type releasingConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (r *releasingConn) Close() error {
	err := r.Conn.Close()
	r.once.Do(r.release)
	return err
}

type closeWriter interface{ CloseWrite() error }

// pipe copies both ways, passing on half-closes.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else if rc, ok := dst.(*releasingConn); ok {
			if cw, ok := rc.Conn.(closeWriter); ok {
				_ = cw.CloseWrite()
			}
		}
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
}

// Close stops listening and ends every forwarded connection.
func (f *Forwarder) Close() {
	f.mu.Lock()
	f.cancel()
	for _, ln := range f.lns {
		ln.Close()
	}
	for c := range f.conns {
		c.Close()
	}
	f.mu.Unlock()
	f.wg.Wait()
}

// socksHandshake reads a SOCKS5 greeting and CONNECT request (no
// authentication) and returns the destination.
func socksHandshake(c net.Conn) (string, int, error) {
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	defer c.SetDeadline(time.Time{})
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return "", 0, err
	}
	if hdr[0] != 5 {
		return "", 0, fmt.Errorf("not SOCKS5 (version %d)", hdr[0])
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", 0, err
	}
	noAuth := false
	for _, m := range methods {
		noAuth = noAuth || m == 0
	}
	if !noAuth {
		c.Write([]byte{5, 0xff})
		return "", 0, errors.New("client wants authentication")
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return "", 0, err
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return "", 0, err
	}
	if req[0] != 5 {
		socksReply(c, socksGeneralFailure)
		return "", 0, fmt.Errorf("request version %d", req[0])
	}
	if req[1] != 1 {
		socksReply(c, socksCommandUnsupported)
		return "", 0, fmt.Errorf("command %d not supported (CONNECT only)", req[1])
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	case 3:
		n := make([]byte, 1)
		if _, err := io.ReadFull(c, n); err != nil {
			return "", 0, err
		}
		b := make([]byte, n[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return "", 0, err
		}
		host = string(b)
	default:
		socksReply(c, socksAddressUnsupported)
		return "", 0, fmt.Errorf("address type %d", req[3])
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return "", 0, err
	}
	return host, int(binary.BigEndian.Uint16(pb)), nil
}

// SOCKS5 reply codes (RFC 1928).
const (
	socksSucceeded          = 0
	socksGeneralFailure     = 1
	socksNotAllowed         = 2
	socksHostUnreachable    = 4
	socksRefused            = 5
	socksCommandUnsupported = 7
	socksAddressUnsupported = 8
)

// socksCode maps a dial error to a reply: what the SSH server said
// about the destination, or a general failure when the link itself
// failed (not the destination's fault).
func socksCode(err error) byte {
	if err == nil {
		return socksSucceeded
	}
	var oce *ssh.OpenChannelError
	if !errors.As(err, &oce) {
		return socksGeneralFailure
	}
	if oce.Reason == ssh.Prohibited {
		return socksNotAllowed
	}
	msg := strings.ToLower(oce.Message)
	switch {
	case strings.Contains(msg, "refused"):
		return socksRefused
	case strings.Contains(msg, "unreachable"), strings.Contains(msg, "no route"), strings.Contains(msg, "name"), strings.Contains(msg, "resolve"):
		return socksHostUnreachable
	}
	return socksGeneralFailure
}

func socksReply(c net.Conn, code byte) {
	c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
}
