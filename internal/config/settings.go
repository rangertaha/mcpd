package config

import (
	"context"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/store"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// Setting describes one setting for `mcpd config`.
type Setting struct {
	Key     string
	Kind    string // text, number, bool, duration, address, level
	Default string
	Help    string
	get     func(Config) string
}

func itoa(i int) string { return strconv.Itoa(i) }

// Settings lists every setting, in display order.
var Settings = []Setting{
	{"listen", "address", "", "TCP address for agents over HTTP, such as 127.0.0.1:8765 (Unix socket is always on)", func(c Config) string { return c.Listen }},
	{"metrics_listen", "address", "", "TCP address for Prometheus metrics", func(c Config) string { return c.MetricsListen }},
	{"log_level", "level", "info", "debug, info, warn or error", func(c Config) string { return c.LogLevel }},
	{"parallelism", "number", "10", "nodes one run executes at once", func(c Config) string { return itoa(c.Parallelism) }},
	{"max_concurrent_runs", "number", "8", "runs in progress at once, across plans", func(c Config) string { return itoa(c.MaxConcurrentRuns) }},
	{"max_parallel_nodes", "number", "32", "provider operations at once, across runs", func(c Config) string { return itoa(c.MaxParallelNodes) }},
	{"history_runs", "number", "100", "runs kept per plan, with their changes; 0 keeps all", func(c Config) string { return itoa(c.HistoryRuns) }},
	{"provider_idle", "duration", "5m", "how long an unused provider stays running", func(c Config) string { return c.ProviderIdle }},
	{"connection_idle", "duration", "10m", "how long an unused SSH connection or shell stays open", func(c Config) string { return c.ConnectionIdle }},
	{"auto_install", "bool", "true", "install providers plans use from the Terraform Registry", func(c Config) string { return strconv.FormatBool(c.AutoInstalls()) }},
	{"read_only", "bool", "false", "agents may only read: no applies, changes, installs, shell commands or file writes (file_read and lookups stay allowed); people at the CLI are not limited", func(c Config) string { return strconv.FormatBool(c.ReadOnly) }},
	{"github_token_secret", "text", "github_token", "secret holding a GitHub token for release downloads", func(c Config) string { return c.GitHubTokenSecret }},
	{"database", "text", "", "database location; empty uses the built-in SQLite file", func(c Config) string { return c.Database }},
}

// positive lists the number settings where 0 would mean nothing can run.
var positive = map[string]bool{"parallelism": true, "max_concurrent_runs": true, "max_parallel_nodes": true}

// Lookup finds a setting by key.
func Lookup(key string) (Setting, bool) {
	for _, s := range Settings {
		if s.Key == key {
			return s, true
		}
	}
	return Setting{}, false
}

// Keys lists setting keys.
func Keys() []string {
	out := make([]string, len(Settings))
	for i, s := range Settings {
		out[i] = s.Key
	}
	sort.Strings(out)
	return out
}

// Value is a setting's effective value in c.
func (s Setting) Value(c Config) string { return s.get(c) }

func (s Setting) parse(v string) (cty.Value, error) {
	if s.Key == "database" {
		if err := store.CheckDSN(v); err != nil {
			return cty.NilVal, err
		}
	}
	switch s.Kind {
	case "number":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cty.NilVal, fmt.Errorf("%s: want a whole number, got %q", s.Key, v)
		}
		if n == 0 && positive[s.Key] {
			return cty.NilVal, fmt.Errorf("%s: want at least 1, got 0 (mcpd config unset %s restores the default, %s)", s.Key, s.Key, s.Default)
		}
		return cty.NumberIntVal(int64(n)), nil
	case "bool":
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cty.NilVal, fmt.Errorf("%s: want true or false, got %q", s.Key, v)
		}
		return cty.BoolVal(b), nil
	case "duration":
		if _, err := ParseIdle(v, 0); err != nil {
			return cty.NilVal, fmt.Errorf("%s: %w", s.Key, err)
		}
	case "address":
		if v != "" {
			_, port, err := net.SplitHostPort(v)
			if err != nil {
				return cty.NilVal, fmt.Errorf("%s: want host:port, got %q", s.Key, v)
			}
			if n, err := net.LookupPort("tcp", port); err != nil || n < 1 || n > 65535 {
				return cty.NilVal, fmt.Errorf("%s: want a port from 1 to 65535, got %q", s.Key, port)
			}
		}
	case "level":
		switch v {
		case "debug", "info", "warn", "error":
		default:
			return cty.NilVal, fmt.Errorf("%s: want debug, info, warn or error", s.Key)
		}
	}
	return cty.StringVal(v), nil
}

