package connect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"golang.org/x/crypto/ssh/agent"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

// syncBuf is a buffer safe for the stdout and stderr copiers at once.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
func (s *syncBuf) Reset()                      { s.mu.Lock(); defer s.mu.Unlock(); s.b.Reset() }

func pinned(t *testing.T, s *sshtest.Server) (*Manager, Target) {
	t.Helper()
	m := New(secrets(s), time.Minute)
	t.Cleanup(m.Close)
	return m, Target{Host: s.Host, Port: s.Port, User: s.User, PrivateKeySecret: "key", HostKey: FormatKey(s.HostKey)}
}

func TestInteractive(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()

	// A shell with a terminal: window changes reach the host, the exit
	// status comes back.
	inR, inW := io.Pipe()
	var out syncBuf
	resize := make(chan Size, 1)
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = m.Interactive(ctx, tgt, Term{Stdin: inR, Stdout: &out, Stderr: &out, TTY: true, Type: "vt100", Size: Size{Cols: 120, Rows: 40}, Resize: resize}, SessionOptions{})
	}()
	waitFor(t, func() bool { return len(s.PTYs()) == 1 })
	resize <- Size{Cols: 100, Rows: 30}
	waitFor(t, func() bool { return len(s.Resizes()) == 1 })
	fmt.Fprintln(inW, "echo hello; exit 7")
	<-done
	if err != nil || code != 7 || !strings.Contains(out.String(), "hello") {
		t.Fatalf("shell: %v %d %q", err, code, out.String())
	}
	if p := s.PTYs()[0]; p.Term != "vt100" || p.Cols != 120 || p.Rows != 40 {
		t.Fatalf("pty: %+v", p)
	}
	if r := s.Resizes()[0]; r != [2]uint32{100, 30} {
		t.Fatalf("resize: %v", r)
	}

	// One command, no terminal.
	out.Reset()
	code, err = m.Interactive(ctx, tgt, Term{Stdout: &out, Stderr: &out}, SessionOptions{Command: "echo one; exit 4"})
	if err != nil || code != 4 || out.String() != "one\n" || len(s.PTYs()) != 1 {
		t.Fatalf("command: %v %d %q", err, code, out.String())
	}

	// Cancelling ends the session.
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := m.Interactive(cctx, tgt, Term{Stdout: io.Discard, Stderr: io.Discard}, SessionOptions{Command: "sleep 30"}); err == nil {
		t.Fatal("cancel")
	}

	// Agent forwarding needs a local agent.
	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := m.Interactive(ctx, tgt, Term{Stdout: io.Discard}, SessionOptions{Command: "true", ForwardAgent: true}); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK") {
		t.Fatalf("agent: %v", err)
	}

	// The host key is still enforced.
	bad := tgt
	bad.HostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	if _, err := m.Interactive(ctx, bad, Term{Stdout: io.Discard}, SessionOptions{Command: "true"}); err == nil {
		t.Fatal("wrong host key accepted")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// echoServer answers each line with "echo: line".
func echoServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					fmt.Fprintf(c, "echo: %s\n", sc.Text())
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func roundTrip(t *testing.T, addr, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintln(c, msg)
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "echo: "+msg+"\n" {
		t.Fatalf("round trip %s: %q %v", addr, line, err)
	}
}

func TestParseForward(t *testing.T) {
	for in, want := range map[string]ForwardSpec{
		"5432:db:5432":            {Kind: ForwardLocal, Bind: "127.0.0.1", Port: 5432, RemoteHost: "db", RemotePort: 5432},
		"8080:80":                 {Kind: ForwardLocal, Bind: "127.0.0.1", Port: 8080, RemoteHost: "localhost", RemotePort: 80},
		"0.0.0.0:9000:api:443":    {Kind: ForwardLocal, Bind: "0.0.0.0", Port: 9000, RemoteHost: "api", RemotePort: 443},
		"[::1]:9000:[fe80::1]:22": {Kind: ForwardLocal, Bind: "::1", Port: 9000, RemoteHost: "fe80::1", RemotePort: 22},
		"0:db:5432":               {Kind: ForwardLocal, Bind: "127.0.0.1", Port: 0, RemoteHost: "db", RemotePort: 5432},
	} {
		got, err := ParseForward(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "80", "x:db:80", "80:db:0", "80:db:99999", "a:b:c:d:e"} {
		if _, err := ParseForward(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if d, err := ParseDynamic("1080"); err != nil || d.Bind != "127.0.0.1" || d.Port != 1080 {
		t.Fatal(d, err)
	}
	if d, err := ParseDynamic("0.0.0.0:1080"); err != nil || !d.Exposed() {
		t.Fatal(d, err)
	}
	if _, err := ParseDynamic("a:b:c"); err == nil {
		t.Fatal("bad dynamic")
	}
	l, _ := ParseForward("8080:80")
	if l.Exposed() || !strings.Contains(l.String(), "127.0.0.1:8080 -> localhost:80") {
		t.Fatal(l.String())
	}
}

func TestForward(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	echo := echoServer(t)

	l, _ := ParseForward(fmt.Sprintf("0:127.0.0.1:%d", echo))
	d, _ := ParseDynamic("0")
	f, err := m.Forward(ctx, tgt, []ForwardSpec{l, d})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Active[0].Port == 0 || f.Active[1].Port == 0 {
		t.Fatalf("ports not picked: %+v", f.Active)
	}
	local := fmt.Sprintf("127.0.0.1:%d", f.Active[0].Port)

	// Many connections at once.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			roundTrip(t, local, fmt.Sprint("msg", i))
		}(i)
	}
	wg.Wait()

	// The SSH connection drops; the next connection dials it again.
	logins := s.Logins.Load()
	m.Disconnect(tgt)
	roundTrip(t, local, "after drop")
	if s.Logins.Load() != logins+1 {
		t.Fatalf("logins %d -> %d", logins, s.Logins.Load())
	}

	// SOCKS5: domain-name CONNECT.
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", f.Active[1].Port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	c.Write([]byte{5, 1, 0})
	greet := make([]byte, 2)
	io.ReadFull(c, greet)
	req := []byte{5, 1, 0, 3, byte(len("localhost"))}
	req = append(req, "localhost"...)
	req = binary.BigEndian.AppendUint16(req, uint16(echo))
	c.Write(req)
	rep := make([]byte, 10)
	if _, err := io.ReadFull(c, rep); err != nil || greet[1] != 0 || rep[1] != 0 {
		t.Fatalf("socks: %v %v %v", greet, rep, err)
	}
	fmt.Fprintln(c, "via socks")
	if line, _ := bufio.NewReader(c).ReadString('\n'); line != "echo: via socks\n" {
		t.Fatalf("socks data: %q", line)
	}

	// A refused remote port fails that connection, not the forward.
	bad, _ := ParseForward("0:127.0.0.1:1")
	var logged []string
	var mu sync.Mutex
	f2, err := m.Forward(ctx, tgt, []ForwardSpec{bad})
	if err != nil {
		t.Fatal(err)
	}
	f2.SetLog(func(format string, args ...any) {
		mu.Lock()
		logged = append(logged, fmt.Sprintf(format, args...))
		mu.Unlock()
	})
	c2, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", f2.Active[0].Port))
	if err != nil {
		t.Fatal(err)
	}
	c2.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c2.Read(make([]byte, 1)); err == nil {
		t.Fatal("refused port gave data")
	}
	c2.Close()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(logged) == 1 })
	f2.Close()
	roundTrip(t, local, "still up")

	// A port in use, and nothing to forward.
	busy, _ := ParseForward(fmt.Sprintf("%d:127.0.0.1:%d", f.Active[0].Port, echo))
	if _, err := m.Forward(ctx, tgt, []ForwardSpec{busy}); err == nil {
		t.Fatal("port in use")
	}
	if _, err := m.Forward(ctx, tgt, nil); err == nil {
		t.Fatal("empty")
	}

	// Closing stops the listeners and ends live connections.
	live, err := net.Dial("tcp", local)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	fmt.Fprintln(live, "hold")
	bufio.NewReader(live).ReadString('\n')
	closed := make(chan struct{})
	go func() { f.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited on a live connection")
	}
	if c, err := net.DialTimeout("tcp", local, time.Second); err == nil {
		c.Close()
		t.Fatal("still listening")
	}
}

