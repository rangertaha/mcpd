package connect

import (
	"context"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

// Environment names are written into the command line, so only plain
// identifiers pass.
func TestCheckEnv(t *testing.T) {
	for _, bad := range []string{"A;id", "A=B", "$(id)", "1X", "A B", ""} {
		if CheckEnv(map[string]string{bad: "v"}, "") == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if CheckEnv(map[string]string{"GOOD_1": "any ; value $(x)"}, "/tmp/a b") != nil {
		t.Error("plain name refused")
	}
	if CheckEnv(nil, "a\x00b") == nil {
		t.Error("NUL in dir accepted")
	}

	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	_, err := m.Exec(context.Background(), tgt, ExecRequest{Command: "true", Env: map[string]string{"X=1; touch /tmp/pwned; Y": "v"}, Timeout: 10 * time.Second})
	if err == nil {
		t.Fatal("injected env name ran")
	}
}

// A hung sftp subsystem fails file operations in bounded time, and a
// dead one is replaced on the next operation.
func TestSFTPHangAndRestart(t *testing.T) {
	old := sftpStart
	sftpStart = time.Second
	defer func() { sftpStart = old }()
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	ctx := context.Background()
	dir := t.TempDir()

	s.SFTPHang.Store(true)
	start := time.Now()
	if _, err := m.Upload(ctx, tgt, dir+"/a", []byte("x"), 0o600); err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("hung sftp: %v after %s", err, time.Since(start))
	}
	s.SFTPHang.Store(false)
	if _, err := m.Upload(ctx, tgt, dir+"/a", []byte("x"), 0o600); err != nil {
		t.Fatalf("after the hang: %v", err)
	}
	s.KillSFTP()
	time.Sleep(200 * time.Millisecond)
	if _, err := m.Upload(ctx, tgt, dir+"/b", []byte("y"), 0o600); err != nil {
		t.Fatalf("after sftp died: %v", err)
	}
}

// A file operation on a server that stops answering ends with its
// context, and the next operation gets a fresh SFTP client.
func TestSFTPOpBounded(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	dir := t.TempDir()
	if _, err := m.Upload(context.Background(), tgt, dir+"/a", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SFTPStall.Store(true)
	defer s.SFTPStall.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := m.Download(ctx, tgt, dir+"/a", 0); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled download: %v after %s", err, time.Since(start))
	}
	s.SFTPStall.Store(false)
	if b, _, err := m.Download(context.Background(), tgt, dir+"/a", 0); err != nil || string(b) != "x" {
		t.Fatalf("after the stall: %q %v", b, err)
	}
}
