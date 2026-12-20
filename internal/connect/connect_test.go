package connect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

func secrets(s *sshtest.Server) SecretFunc {
	return func(_ context.Context, _, name string) (string, error) {
		switch name {
		case "pw":
			return s.Password, nil
		case "key":
			return s.PrivateKey, nil
		case "bad":
			return "wrong", nil
		}
		return "", errors.New("no secret " + name)
	}
}

func TestExecShellFiles(t *testing.T) {
	s := sshtest.Start(t)
	m := New(secrets(s), time.Minute)
	defer m.Close()
	ctx := context.Background()
	tgt := Target{Host: s.Host, Port: s.Port, User: s.User, PrivateKeySecret: "key"}

	if _, err := m.Exec(ctx, tgt, ExecRequest{Command: "true"}); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
		t.Fatalf("unpinned host accepted: %v", err)
	}
	keys, err := m.Check(ctx, tgt)
	if err != nil || keys.Host != FormatKey(s.HostKey) || len(m.List()) != 0 {
		t.Fatalf("check: %v %+v", err, keys)
	}
	tgt.HostKey = keys.Host
	res, err := m.Exec(ctx, tgt, ExecRequest{Command: "echo out; echo err >&2; printf %s \"$GREETING\"; pwd; exit 3", Env: map[string]string{"GREETING": "it's"}, Dir: "/tmp"})
	if err != nil || res.ExitCode != 3 || res.Stdout != "out\nit's/tmp\n" || res.Stderr != "err\n" {
		t.Fatalf("exec: %v %+v", err, res)
	}
	res, _ = m.Exec(ctx, tgt, ExecRequest{Command: "cat", Stdin: "piped"})
	if res.Stdout != "piped" {
		t.Fatalf("stdin: %+v", res)
	}
	res, _ = m.Exec(ctx, tgt, ExecRequest{Command: "head -c 5000 /dev/zero", MaxOutput: 100})
	if len(res.Stdout) != 100 || !res.Truncated {
		t.Fatalf("truncate: %d %v", len(res.Stdout), res.Truncated)
	}
	res, _ = m.Exec(ctx, tgt, ExecRequest{Command: "sleep 5", Timeout: 200 * time.Millisecond})
	if !res.TimedOut || res.Millis > 3000 {
		t.Fatalf("timeout: %+v", res)
	}
	// One login for all of the above (plus Check's): the connection is reused.
	if n := s.Logins.Load(); n != 2 {
		t.Fatalf("logins = %d", n)
	}

	// Persistent shell: cwd and variables survive between commands.
	sh, err := m.OpenShell(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"cd /tmp", "X=42"} {
		if r, err := m.ShellExec(ctx, sh.ID, c, time.Second, 0); err != nil || r.ExitCode != 0 {
			t.Fatalf("%s: %v %+v", c, err, r)
		}
	}
	r, err := m.ShellExec(ctx, sh.ID, "echo $X; pwd; echo warn >&2; false", time.Second, 0)
	if err != nil || r.Stdout != "42\n/tmp\n" || r.Stderr != "warn\n" || r.ExitCode != 1 {
		t.Fatalf("shell: %v %+v", err, r)
	}
	r, _ = m.ShellExec(ctx, sh.ID, "printf 'no newline'", time.Second, 0)
	if r.Stdout != "no newline\n" {
		t.Fatalf("no newline: %q", r.Stdout)
	}
	if len(m.Shells()) != 1 || len(m.List()[0].Shells) != 1 {
		t.Fatal("listing")
	}
	r, _ = m.ShellExec(ctx, sh.ID, "sleep 5", 200*time.Millisecond, 0)
	if !r.TimedOut {
		t.Fatal("shell timeout")
	}
	if _, err := m.ShellExec(ctx, sh.ID, "true", time.Second, 0); err == nil {
		t.Fatal("timed-out shell still usable")
	}
	sh2, _ := m.OpenShell(ctx, tgt)
	r, _ = m.ShellExec(ctx, sh2.ID, "exit 7", time.Second, 0)
	if r.ExitCode != -1 {
		t.Fatalf("exit: %+v", r)
	}
	if err := m.CloseShell(sh2.ID); err == nil {
		t.Fatal("exited shell still listed")
	}

	// Files: atomic write with mode, read back, copy, stat, remove.
	dir := t.TempDir()
	fi, err := m.Upload(ctx, tgt, dir+"/a.txt", []byte("hello"), 0o600)
	if err != nil || fi.Size != 5 || fi.Mode != "0600" || fi.SHA256 != Sum([]byte("hello")) {
		t.Fatalf("upload: %v %+v", err, fi)
	}
	b, got, err := m.Download(ctx, tgt, dir+"/a.txt", 0)
	if err != nil || string(b) != "hello" || got.Mode != "0600" {
		t.Fatalf("download: %v %q %+v", err, b, got)
	}
	if _, _, err := m.Download(ctx, tgt, dir+"/a.txt", 2); err == nil {
		t.Fatal("size limit")
	}
	if _, err := m.Copy(ctx, tgt, dir+"/a.txt", tgt, dir+"/b.txt", 0); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Stat(ctx, tgt, dir+"/b.txt"); st == nil || st.Mode != "0600" {
		t.Fatalf("copy mode: %+v", st)
	}
	if err := m.Remove(ctx, tgt, dir+"/b.txt"); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Stat(ctx, tgt, dir+"/b.txt"); st != nil {
		t.Fatal("not removed")
	}
	if err := m.Remove(ctx, tgt, dir+"/b.txt"); err != nil {
		t.Fatal("removing a missing file failed")
	}
}