// Set writes key = value to the config file at path, keeping the rest
// of the file. The result is checked before it replaces the file.
func Set(path, key, value string) error {
	s, ok := Lookup(key)
	if !ok {
		return fmt.Errorf("no setting %q; settings are: %s", key, strings.Join(Keys(), ", "))
	}
	v, err := s.parse(value)
	if err != nil {
		return err
	}
	if other, ok := listeners[key]; ok && value != "" {
		cfg, err := Load(path)
		if err != nil {
			return err
		}
		cur := map[string]string{"listen": cfg.Listen, "metrics_listen": cfg.MetricsListen}[other]
		if sameListener(value, cur) {
			return fmt.Errorf("%s: %s is already %s's address; the daemon could not listen on both", key, value, other)
		}
	}
	return edit(path, func(b *hclwrite.Body) { b.SetAttributeValue(key, v) })
}

// listeners pairs the two TCP address settings, which must differ.
var listeners = map[string]string{"listen": "metrics_listen", "metrics_listen": "listen"}

// sameListener reports whether listening on a and on b would conflict:
// the same port, on the same host or on all interfaces.
func sameListener(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ha, pa, errA := net.SplitHostPort(a)
	hb, pb, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil {
		return false
	}
	na, errA := net.LookupPort("tcp", pa)
	nb, errB := net.LookupPort("tcp", pb)
	if errA != nil || errB != nil || na != nb {
		return false
	}
	ia, ib := hostIPs(ha), hostIPs(hb)
	if ia == nil || ib == nil { // all interfaces
		return true
	}
	for ip := range ia {
		if ib[ip] {
			return true
		}
	}
	return false
}

// hostIPs is the set of addresses a listen host may bind, or nil for
// all interfaces. localhost counts as every loopback address (which one
// the daemon binds depends on the resolver); other names are resolved,
// briefly, and compared by name if they cannot be.
func hostIPs(h string) map[string]bool {
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsUnspecified() {
			return nil
		}
		return map[string]bool{ip.String(): true}
	}
	if h == "" {
		return nil
	}
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".localhost") {
		return map[string]bool{"127.0.0.1": true, "::1": true}
	}
	out := map[string]bool{strings.ToLower(h): true}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if ips, err := net.DefaultResolver.LookupIPAddr(ctx, h); err == nil {
		for _, ip := range ips {
			if ip.IP.IsUnspecified() {
				return nil
			}
			out[ip.IP.String()] = true
		}
	}
	return out
}

// Unset returns key to its default.
func Unset(path, key string) error {
	if _, ok := Lookup(key); !ok {
		return fmt.Errorf("no setting %q", key)
	}
	return edit(path, func(b *hclwrite.Body) { b.RemoveAttribute(key) })
}

func edit(path string, fn func(*hclwrite.Body)) error {
	src, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(src) == 0 {
		src = []byte(Header)
	}
	f, diags := hclwrite.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		return diags
	}
	fn(f.Body())
	// A symlinked config (kept with dotfiles) stays a symlink: write the
	// file it points at. Its mode is kept, so a 0600 file holding a
	// database password does not become group-readable.
	mode := os.FileMode(0o600)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
		if fi, err := os.Stat(real); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(f.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := Load(tmp.Name()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Header starts a config file written by mcpd.
const Header = "# mcpd settings. Change them with: mcpd config set KEY VALUE\n# List them with: mcpd config list\n\n"
