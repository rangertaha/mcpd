package installer

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock takes a plugin's lock, shared by every mcpd process using the
// plugins directory (the daemon, the CLI, stdio servers): installing,
// pruning and pinning a version happen under it. Call the result to
// release it.
func (in *Installer) Lock(name string) (func(), error) {
	dir := filepath.Join(in.Dir, sanitize(name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock plugin %s: %w", name, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