func TestTrustAndAuth(t *testing.T) {
	s := sshtest.Start(t)
	m := New(secrets(s), time.Minute)
	defer m.Close()
	ctx := context.Background()
	base := Target{Host: s.Host, Port: s.Port, User: s.User, PasswordSecret: "pw"}
	insecure := base
	insecure.Insecure = true
	if _, err := m.Exec(ctx, insecure, ExecRequest{Command: "true"}); err != nil {
		t.Fatalf("insecure: %v", err)
	}

	pinned := base
	pinned.HostKey = FormatKey(s.HostKey)
	if _, err := m.Exec(ctx, pinned, ExecRequest{Command: "true"}); err != nil {
		t.Fatal(err)
	}
	other := sshtest.Start(t)
	wrong := pinned
	wrong.HostKey = FormatKey(other.HostKey)
	if _, err := m.Exec(ctx, wrong, ExecRequest{Command: "true"}); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("mismatch accepted: %v", err)
	}
	bad := pinned
	bad.PasswordSecret = "bad"
	if _, err := m.Exec(ctx, bad, ExecRequest{Command: "true"}); err == nil {
		t.Fatal("bad password accepted")
	}
	for _, tg := range []Target{{}, {Host: "h"}, {Host: "h", User: "u"}, {Host: "h", User: "u", Agent: true, HostKey: "junk"}, {Host: "h", User: "u", Agent: true, Timeout: "x"}} {
		if err := tg.Validate(); err == nil {
			t.Errorf("%+v validated", tg)
		}
	}
	// Round trip through cty.
	back, err := FromValue(pinned.Value())
	if err != nil || back != pinned {
		t.Fatalf("value: %v %+v", err, back)
	}
}

