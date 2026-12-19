package tfplugin

import (
	"os"
	"strings"
)

// childDrop lists variables of mcpd's own environment that plugin
// processes never inherit: mcpd's secrets and its service plumbing.
// Values a plugin needs are given to it explicitly.
var childDrop = map[string]bool{
	"CREDENTIALS_DIRECTORY": true, // systemd credentials (the secret key)
	"NOTIFY_SOCKET":         true, // a plugin could tell systemd mcpd is ready or stopping
	"LISTEN_FDS":            true,
	"LISTEN_PID":            true,
	"LISTEN_FDNAMES":        true,
	"WATCHDOG_USEC":         true,
	"WATCHDOG_PID":          true,
	"GITHUB_TOKEN":          true, // used by mcpd to install plugins
	"GH_TOKEN":              true,
	"SSH_AUTH_SOCK":         true, // the user's agent: forwarded per session when asked
}

// ChildEnv is the environment for a plugin process: mcpd's, without its
// secrets (any MCPD_* variable and those above), plus extra.
func ChildEnv(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if childDrop[k] || strings.HasPrefix(k, "MCPD_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}
