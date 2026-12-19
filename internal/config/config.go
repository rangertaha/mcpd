// Package config loads mcpd's HCL config file.
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclparse"
)

// Config is the contents of config.hcl. Every field is optional.
type Config struct {
	// Listen is an optional TCP address for the MCP HTTP endpoint, such as
	// "127.0.0.1:8765". The daemon always serves its Unix socket.
	Listen string `hcl:"listen,optional"`
	// LogLevel is one of debug, info, warn or error.
	LogLevel string `hcl:"log_level,optional"`
	// GitHubTokenSecret names a secret holding a GitHub token, used for
	// release downloads (higher rate limits, private repos).
	GitHubTokenSecret string `hcl:"github_token_secret,optional"`
	// ExposeServerTools lists each managed MCP server's tools as mcpd tools,
	// named <server>__<tool>. Off, agents use the server_call tool.
	ExposeServerTools bool `hcl:"expose_server_tools,optional"`
	// ReadOnly refuses every agent tool that changes something: plan
	// apply and destroy, resource changes, host writes, secrets, plugins.
	ReadOnly bool `hcl:"read_only,optional"`
	// Database is a DSN; empty uses the SQLite file in the state directory.
	Database string `hcl:"database,optional"`
	// Parallelism is the default number of nodes a run executes at once.
	Parallelism int `hcl:"parallelism,optional"`
	// MaxConcurrentRuns caps runs in progress across plans.
	MaxConcurrentRuns int `hcl:"max_concurrent_runs,optional"`
	// MaxParallelNodes caps provider operations across all runs.
	MaxParallelNodes int `hcl:"max_parallel_nodes,optional"`
	// HistoryRuns is how many runs (with their changes) each plan keeps.
	HistoryRuns int `hcl:"history_runs,optional"`
	// ProviderIdle is how long the daemon keeps an unused provider warm.
	ProviderIdle string `hcl:"provider_idle,optional"`
	// MetricsListen is an optional TCP address for Prometheus /metrics.
	MetricsListen string `hcl:"metrics_listen,optional"`
	// AutoInstall installs providers a plan uses but nobody installed
	// from the Terraform Registry (hashicorp/<name> when undeclared), as
	// terraform init does. Default true.
	AutoInstall *bool `hcl:"auto_install,optional"`
	// ConnectionIdle is how long an unused SSH connection or shell stays open.
	ConnectionIdle string `hcl:"connection_idle,optional"`
}

// AutoInstalls reports whether auto_install is on (the default).
func (c Config) AutoInstalls() bool { return c.AutoInstall == nil || *c.AutoInstall }

// Default returns the config used when no file exists.
func Default() Config {
	return Config{LogLevel: "info", GitHubTokenSecret: "github_token", Parallelism: 10, MaxConcurrentRuns: 8,
		MaxParallelNodes: 32, HistoryRuns: 100, ProviderIdle: "5m"}
}

// Load reads path. A missing file yields Default.
func Load(path string) (Config, error) {
	cfg := Default()
	src, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	f, diags := hclparse.NewParser().ParseHCL(src, path)
	if diags.HasErrors() {
		return cfg, diags
	}
	if diags := gohcl.DecodeBody(f.Body, nil, &cfg); diags.HasErrors() {
		return cfg, diags
	}
	switch cfg.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		return cfg, fmt.Errorf("%s: log_level %q: want debug, info, warn or error", path, cfg.LogLevel)
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	if _, err := cfg.Idle(); err != nil {
		return cfg, fmt.Errorf("%s: provider_idle: %w", path, err)
	}
	if _, err := cfg.ConnIdle(); err != nil {
		return cfg, fmt.Errorf("%s: connection_idle: %w", path, err)
	}
	for name, v := range map[string]int{"parallelism": cfg.Parallelism, "max_concurrent_runs": cfg.MaxConcurrentRuns,
		"max_parallel_nodes": cfg.MaxParallelNodes, "history_runs": cfg.HistoryRuns} {
		if v < 0 {
			return cfg, fmt.Errorf("%s: %s must not be negative", path, name)
		}
	}
	return cfg, nil
}

// MinIdle is the shortest idle timeout: reapers tick at a fraction of
// it, so tiny values would spin (or panic, below 4ns).
const MinIdle = time.Second

// ParseIdle parses an idle timeout, def when v is empty. It must be at
// least MinIdle.
func ParseIdle(v string, def time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < MinIdle {
		return 0, fmt.Errorf("want a duration of at least %s, such as 30s, 5m or 1h, got %q", MinIdle, v)
	}
	return d, nil
}

// Idle parses ProviderIdle.
func (c Config) Idle() (time.Duration, error) { return ParseIdle(c.ProviderIdle, 5*time.Minute) }

// ConnIdle parses ConnectionIdle.
func (c Config) ConnIdle() (time.Duration, error) {
	return ParseIdle(c.ConnectionIdle, 10*time.Minute)
}