func TestBastionReapAndConcurrency(t *testing.T) {
	jump := sshtest.Start(t)
	target := sshtest.Start(t)
	ctx := context.Background()
	tgt := Target{Host: target.Host, Port: target.Port, User: target.User, PasswordSecret: "pw",
		BastionHost: jump.Host, BastionPort: jump.Port, BastionUser: jump.User, BastionPrivateKeySecret: "key"}
	m2 := New(func(ctx context.Context, _, n string) (string, error) {
		if n == "key" {
			return jump.PrivateKey, nil
		}
		return secrets(target)(ctx, "", n)
	}, time.Minute)
	defer m2.Close()
	keys, err := m2.Check(ctx, tgt)
	if err != nil || keys.Host != FormatKey(target.HostKey) || keys.Bastion != FormatKey(jump.HostKey) {
		t.Fatalf("check via bastion: %v %+v", err, keys)
	}
	if _, err := m2.Exec(ctx, tgt, ExecRequest{Command: "true"}); err == nil {
		t.Fatal("unpinned bastion accepted")
	}
	tgt.HostKey, tgt.BastionHostKey = keys.Host, keys.Bastion
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := m2.Exec(ctx, tgt, ExecRequest{Command: "echo hi"})
			if err == nil && r.Stdout != "hi\n" {
				err = errors.New(r.Stdout)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(m2.List()) != 1 {
		t.Fatalf("connections: %d", len(m2.List()))
	}
	if n := m2.Reap(time.Now().Add(time.Hour)); n != 1 || len(m2.List()) != 0 {
		t.Fatalf("reap: %d", n)
	}
	if m2.Disconnect(tgt) {
		t.Fatal("disconnect after reap found a connection")
	}
	if _, err := m2.Exec(ctx, tgt, ExecRequest{Command: "true"}); err != nil || !m2.Disconnect(tgt) {
		t.Fatal("disconnect")
	}
}

func TestShellRobustness(t *testing.T) {
	s := sshtest.Start(t)
	m := New(secrets(s), time.Minute)
	defer m.Close()
	ctx := context.Background()
	tgt := Target{Host: s.Host, Port: s.Port, User: s.User, PasswordSecret: "pw", HostKey: FormatKey(s.HostKey)}
	sh, err := m.OpenShell(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	// A command reading stdin gets EOF instead of eating the markers.
	if r, err := m.ShellExec(ctx, sh.ID, "cat; read x; echo after", time.Second, 0); err != nil || r.TimedOut || r.Stdout != "after\n" {
		t.Fatalf("stdin: %v %+v", err, r)
	}
	// A syntax error is reported and the shell keeps working.
	if r, _ := m.ShellExec(ctx, sh.ID, "echo 'unterminated", time.Second, 0); r.ExitCode == 0 || r.TimedOut {
		t.Fatalf("syntax error: %+v", r)
	}
	if r, _ := m.ShellExec(ctx, sh.ID, "echo ok", time.Second, 0); r.Stdout != "ok\n" {
		t.Fatalf("after syntax error: %+v", r)
	}
	// Background output between commands is not attributed to the next one.
	m.ShellExec(ctx, sh.ID, "(sleep 0.1; echo stray) &", time.Second, 0)
	time.Sleep(300 * time.Millisecond)
	if r, _ := m.ShellExec(ctx, sh.ID, "echo mine", time.Second, 0); r.Stdout != "mine\n" {
		t.Fatalf("stray output: %q", r.Stdout)
	}
	// Private files are created with their mode.
	dir := t.TempDir()
	if fi, err := m.Upload(ctx, tgt, dir+"/key", []byte("secret"), 0o600); err != nil || fi.Mode != "0600" {
		t.Fatalf("upload: %v %+v", err, fi)
	}
	// Cancelling (not a deadline) is an error, not a timeout.
	cctx, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	if _, err := m.Exec(cctx, tgt, ExecRequest{Command: "sleep 5"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

// Output without newlines comes through in pieces, capped, and the
// command's end is still found.
func TestShellLongLine(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	sh, err := m.OpenShell(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.ShellExec(ctx, sh.ID, "head -c 3000000 /dev/zero | tr '\\0' x; echo; echo after", 30*time.Second, 1000)
	if err != nil || r.ExitCode != 0 || !r.Truncated || len(r.Stdout) > 1100 {
		t.Fatalf("%v code=%d truncated=%v len=%d", err, r.ExitCode, r.Truncated, len(r.Stdout))
	}
	r, err = m.ShellExec(ctx, sh.ID, "echo next", 10*time.Second, 0)
	if err != nil || strings.TrimSpace(r.Stdout) != "next" {
		t.Fatalf("shell after long line: %v %+v", err, r)
	}
}

// A failed upload never removes what is already at the path.
func TestUploadFailureKeepsTarget(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "d")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Upload(ctx, tgt, target, []byte("x"), 0o600); err == nil {
		t.Fatal("upload over a directory succeeded")
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		t.Fatalf("directory removed: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.mcpd-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// Replacing a file still works.
	f := filepath.Join(dir, "f")
	os.WriteFile(f, []byte("old"), 0o600)
	if _, err := m.Upload(ctx, tgt, f, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "new" {
		t.Fatalf("content %q", b)
	}
}
