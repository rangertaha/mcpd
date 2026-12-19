package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.hcl")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadMissing(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "none.hcl"))
	if err != nil || cfg != Default() {
		t.Fatalf("got %+v, %v", cfg, err)
	}
}

func TestSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.hcl")
	cfg, err := Load(p)
	if err != nil || cfg.LogLevel != "info" || cfg.GitHubTokenSecret != "github_token" || !cfg.AutoInstalls() {
		t.Fatalf("defaults %+v %v", cfg, err)
	}
	for k, v := range map[string]string{"listen": "127.0.0.1:8765", "parallelism": "4", "auto_install": "false", "provider_idle": "2m", "log_level": "debug"} {
		if err := Set(p, k, v); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	cfg, err = Load(p)
	if err != nil || cfg.Listen != "127.0.0.1:8765" || cfg.Parallelism != 4 || cfg.AutoInstalls() || cfg.LogLevel != "debug" {
		t.Fatalf("after set %+v %v", cfg, err)
	}
	for _, bad := range [][2]string{{"parallelism", "-1"}, {"auto_install", "maybe"}, {"provider_idle", "soon"}, {"listen", "nohost"}, {"log_level", "loud"}, {"nope", "1"}} {
		if err := Set(p, bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if err := Unset(p, "parallelism"); err != nil {
		t.Fatal(err)
	}
	cfg, _ = Load(p)
	if cfg.Parallelism != 10 {
		t.Fatalf("unset: %d", cfg.Parallelism)
	}
	s, _ := Lookup("listen")
	if s.Value(cfg) != "127.0.0.1:8765" || len(Keys()) != len(Settings) {
		t.Fatal("lookup")
	}
}

func TestLoadValues(t *testing.T) {
	cfg, err := Load(write(t, "listen = \"127.0.0.1:1\"\nread_only = true\n"))
	if err != nil || cfg.Listen != "127.0.0.1:1" || !cfg.ReadOnly || cfg.LogLevel != "info" {
		t.Fatalf("got %+v, %v", cfg, err)
	}
}

func TestLoadErrors(t *testing.T) {
	for _, s := range []string{"listen = ", "log_level = \"loud\"", "unknown = 1"} {
		if _, err := Load(write(t, s)); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
	dir := t.TempDir()
	if _, err := Load(dir); err == nil {
		t.Error("directory: expected error")
	}
}

// Idle timeouts must parse and be at least a second: tiny values made
// the reapers panic, and bad connection_idle values were ignored.
func TestIdleValidated(t *testing.T) {
	for _, body := range []string{
		`provider_idle = "1ns"`, `provider_idle = "-5m"`,
		`connection_idle = "10 m"`, `connection_idle = "0s"`,
	} {
		p := filepath.Join(t.TempDir(), "config.hcl")
		if err := os.WriteFile(p, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Errorf("%s accepted", body)
		}
	}
	for _, v := range []string{"1ns", "-1s", "500ms"} {
		if _, err := ParseIdle(v, 0); err == nil {
			t.Errorf("ParseIdle(%q) accepted", v)
		}
	}
	if d, err := ParseIdle("", time.Minute); err != nil || d != time.Minute {
		t.Fatal(d, err)
	}
	c := Config{ConnectionIdle: "2m"}
	if d, err := c.ConnIdle(); err != nil || d != 2*time.Minute {
		t.Fatal(d, err)
	}
}

// A setting that did nothing is gone, and refused rather than ignored.
func TestLoadRemovedSetting(t *testing.T) {
	if _, err := Load(write(t, "expose_server_tools = true\n")); err == nil {
		t.Fatal("expose_server_tools accepted")
	}
}

// config set keeps the file's mode and writes through a symlink.
func TestSetKeepsModeAndSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles", "mcpd.hcl")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("database = \"postgres://u:pw@db/mcpd\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.hcl")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := Set(link, "log_level", "debug"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced: %v %v", fi.Mode(), err)
	}
	fi, err := os.Stat(real)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	if cfg, err := Load(link); err != nil || cfg.LogLevel != "debug" || cfg.Database == "" {
		t.Fatalf("%+v %v", cfg, err)
	}
	fresh := filepath.Join(dir, "new.hcl")
	if err := Set(fresh, "log_level", "warn"); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode %v", fi.Mode())
	}
}

// config shows the values the daemon uses, and refuses 0 where 0 would
// stop everything.
func TestEffectiveValues(t *testing.T) {
	s, _ := Lookup("connection_idle")
	if v := s.Value(Default()); v != "10m" {
		t.Fatalf("connection_idle shows %q", v)
	}
	path := filepath.Join(t.TempDir(), "c.hcl")
	for _, k := range []string{"parallelism", "max_concurrent_runs", "max_parallel_nodes"} {
		if err := Set(path, k, "0"); err == nil {
			t.Errorf("%s 0 accepted", k)
		}
	}
	if err := Set(path, "history_runs", "0"); err != nil {
		t.Errorf("history_runs 0 (keep all) refused: %v", err)
	}
}

// Settings that would only fail later are refused when set: a port out
// of range, a database mcpd cannot open (every command would fail).
func TestSetRefusesUnusable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.hcl")
	for _, kv := range [][2]string{{"listen", ":99999"}, {"listen", "127.0.0.1:0"}, {"metrics_listen", "localhost:nosuchservice"}, {"database", "postgres://u:pw@db/mcpd"}} {
		if err := Set(p, kv[0], kv[1]); err == nil {
			t.Errorf("%s %s accepted", kv[0], kv[1])
		}
	}
	for _, kv := range [][2]string{{"listen", "127.0.0.1:8765"}, {"listen", "[::1]:8765"}, {"metrics_listen", "localhost:http"}, {"database", "sqlite:///var/lib/mcpd/other.db"}, {"database", "/tmp/x.db"}, {"history_runs", "0"}} {
		if err := Set(p, kv[0], kv[1]); err != nil {
			t.Errorf("%s %s: %v", kv[0], kv[1], err)
		}
	}
}

// Listen addresses conflict when they bind the same port on a shared
// address: localhost is every loopback address, and all-interfaces
// conflicts with anything on that port.
func TestSameListener(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"127.0.0.1:18765", "localhost:18765", true},
		{"[::1]:18765", "localhost:18765", true},
		{"LOCALHOST:18765", "127.0.0.1:18765", true},
		{"0.0.0.0:18765", "127.0.0.1:18765", true},
		{":18765", "[::1]:18765", true},
		{"[::]:18765", "localhost:18765", true},
		{"127.0.0.1:http", "127.0.0.1:80", true},
		{"127.0.0.1:18765", "127.0.0.1:18766", false},
		{"127.0.0.1:18765", "[::1]:18765", false},
		{"127.0.0.1:18765", "127.0.0.2:18765", false},
		{"localhost:18765", "localhost:18766", false},
	} {
		if got := sameListener(c.a, c.b); got != c.want {
			t.Errorf("sameListener(%s, %s) = %v", c.a, c.b, got)
		}
		if got := sameListener(c.b, c.a); got != c.want {
			t.Errorf("sameListener(%s, %s) = %v", c.b, c.a, got)
		}
	}
}