// A forward the server refuses fails at once and leaves the host's
// connection, and the shells on it, alone.
func TestForwardRefusedKeepsShells(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	sh, err := m.OpenShell(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	l, _ := ParseForward(fmt.Sprintf("0:127.0.0.1:%d", echoServer(t)))
	f, err := m.Forward(ctx, tgt, []ForwardSpec{l})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s.NoForward.Store(true)
	logins := s.Logins.Load()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", f.Active[0].Port))
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if n, _ := c.Read(make([]byte, 1)); n != 0 {
		t.Fatal("refused forward carried data")
	}
	c.Close()
	if r, err := m.ShellExec(ctx, sh.ID, "echo still", 10*time.Second, 0); err != nil || !strings.Contains(r.Stdout, "still") {
		t.Fatalf("shell lost after a refused forward: %v %+v", err, r)
	}
	if s.Logins.Load() != logins {
		t.Fatalf("reconnected: logins %d -> %d", logins, s.Logins.Load())
	}
}

// Agent forwarding uses a connection of its own, closed with the
// session, so the local agent never stays attached to a shared one.
func TestForwardAgentPrivateConnection(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	kr := agent.NewKeyring()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go agent.ServeAgent(kr, c)
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)
	if _, err := m.Exec(ctx, tgt, ExecRequest{Command: "true"}); err != nil { // a pooled connection
		t.Fatal(err)
	}
	pooled := len(m.List())
	for i := 0; i < 2; i++ {
		if _, err := m.Interactive(ctx, tgt, Term{Stdout: io.Discard, Stderr: io.Discard}, SessionOptions{Command: "true", ForwardAgent: true}); err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
	}
	if n := len(m.List()); n != pooled {
		t.Fatalf("pooled connections %d -> %d", pooled, n)
	}
}

