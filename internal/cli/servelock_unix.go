//go:build !windows

package cli

import (
	"errors"
	"os"
	"syscall"
)

// errServing means another process holds the serve lock.
var errServing = errors.New("another mcpd serve is running")

// lockServe takes the daemon's lock without waiting: one mcpd serve per
// runtime directory. The lock is released when the process exits, even
// if it crashes, so a stale socket can be told from a live daemon.
func lockServe(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errServing
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
