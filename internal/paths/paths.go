// Package paths resolves mcpd's config, state, cache and runtime directories.
//
// Precedence, highest first: explicit MCPD_*_DIR variables, the directories
// systemd passes to a service (CONFIGURATION_DIRECTORY, STATE_DIRECTORY,
// CACHE_DIRECTORY, RUNTIME_DIRECTORY), the FHS locations when running as
// root, and the XDG base directories otherwise.
package paths

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const name = "mcpd"

// Dirs is the set of directories mcpd uses.
type Dirs struct {
	Config  string // config.hcl
	State   string // database, installed plugins, secret key
	Cache   string // downloads
	Runtime string // control socket
}

// Plugins is where installed plugin binaries live.
func (d Dirs) Plugins() string { return filepath.Join(d.State, "plugins") }

// Database is the path of the state database.
func (d Dirs) Database() string { return filepath.Join(d.State, "mcpd.db") }

// SecretKey is the path of the key that encrypts the secret store.
func (d Dirs) SecretKey() string { return filepath.Join(d.State, "secret.key") }

// ConfigFile is the path of the main config file.
func (d Dirs) ConfigFile() string { return filepath.Join(d.Config, "config.hcl") }

// Socket is the path of the daemon's MCP socket.
func (d Dirs) Socket() string { return filepath.Join(d.Runtime, "mcpd.sock") }

// Ensure creates every directory with owner-only permissions, and
// tightens one that exists with a looser mode (systemd's StateDirectory=
// makes 0755 by default).
func (d Dirs) Ensure() error {
	for _, p := range []string{d.Config, d.State, d.Cache, d.Runtime, d.Plugins()} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		if err := tighten(p); err != nil {
			return err
		}
	}
	return nil
}

// chmod is os.Chmod; tests replace it.
var chmod = os.Chmod

// tighten makes a looser directory owner-only. One already private is
// left alone (it may be on a read-only mount); one mcpd cannot change
// (another user's, or read-only) is left as its owner set it.
func tighten(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := chmod(p, 0o700); err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EROFS) {
		return err
	}
	return nil
}

// Resolve returns the directories for the current process.
func Resolve() Dirs { return resolve(os.Getenv, os.Geteuid() == 0) }

func resolve(getenv func(string) string, root bool) Dirs {
	home := getenv("HOME")
	pick := func(override, systemd, rootDir, xdgVar, xdgDefault string) string {
		if v := getenv(override); v != "" {
			return v
		}
		// systemd may pass several colon-separated directories; mcpd uses the first.
		if v := getenv(systemd); v != "" {
			return strings.SplitN(v, ":", 2)[0]
		}
		if root {
			return rootDir
		}
		if v := getenv(xdgVar); v != "" {
			return filepath.Join(v, name)
		}
		return filepath.Join(home, xdgDefault, name)
	}
	runtime := pick("MCPD_RUNTIME_DIR", "RUNTIME_DIRECTORY", "/run/mcpd", "XDG_RUNTIME_DIR", ".cache/run")
	return Dirs{
		Config:  pick("MCPD_CONFIG_DIR", "CONFIGURATION_DIRECTORY", "/etc/mcpd", "XDG_CONFIG_HOME", ".config"),
		State:   pick("MCPD_STATE_DIR", "STATE_DIRECTORY", "/var/lib/mcpd", "XDG_STATE_HOME", ".local/state"),
		Cache:   pick("MCPD_CACHE_DIR", "CACHE_DIRECTORY", "/var/cache/mcpd", "XDG_CACHE_HOME", ".cache"),
		Runtime: runtime,
	}
}
