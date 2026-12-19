package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// plugin list shows every built-in provider, and only for the terraform
// kind.
func TestPluginListBuiltins(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	list := func(args ...string) string {
		var out, errb bytes.Buffer
		if code := runCLIContext(context.Background(), append([]string{"mcpd", "plugin", "list"}, args...), strings.NewReader(""), &out, &errb); code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
		return out.String()
	}
	all := list()
	for _, n := range []string{"k8s", "mcp", "rdp", "ssh"} {
		if !strings.Contains(all, "\n"+n+" ") {
			t.Errorf("built-in %s missing:\n%s", n, all)
		}
	}
	if out := list("--kind", "mcp"); strings.Contains(out, "builtin") {
		t.Errorf("built-ins listed as MCP servers:\n%s", out)
	}
}
