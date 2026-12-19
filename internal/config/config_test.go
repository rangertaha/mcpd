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
