// Package paths resolves mcpd's config, state, cache and runtime directories.
//
// Precedence, highest first: explicit MCPD_*_DIR variables, the directories
// systemd passes to a service (CONFIGURATION_DIRECTORY, STATE_DIRECTORY,
// CACHE_DIRECTORY, RUNTIME_DIRECTORY), the FHS locations when running as
// root, and the XDG base directories otherwise.
package paths

import (
	"errors"
	"fmt"
	"os"
	"os/user"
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

// Files is where the file provider stores downloads by default.
func (d Dirs) Files() string { return filepath.Join(d.State, "files") }

// Database is the path of the state database.
func (d Dirs) Database() string { return filepath.Join(d.State, "mcpd.db") }

// SecretKey is the path of the key that encrypts the secret store.
func (d Dirs) SecretKey() string { return filepath.Join(d.State, "secret.key") }

// ConfigFile is the path of the main config file.
func (d Dirs) ConfigFile() string { return filepath.Join(d.Config, "config.hcl") }

// Socket is the path of the daemon's MCP socket.
func (d Dirs) Socket() string { return filepath.Join(d.Runtime, "mcpd.sock") }

// Ensure creates the config, state and cache directories with owner-only
// permissions, and tightens one that exists with a looser mode (systemd's
// StateDirectory= makes 0755 by default). The runtime directory is the
// daemon's: see EnsureRuntime.
func (d Dirs) Ensure() error {
	if err := d.checkOwner(); err != nil {
		return err
	}
	for _, p := range []string{d.Config, d.State, d.Cache, d.Plugins()} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		if err := tighten(p, 0o077); err != nil {
			return err
		}
	}
	return nil
}

// checkOwner refuses root use of a state directory that belongs to
// another user (the packaged service's, for one): the files root would
// create there (database journal, secret key) are root's, and that user
// could no longer open them.
func (d Dirs) checkOwner() error {
	if geteuid() != 0 {
		return nil
	}
	uid, ok := ownerUID(d.State)
	if !ok || uid == 0 {
		return nil
	}
	who := fmt.Sprint(uid)
	if u, err := user.LookupId(who); err == nil {
		who = u.Username
	}
	return fmt.Errorf("%s belongs to %s: run mcpd as that user (sudo -u %s mcpd ...) so its files stay readable to it", d.State, who, who)
}

// geteuid is os.Geteuid; tests replace it.
var geteuid = os.Geteuid

// EnsureRuntime creates the runtime directory, for the daemon's socket.
// Its group may enter it (the socket's own mode decides who connects), so
// only group write and all access by others are removed.
func (d Dirs) EnsureRuntime() error {
	if err := os.MkdirAll(d.Runtime, 0o750); err != nil {
		return err
	}
	return tighten(d.Runtime, 0o027)
}

// chmod is os.Chmod; tests replace it.
var chmod = os.Chmod

// tighten removes the permission bits in deny from directory p. One with
// none of them is left alone (it may be on a read-only mount); one mcpd
// cannot change (another user's, or read-only) is left as its owner set
// it.
func tighten(p string, deny os.FileMode) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&deny == 0 {
		return nil
	}
	if err := chmod(p, fi.Mode().Perm()&^deny); err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EROFS) {
		return err
	}
	return nil
}

// Resolve returns the directories for the current process. Root and the
// service account (the mcpd system user the packages create) use the
// system directories, so that sudo -u mcpd mcpd ... manages the daemon's
// own state.
func Resolve() Dirs { return resolve(os.Getenv, os.Geteuid() == 0 || serviceAccount()) }

// ServiceUser is the system user the packaged service runs as.
const ServiceUser = name

// serviceAccount reports whether the process runs as ServiceUser.
func serviceAccount() bool {
	u, err := user.Current()
	return err == nil && u.Username == ServiceUser
}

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