// SOCKS replies say why a connection failed.
func TestSocksReplyCodes(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	d, _ := ParseDynamic("0")
	f, err := m.Forward(ctx, tgt, []ForwardSpec{d})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", f.Active[0].Port)
	closed := func() int { // a port with nothing listening
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		p := l.Addr().(*net.TCPAddr).Port
		l.Close()
		return p
	}()
	ask := func(req []byte) byte {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		c.Write([]byte{5, 1, 0})
		io.ReadFull(c, make([]byte, 2))
		c.Write(req)
		rep := make([]byte, 10)
		if _, err := io.ReadFull(c, rep); err != nil {
			return 0xff // no reply
		}
		return rep[1]
	}
	connect := binary.BigEndian.AppendUint16([]byte{5, 1, 0, 1, 127, 0, 0, 1}, uint16(closed))
	if got := ask(connect); got != socksRefused {
		t.Errorf("closed port: reply %d", got)
	}
	if got := ask([]byte{5, 1, 0, 9, 0, 0}); got != socksAddressUnsupported {
		t.Errorf("bad address type: reply %d", got)
	}
	if got := ask([]byte{5, 2, 0, 1, 127, 0, 0, 1, 0, 80}); got != socksCommandUnsupported {
		t.Errorf("BIND: reply %d", got)
	}
	s.NoForward.Store(true)
	if got := ask(connect); got != socksNotAllowed {
		t.Errorf("forwarding refused: reply %d", got)
	}
}

// Every loopback bind is local, not only 127.0.0.1: no exposure warning
// for ::1 or 127.0.0.2 (pod forwards share this check).
func TestExposedLoopback(t *testing.T) {
	for bind, exposed := range map[string]bool{"127.0.0.1": false, "127.0.0.2": false, "::1": false, "localhost": false, "0.0.0.0": true, "::": true, "192.0.2.1": true, "example.test": true} {
		if got := (ForwardSpec{Bind: bind}).Exposed(); got != exposed {
			t.Errorf("%s: exposed=%v, want %v", bind, got, exposed)
		}
	}
}
