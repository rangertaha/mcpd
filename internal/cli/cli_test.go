package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type env struct {
	t    *testing.T
	base string
}

func newEnv(t *testing.T) *env {
	base := t.TempDir()
	for k, d := range map[string]string{"MCPD_CONFIG_DIR": "c", "MCPD_STATE_DIR": "s", "MCPD_CACHE_DIR": "k", "MCPD_RUNTIME_DIR": "r"} {
		t.Setenv(k, filepath.Join(base, d))
	}
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	return &env{t: t, base: base}
}

func (e *env) run(stdin string, args ...string) (string, string, int) {
	e.t.Helper()
	var out, errb bytes.Buffer
	code := runCLI(append([]string{"mcpd"}, args...), strings.NewReader(stdin), &out, &errb)
	return out.String(), errb.String(), code
}

func (e *env) ok(stdin string, args ...string) string {
	e.t.Helper()
	out, errs, code := e.run(stdin, args...)
	if code != 0 {
		e.t.Fatalf("mcpd %s: exit %d: %s%s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

func TestCLI(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	if out := e.ok("", "version"); !strings.HasPrefix(out, "mcpd ") {
		t.Fatalf("version %q", out)
	}
	// Settings without touching files.
	e.ok("", "config", "set", "parallelism", "6")
	if out := e.ok("", "config", "get", "parallelism"); out != "6\n" {
		t.Fatalf("config get %q", out)
	}
	if _, errs, code := e.run("", "config", "set", "parallelism", "lots"); code == 0 || !strings.Contains(errs, "whole number") {
		t.Fatalf("bad setting: %d %s", code, errs)
	}
	if out := e.ok("", "config", "list"); !strings.Contains(out, "auto_install") || strings.Contains(out, "{") {
		t.Fatalf("config list %q", out)
	}
	// Secrets: from stdin, never listed with values; aliases work.
	e.ok("hunter2\n", "secret", "set", "gh/token", "--description", "GitHub")
	if out := e.ok("", "secrets", "list"); !strings.Contains(out, "gh/token") || strings.Contains(out, "hunter2") {
		t.Fatalf("secret list %q", out)
	}
	if out := e.ok("", "secret", "get", "gh/token"); out != "hunter2\n" {
		t.Fatalf("secret get %q", out)
	}
	// Context with readable output, not JSON.
	e.ok("", "context", "set", "_", "region", "us-east-1")
	out := e.ok("", "context", "get", "_", "region")
	if !strings.Contains(out, "value:") || !strings.Contains(out, "us-east-1") || strings.Contains(out, "{") {
		t.Fatalf("context get %q", out)
	}
	e.ok("", "context", "lock", "_", "region")
	if out := e.ok("", "context", "list"); !strings.Contains(out, "locked") {
		t.Fatalf("context list %q", out)
	}
	// Plugins and schema tables.
	if out := e.ok("", "plugins", "list"); !strings.Contains(out, "mcp") || !strings.Contains(out, "builtin") {
		t.Fatalf("plugin list %q", out)
	}
	if out := e.ok("", "plugin", "schema", "ssh", "ssh_exec"); !strings.Contains(out, "command") || !strings.Contains(out, "required") {
		t.Fatalf("schema %q", out)
	}
	// Plans: none yet; errors are clear.
	if out := e.ok("", "plan", "list"); !strings.Contains(out, "NAME") {
		t.Fatalf("plan list %q", out)
	}
	if _, errs, code := e.run("", "plan", "apply"); code == 0 || !strings.Contains(errs, "takes 1 argument") {
		t.Fatalf("arg check: %d %s", code, errs)
	}
	if _, errs, code := e.run("", "plan", "show", "nope"); code == 0 || !strings.Contains(errs, "nope") {
		t.Fatalf("missing plan: %d %s", code, errs)
	}
	// JSON only when asked for (hidden flag).
	if out := e.ok("", "--json", "secret", "list"); !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Fatalf("json %q", out)
	}
	help := e.ok("", "--help")
	if strings.Contains(help, "--json") || !strings.Contains(help, "plan") {
		t.Fatalf("help %q", help)
	}
	if strings.Contains(e.ok("", "plan", "--help"), "-f FILE") {
		t.Fatal("plan help shows JSON file commands")
	}
	// Man pages for every visible command.
	dir := filepath.Join(e.base, "man")
	e.ok("", "man", dir)
	for _, f := range []string{"mcpd.1", "mcpd-plan.1", "mcpd-plan-apply.1", "mcpd-secret-set.1"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || !bytes.HasPrefix(b, []byte(".TH")) {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "mcpd-plan-create.1")); err == nil {
		t.Fatal("man page for hidden command")
	}
}
