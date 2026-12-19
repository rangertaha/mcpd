package connect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// One caller giving up does not end another's operation on the shared
// client.
func TestSFTPCancelIsolated(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	dir := t.TempDir()
	if _, err := m.Upload(context.Background(), tgt, dir+"/a", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SFTPStall.Store(true)
	defer s.SFTPStall.Store(false)
	other := make(chan error, 1)
	go func() {
		_, err := m.Upload(context.Background(), tgt, dir+"/b", []byte("y"), 0o600)
		other <- err
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := m.Download(ctx, tgt, dir+"/a", 0); !errors.Is(err, errAbandoned) {
		t.Fatalf("cancelled download: %v", err)
	}
	s.SFTPStall.Store(false)
	select {
	case err := <-other:
		if err != nil {
			t.Fatalf("another caller's cancel broke this upload: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("upload never finished")
	}
	if b, err := os.ReadFile(dir + "/b"); err != nil || string(b) != "y" {
		t.Fatalf("upload: %q %v", b, err)
	}
}

// A server that stops answering loses its client; the next operation
// starts a new one.
func TestSFTPUnresponsiveDropped(t *testing.T) {
	op, probe := sftpOp, sftpProbe
	sftpOp, sftpProbe = 200*time.Millisecond, 200*time.Millisecond
	defer func() { sftpOp, sftpProbe = op, probe }()
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	dir := t.TempDir()
	if _, err := m.Upload(context.Background(), tgt, dir+"/a", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SFTPStall.Store(true)
	_, err := m.Upload(context.Background(), tgt, dir+"/a", []byte("z"), 0o600)
	if !errors.Is(err, errUnresponsive) || !strings.Contains(err.Error(), ".mcpd-") {
		t.Fatalf("hung upload: %v", err)
	}
	s.SFTPStall.Store(false)
	if b, _, err := m.Download(context.Background(), tgt, dir+"/a", 0); err != nil || len(b) == 0 {
		t.Fatalf("after the drop: %q %v", b, err)
	}
}

// Starting SFTP clients leaves no goroutines behind.
func TestSFTPStartNoLeak(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	c, release, err := m.acquire(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	round := func() {
		sc, err := c.sftpClient(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c.dropSFTP(sc)
	}
	round()
	time.Sleep(200 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 30; i++ {
		round()
	}
	time.Sleep(500 * time.Millisecond)
	if n := runtime.NumGoroutine(); n > before+10 {
		t.Fatalf("goroutines grew from %d to %d over 30 starts", before, n)
	}
}

// An abandoned upload never moves into place: a retry that succeeded
// meanwhile keeps its content. Until it ends, it keeps the connection in
// use, so the idle reaper cannot cut it off.
func TestSFTPAbandonedUpload(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	dir := t.TempDir()
	if _, err := m.Upload(context.Background(), tgt, dir+"/f", []byte("v0"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SFTPStall.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := m.Upload(ctx, tgt, dir+"/f", []byte("v1"), 0o600); !errors.Is(err, errAbandoned) {
		t.Fatalf("stalled upload: %v", err)
	}
	busy := func() int {
		for _, i := range m.List() {
			return i.Busy
		}
		return -1
	}
	if b := busy(); b < 1 {
		t.Fatalf("abandoned upload not holding its connection: busy %d", b)
	}
	s.SFTPStall.Store(false)
	if _, err := m.Upload(context.Background(), tgt, dir+"/f", []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for busy() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if b := busy(); b != 0 {
		t.Fatalf("connection still busy: %d", b)
	}
	if b, _ := os.ReadFile(dir + "/f"); string(b) != "v2" {
		t.Fatalf("abandoned upload landed over the retry: %q", b)
	}
	if left, _ := filepath.Glob(dir + "/f.mcpd-*"); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// An abandoned upload is not moved into place even when the server
// recovers: the caller was told it failed.
func TestSFTPAbandonedUploadNotCommitted(t *testing.T) {
	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	dir := t.TempDir()
	if _, err := m.Upload(context.Background(), tgt, dir+"/f", []byte("v0"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SFTPStall.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := m.Upload(ctx, tgt, dir+"/f", []byte("v1"), 0o600); !errors.Is(err, errAbandoned) {
		t.Fatalf("stalled upload: %v", err)
	}
	s.SFTPStall.Store(false)
	time.Sleep(time.Second)
	if b, _ := os.ReadFile(dir + "/f"); string(b) != "v0" {
		t.Fatalf("abandoned upload committed: %q", b)
	}
	if left, _ := filepath.Glob(dir + "/f.mcpd-*"); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
