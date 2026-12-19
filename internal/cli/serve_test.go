package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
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
