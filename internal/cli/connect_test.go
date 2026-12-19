package cli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/rangertaha/mcpd/internal/k8scon/k8stest"
	"github.com/rangertaha/mcpd/internal/wincon/wintest"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// echoAt answers each line with "echo: line".
func echoAt(t *testing.T) int {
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

// runUntilCtrlC runs a long-lived command, calls fn once it reports
// ready, then interrupts it.
func runUntilCtrlC(t *testing.T, fn func(stderr string), args ...string) string {
	t.Helper()
	var errb lockedBuf
	done := make(chan int)
	go func() {
		done <- runCLI(append([]string{"mcpd"}, args...), strings.NewReader(""), &bytes.Buffer{}, &errb)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(errb.String(), "Press Ctrl-C") {
		if time.Now().After(deadline) {
			t.Fatalf("not ready: %s", errb.String())
		}
		select {
		case code := <-done:
			t.Fatalf("exited %d: %s", code, errb.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	fn(errb.String())
	syscall.Kill(os.Getpid(), syscall.SIGINT)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Ctrl-C did not stop it")
	}
	return errb.String()
}

var forwardLine = regexp.MustCompile(`Forwarding 127\.0\.0\.1:(\d+) ->`)

func dialEcho(t *testing.T, stderr string) {
	t.Helper()
	m := forwardLine.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("no mapping printed: %s", stderr)
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+m[1], 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintln(c, "hi")
	if line, _ := bufio.NewReader(c).ReadString('\n'); line != "echo: hi\n" {
		t.Fatalf("forward: %q", line)
	}
}

func TestConnectAndForward(t *testing.T) {
	e := newEnv(t)
	s := sshtest.Start(t)
	e.ok(s.PrivateKey, "s", "set", "key")
	e.ok("", "p", "ssh", "host", "create", "--ref", "web", "--host", s.Host, "--port", fmt.Sprint(s.Port), "--user", s.User, "--private-key-secret", "key")

	if out := e.ok("", "c", "list"); !strings.Contains(out, "web") || !strings.Contains(out, "ssh") {
		t.Fatalf("list: %s", out)
	}
	// One command; its exit status becomes mcpd's.
	out, _, code := e.run("", "c", "web", "-c", "echo hello; exit 3")
	if code != 3 || out != "hello\n" {
		t.Fatalf("command: %d %q", code, out)
	}
	if _, errs, code := e.run("", "c", "nope"); code == 0 || !strings.Contains(errs, "no host named") {
		t.Fatalf("unknown host: %s", errs)
	}
	if _, errs, code := e.run("", "c", "web", "--connector", "winrm", "-c", "true"); code == 0 || !strings.Contains(errs, "not winrm") {
		t.Fatalf("connector: %s", errs)
	}
	// Shell without a terminal, from stdin.
	if out := e.ok("echo from-stdin\nexit\n", "c", "web"); out != "from-stdin\n" {
		t.Fatalf("shell: %q", out)
	}

	// Forward, saved as it runs, then started by name.
	echo := echoAt(t)
	runUntilCtrlC(t, func(stderr string) { dialEcho(t, stderr) }, "f", "web", fmt.Sprintf("0:127.0.0.1:%d", echo), "--save", "dev")
	if out := e.ok("", "f", "list"); !strings.Contains(out, "dev") || !strings.Contains(out, fmt.Sprintf("127.0.0.1:%d", echo)) {
		t.Fatalf("f list: %s", out)
	}
	runUntilCtrlC(t, func(stderr string) { dialEcho(t, stderr) }, "f", "dev")
	runUntilCtrlC(t, func(stderr string) { dialEcho(t, stderr) }, "f", "c", "dev")

	// Update: add, remove, replace.
	e.ok("", "f", "u", "dev", "--add", "D:0")
	if out := e.ok("", "f", "list"); !strings.Contains(out, "SOCKS5") {
		t.Fatalf("add: %s", out)
	}
	e.ok("", "f", "u", "dev", "--remove", "D:0")
	if _, errs, code := e.run("", "f", "u", "dev", "--remove", "1:2"); code == 0 || !strings.Contains(errs, "has no forward") {
		t.Fatalf("remove missing: %s", errs)
	}
	if _, errs, code := e.run("", "f", "u", "dev", "--remove", fmt.Sprintf("0:127.0.0.1:%d", echo)); code == 0 || !strings.Contains(errs, "at least one") {
		t.Fatalf("emptied: %s", errs)
	}
	e.ok("", "f", "u", "dev", fmt.Sprintf("0:localhost:%d", echo), "--target", "web")
	// A new target must be able to run the set: port forwards cannot
	// move to a cluster, and the set is left as it was.
	k := k8stest.Start(t, "tok-value")
	e.ok("tok-value\n", "s", "set", "k8s/tok")
	e.ok("", "p", "k8s", "cluster", "create", "--ref", "prod", "--server", k.URL, "--token-secret", "tok")
	if _, errs, code := e.run("", "f", "u", "dev", "--target", "prod"); code == 0 || !strings.Contains(errs, "Kubernetes cluster") {
		t.Fatalf("set moved to a cluster: exit %d: %s", code, errs)
	}
	if out := e.ok("", "f", "list"); !strings.Contains(out, "web") {
		t.Fatalf("refused update changed the set: %s", out)
	}

	// A word that is neither saved nor followed by forwards.
	if _, errs, code := e.run("", "f", "web"); code == 0 || !strings.Contains(errs, "not a saved forward") {
		t.Fatalf("bare host: %s", errs)
	}
	// LAN exposure warns.
	errs := runUntilCtrlC(t, func(string) {}, "f", "web", fmt.Sprintf("0.0.0.0:0:127.0.0.1:%d", echo))
	if !strings.Contains(errs, "Warning") {
		t.Fatalf("no exposure warning: %s", errs)
	}

	e.ok("", "f", "d", "dev", "--yes")
	if out := e.ok("", "f", "list"); strings.Contains(out, "dev") {
		t.Fatalf("delete: %s", out)
	}

	// The session and forwards are in the host's history.
	if out := e.ok("", "state", "history", "p.ssh.ssh_host.web"); !strings.Contains(out, "connect") || !strings.Contains(out, "forward") {
		t.Fatalf("history: %s", out)
	}
}

// Ctrl-C during a command on a Windows host reports the interrupt (130),
// not success or the host's missing status.
func TestConnectWindowsInterrupted(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	e := newEnv(t)
	wr := wintest.NewWinRM(t, "admin", "s3cret")
	rdp := wintest.NewRDP(t)
	host, port := wr.Addr()
	e.ok("s3cret\n", "s", "set", "rdp/admin_pw")
	e.ok("", "p", "rdp", "host", "create", "--ref", "win", "--host", host, "--port", fmt.Sprint(rdp.Port()),
		"--user", "admin", "--password-secret", "admin_pw", "--winrm-port", fmt.Sprint(port), "--winrm-auth", "basic")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(2*time.Second, cancel)
	var out, errb bytes.Buffer
	code := runCLIContext(ctx, []string{"mcpd", "c", "win", "-c", "Start-Sleep -Seconds 30"}, strings.NewReader(""), &out, &errb)
	if code != 130 || !strings.Contains(errb.String(), "Interrupted") {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
}

// SIGTERM ends an interactive WinRM shell; only Ctrl-C is kept from
// ending it (it interrupts the running line).
func TestConnectWindowsShellSIGTERM(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	e := newEnv(t)
	wr := wintest.NewWinRM(t, "admin", "s3cret")
	rdp := wintest.NewRDP(t)
	host, port := wr.Addr()
	e.ok("s3cret\n", "s", "set", "rdp/admin_pw")
	e.ok("", "p", "rdp", "host", "create", "--ref", "win", "--host", host, "--port", fmt.Sprint(rdp.Port()),
		"--user", "admin", "--password-secret", "admin_pw", "--winrm-port", fmt.Sprint(port), "--winrm-auth", "basic")
	stdin, w := io.Pipe() // never closed: the shell waits for input
	defer w.Close()
	done := make(chan int, 1)
	var out, errb bytes.Buffer
	go func() {
		done <- runCLIContext(context.Background(), []string{"mcpd", "c", "win"}, stdin, &out, &errb)
	}()
	time.Sleep(2 * time.Second) // the shell is open and waiting
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code == 0 {
			t.Fatalf("SIGTERM reported success: %s%s", out.String(), errb.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("SIGTERM did not end the shell")
	}
}

// A bare host name that exists but cannot be used gives the reason, not
// "no host named".
func TestConnectUnusableHostReason(t *testing.T) {
	e := newEnv(t)
	rdp := wintest.NewRDP(t)
	e.ok("s3cret\n", "s", "set", "rdp/admin_pw")
	e.ok("", "p", "rdp", "host", "create", "--ref", "win", "--host", "127.0.0.1", "--port", fmt.Sprint(rdp.Port()),
		"--user", "admin", "--password-secret", "admin_pw", "--no-winrm")
	_, errs, code := e.run("", "c", "win", "-c", "dir")
	if code == 0 || strings.Contains(errs, "no host named") || !strings.Contains(errs, "WinRM") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}
