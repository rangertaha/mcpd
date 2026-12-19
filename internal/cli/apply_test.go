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

	// Declined or unanswered: nothing changes, and the exit says so.
	out, _, code := e.run("n\n", "plan", "apply", "p")
	if code == 0 || !strings.Contains(out, "create") || !strings.Contains(out, "[y/N]") {
		t.Fatalf("declined apply: exit %d: %s", code, out)
	}
	if _, _, code := e.run("", "plan", "apply", "p"); code == 0 {
		t.Fatal("unanswered apply exited 0")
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
	// --json with nothing to change: one JSON document, not silence.
	if out := e.ok("", "--json", "plan", "apply", "p"); !json.Valid([]byte(out)) || !strings.Contains(out, `"status"`) {
		t.Fatalf("json no-change: %q", out)
	}

	if _, _, code := e.run("n\n", "plan", "destroy", "p"); code == 0 {
		t.Fatal("declined destroy exited 0")
	}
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

// A single-resource change with --json writes one JSON document.
func TestResourceChangeJSON(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	f := filepath.Join(t.TempDir(), "f")
	for _, args := range [][]string{
		{"--json", "p", "mcpdtest", "file", "create", "--name", "a", "--filename", f, "--content", "hi", "--yes"},
		{"--json", "p", "mcpdtest", "file", "update", "--ref", "a", "--content", "bye", "--yes"},
		{"--json", "p", "mcpdtest", "file", "update", "--ref", "a", "--content", "bye", "--yes"}, // no change
		{"--json", "p", "mcpdtest", "file", "delete", "--ref", "a", "--yes"},
	} {
		out := e.ok("", args...)
		dec := json.NewDecoder(strings.NewReader(out))
		var v map[string]any
		if err := dec.Decode(&v); err != nil || dec.More() {
			t.Fatalf("%v: stdout is not one JSON document: %q", args, out)
		}
	}
}

// -f FILE values get the same checks as flags: no secret in clear, no
// unknown attributes.
func TestResourceFileChecked(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	dir := t.TempDir()
	f := filepath.Join(dir, "out")
	for name, body := range map[string]string{
		"clear secret": `{"password": "hunter2"}`,
		"unknown":      `{"bogus": 1}`,
	} {
		j := filepath.Join(dir, "a.json")
		if err := os.WriteFile(j, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, errs, code := e.run("", "p", "mcpdtest", "file", "create", "--name", "a", "--filename", f, "--content", "x", "-f", j, "--yes"); code == 0 {
			t.Fatalf("%s accepted from -f: %s", name, errs)
		}
	}
	// A secret reference is fine.
	e.ok("s3cret\n", "s", "set", "mcpdtest/pw")
	j := filepath.Join(dir, "ok.json")
	_ = os.WriteFile(j, []byte(`{"password": "${secret.pw}"}`), 0o600)
	e.ok("", "p", "mcpdtest", "file", "create", "--name", "a", "--filename", f, "--content", "x", "-f", j, "--yes")
}

// list refuses --query instead of ignoring it.
func TestListRejectsQuery(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "list", "--query", "content"); code == 0 || !strings.Contains(errs, "--filter") {
		t.Fatalf("list --query: exit %d: %s", code, errs)
	}
}

// plan create -f refuses a clear sensitive value, as the agent tools do.
func TestPlanCreateRefusesClearSecret(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	f := filepath.Join(t.TempDir(), "f")
	spec := `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "` + f + `", "content": "a", "password": "hunter2"}}}}`
	if _, errs, code := e.run(spec, "plan", "create", "p", "-f", "-"); code == 0 || !strings.Contains(errs, "sensitive") {
		t.Fatalf("plan create: exit %d: %s", code, errs)
	}
}

// Deleting a resource already gone outside mcpd forgets it.
func TestDeleteGoneResource(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	f := filepath.Join(t.TempDir(), "f")
	e.ok("", "p", "mcpdtest", "file", "create", "--name", "g", "--filename", f, "--content", "x", "--yes")
	_ = os.Remove(f)
	if out := e.ok("", "p", "mcpdtest", "file", "delete", "--name", "g", "--yes"); strings.Contains(out, "No changes") {
		t.Fatalf("delete said: %s", out)
	}
	if _, _, code := e.run("", "p", "mcpdtest", "file", "get", "--name", "g"); code == 0 {
		t.Fatal("still recorded")
	}
}

// ${ in a flag value or a -f file is text, not a reference: written to
// the file as given.
func TestResourceLiteralDollarBrace(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	dir := t.TempDir()
	f, g := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	e.ok("", "p", "mcpdtest", "file", "create", "--name", "a", "--filename", f, "--content", "echo ${HOSTNAME}", "--yes")
	j := filepath.Join(dir, "b.json")
	_ = os.WriteFile(j, []byte(`{"content": "id=${resource.a.id} home=${HOME}"}`), 0o600)
	e.ok("", "p", "mcpdtest", "file", "create", "--name", "b", "--filename", g, "-f", j, "--yes")
	for path, want := range map[string]string{f: "echo ${HOSTNAME}", g: "id=${resource.a.id} home=${HOME}"} {
		if b, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(b), want) {
			t.Fatalf("%s: %q %v", path, b, err)
		}
	}
}

// Installing another program under a plugin's name says what it cleared,
// also when the name comes from the source (no --name).
func TestInstallClearedNote(t *testing.T) {
	e := newEnv(t)
	bin := buildTestProvider(t)
	e.ok("", "plugin", "install", bin)
	e.ok("", "plugin", "configure", "mcpdtest", "--profile", "prod", "--config", "prefix=p")
	other := filepath.Join(t.TempDir(), filepath.Base(bin))
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, b, 0o755); err != nil {
		t.Fatal(err)
	}
	_, errs, code := e.run("", "plugin", "install", other)
	if code != 0 || !strings.Contains(errs, "profiles (prod) were removed") {
		t.Fatalf("no note for the removed profile: %d %q", code, errs)
	}
}

// The CLI refuses a plugin named after a built-in provider, of any kind.
func TestInstallBuiltinNameRefused(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ssh", "k8s"} {
		if _, errs, code := e.run("", "plugin", "install", buildTestProvider(t), "--kind", "mcp", "--name", name); code == 0 || !strings.Contains(errs, "built-in") {
			t.Fatalf("%s: %d %q", name, code, errs)
		}
	}
}
