package paths

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestResolveXDGDefaults(t *testing.T) {
	d := resolve(env(map[string]string{"HOME": "/home/u"}), false)
	want := Dirs{
		Config:  "/home/u/.config/mcpd",
		State:   "/home/u/.local/state/mcpd",
		Cache:   "/home/u/.cache/mcpd",
		Runtime: "/home/u/.cache/run/mcpd",
	}
	if d != want {
		t.Fatalf("got %+v, want %+v", d, want)
	}
}

func TestResolveXDGVars(t *testing.T) {
	d := resolve(env(map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/x/c", "XDG_RUNTIME_DIR": "/run/user/1"}), false)
	if d.Config != "/x/c/mcpd" || d.Runtime != "/run/user/1/mcpd" {
		t.Fatalf("got %+v", d)
	}
}

func TestResolveRoot(t *testing.T) {
	d := resolve(env(nil), true)
	if d.Config != "/etc/mcpd" || d.State != "/var/lib/mcpd" || d.Cache != "/var/cache/mcpd" || d.Runtime != "/run/mcpd" {
		t.Fatalf("got %+v", d)
	}
}

func TestResolveSystemdAndOverride(t *testing.T) {
	d := resolve(env(map[string]string{
		"STATE_DIRECTORY": "/var/lib/mcpd:/var/lib/other",
		"MCPD_CONFIG_DIR": "/opt/conf",
	}), true)
	if d.State != "/var/lib/mcpd" || d.Config != "/opt/conf" {
		t.Fatalf("got %+v", d)
	}
}

func TestEnsureAndHelpers(t *testing.T) {
	base := t.TempDir()
	d := Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s"), Cache: filepath.Join(base, "k"), Runtime: filepath.Join(base, "r")}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if d.Database() != filepath.Join(base, "s", "mcpd.db") || d.Socket() != filepath.Join(base, "r", "mcpd.sock") ||
		d.ConfigFile() != filepath.Join(base, "c", "config.hcl") || d.SecretKey() != filepath.Join(base, "s", "secret.key") {
		t.Fatal("unexpected helper paths")
	}
}

// Existing directories with a looser mode are tightened.
func TestEnsureTightens(t *testing.T) {
	base := t.TempDir()
	d := Dirs{Config: base + "/c", State: base + "/s", Cache: base + "/k", Runtime: base + "/r"}
	if err := os.MkdirAll(d.State, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d.State, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(d.State); fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir is %o", fi.Mode().Perm())
	}
}

// A private directory is not touched (it may be read-only), and one that
// cannot be changed (read-only mount, another owner) does not stop mcpd.
func TestEnsureReadOnly(t *testing.T) {
	base := t.TempDir()
	d := Dirs{Config: base + "/c", State: base + "/s", Cache: base + "/k", Runtime: base + "/r"}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	chmod = func(string, os.FileMode) error { calls++; return &os.PathError{Op: "chmod", Err: syscall.EROFS} }
	defer func() { chmod = os.Chmod }()
	if err := d.Ensure(); err != nil || calls != 0 {
		t.Fatalf("private dirs: %v, %d chmods", err, calls)
	}
	if err := os.Chmod(d.Config, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Ensure(); err != nil {
		t.Fatalf("read-only loose dir: %v", err)
	}
}

// The CLI does not create the runtime directory (only the daemon, which
// may be another user, needs it); the daemon's keeps group access, so
// members of its group can reach the socket, and loses the rest.
func TestEnsureRuntime(t *testing.T) {
	base := t.TempDir()
	d := Dirs{Config: base + "/c", State: base + "/s", Cache: base + "/k", Runtime: base + "/r"}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.Runtime); !os.IsNotExist(err) {
		t.Fatalf("Ensure created the runtime directory: %v", err)
	}
	if err := d.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d.Runtime, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(d.Runtime); fi.Mode().Perm() != 0o750 {
		t.Fatalf("runtime dir is %o, want 750", fi.Mode().Perm())
	}
	if err := os.Chmod(d.Runtime, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(d.Runtime); fi.Mode().Perm() != 0o750 {
		t.Fatalf("group access removed: %o", fi.Mode().Perm())
	}
}

// Root is refused a state directory that belongs to another user (the
// service's), so it never leaves files there that user cannot open; a
// root-owned or missing one is fine, and other users are not checked.
func TestRootRefusedOthersState(t *testing.T) {
	base := t.TempDir()
	d := Dirs{Config: base + "/c", State: base + "/s", Cache: base + "/k", Runtime: base + "/r"}
	if err := d.Ensure(); err != nil { // not root: never checked
		t.Fatal(err)
	}
	geteuid = func() int { return 0 }
	defer func() { geteuid = os.Geteuid }()
	if os.Getuid() == 0 {
		t.Skip("running as root: the state directory is root's")
	}
	err := d.Ensure()
	if err == nil || !strings.Contains(err.Error(), "sudo -u") {
		t.Fatalf("root on another user's state: %v", err)
	}
	fresh := Dirs{Config: base + "/c2", State: base + "/s2", Cache: base + "/k2", Runtime: base + "/r2"}
	if err := fresh.checkOwner(); err != nil {
		t.Fatalf("missing state dir: %v", err)
	}
}
