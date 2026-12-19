package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// plan apply and destroy preview and ask first, unless --yes.
func TestPlanApplyConfirms(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	f := filepath.Join(t.TempDir(), "f")
	e.ok(`{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "a"}}}}`, "plan", "create", "p", "-f", "-")

	out := e.ok("n\n", "plan", "apply", "p")
	if !strings.Contains(out, "create") || !strings.Contains(out, "[y/N]") {
		t.Fatalf("no preview or prompt: %s", out)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("applied although declined")
	}
	e.ok("y\n", "plan", "apply", "p")
	if _, err := os.Stat(f); err != nil {
		t.Fatal("not applied after yes")
	}
	if out := e.ok("", "plan", "apply", "p"); !strings.Contains(out, "Nothing to change") {
		t.Fatalf("%s", out)
	}

	e.ok("n\n", "plan", "destroy", "p")
	if _, err := os.Stat(f); err != nil {
		t.Fatal("destroyed although declined")
	}
	// --json: stdout is one JSON document; the prompt is on stderr.
	out, errs, code := e.run("", "--json", "plan", "destroy", "p", "--yes")
	var rep map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &rep) != nil || rep["status"] != "ok" {
		t.Fatalf("exit %d: %q %s", code, out, errs)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("not destroyed with --yes")
	}
}
