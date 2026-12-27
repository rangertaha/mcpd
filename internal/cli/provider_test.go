package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestProvider(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "terraform-provider-mcpdtest")
	if out, err := exec.Command("go", "build", "-o", bin, "../testprovider").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	return bin
}

func TestProviderCommands(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")

	// Discovery and help at every level, from the cached catalog.
	help := e.ok("", "p", "--help")
	for _, want := range []string{"mcpdtest", "ssh", "rdp", "k8s", "file", "unpack", "csv", "dataframe", "sqlite"} {
		if !strings.Contains(help, want) {
			t.Fatalf("p help lacks %s: %s", want, help)
		}
	}
	if h := e.ok("", "p", "mcpdtest", "--help"); !strings.Contains(h, "file") || !strings.Contains(h, "echo") || !strings.Contains(h, "--prefix") {
		t.Fatalf("provider help: %s", h)
	}
	if h := e.ok("", "p", "mcpdtest", "file", "--help"); !strings.Contains(h, "create") || !strings.Contains(h, "import") || strings.Contains(h, "read ") {
		t.Fatalf("type help: %s", h)
	}
	ch := e.ok("", "p", "mcpdtest", "file", "create", "--help")
	if !strings.Contains(ch, "--filename") || !strings.Contains(ch, "(string; required)") || !strings.Contains(ch, "--tags") || strings.Contains(ch, "--written") {
		t.Fatalf("create help: %s", ch)
	}
	if h := e.ok("", "provider", "mcpdtest", "mcpdtest_echo", "--help"); !strings.Contains(h, "read") || strings.Contains(h, "create") {
		t.Fatalf("data-only help: %s", h)
	}

	// Sensitive settings take secret references only.
	if _, errs, code := e.run("", "p", "mcpdtest", "--prefix", "plain", "file", "list"); code == 0 || !strings.Contains(errs, "secret://") {
		t.Fatalf("plain sensitive flag: %d %s", code, errs)
	}
	e.ok("pre: \n", "secret", "set", "mcpdtest/pfx")

	// Create with a provider setting from a secret; dry run first.
	args := []string{"p", "mcpdtest", "--prefix", "secret://pfx", "file", "create", "--ref", "a", "--filename", f, "--content", "hi", "--tags", "Env=dev,Team=core"}
	if out := e.ok("", append(args, "--dry-run")...); !strings.Contains(out, "+ a (mcpdtest_file) create") || !strings.Contains(out, "Dry run") {
		t.Fatalf("dry run: %s", out)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("dry run wrote the file")
	}
	if out := e.ok("", "p", "mcpdtest", "file", "list"); strings.Contains(out, "a ") {
		t.Fatalf("dry run left a resource: %s", out)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "create", "--ref", "b", "--content", "x"); code == 0 || !strings.Contains(errs, "missing required: --filename") {
		t.Fatalf("required: %s", errs)
	}
	if out := e.ok("", args...); !strings.Contains(out, "1 create") {
		t.Fatalf("create: %s", out)
	}
	if b, _ := os.ReadFile(f); string(b) != "pre: hi" {
		t.Fatalf("file: %q", b)
	}
	if _, errs, code := e.run("", args...); code == 0 || !strings.Contains(errs, "already exists") {
		t.Fatalf("create twice: %s", errs)
	}

	// Read back: list, get, query, output text. No secret values shown.
	if out := e.ok("", "p", "mcpdtest", "file", "list"); !strings.Contains(out, "a ") || !strings.Contains(out, f) {
		t.Fatalf("list: %s", out)
	}
	get := e.ok("", "p", "mcpdtest", "file", "get", "--ref", "a")
	if !strings.Contains(get, "written") || !strings.Contains(get, "pre: hi") || strings.Contains(get, "{") {
		t.Fatalf("get: %s", get)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "get", "--ref", "a", "--query", "tags.Env"); out != "dev\n" {
		t.Fatalf("query: %q", out)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "get", "--ref", "a", "-o", "text", "--query", "content,filename"); !strings.Contains(out, "content\thi") {
		t.Fatalf("text: %q", out)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "get", "--ref", "nope"); code == 0 || !strings.Contains(errs, "no mcpdtest_file named") {
		t.Fatalf("get missing: %s", errs)
	}

	// Update keeps other attributes and the provider settings; asks first.
	out, errs, code := e.run("n\n", "p", "mcpdtest", "file", "update", "--ref", "a", "--content", "bye")
	if code == 0 || !strings.Contains(out, "content: hi -> bye") || !strings.Contains(errs, "nothing was changed") {
		t.Fatalf("declined update: exit %d: %s %s", code, out, errs)
	}
	if b, _ := os.ReadFile(f); string(b) != "pre: hi" {
		t.Fatalf("declined update changed the file: %q", b)
	}
	// The confirmation shows a cleared attribute.
	if out, _, _ := e.run("n\n", "p", "mcpdtest", "file", "update", "--ref", "a", "--unset", "tags"); !strings.Contains(out, "tags: ") || !strings.Contains(out, "-> (none)") {
		t.Fatalf("unset not shown: %s", out)
	}
	e.ok("", "p", "mcpdtest", "file", "update", "--ref", "a", "--content", "bye", "--unset", "tags", "--yes")
	if b, _ := os.ReadFile(f); string(b) != "pre: bye" {
		t.Fatalf("update: %q", b)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "get", "--ref", "a", "--query", "tags"); out != "\n" {
		t.Fatalf("unset: %q (one value prints raw: null is empty, not -)", out)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "update", "--ref", "a", "--content", "bye", "--yes"); !strings.Contains(out, "No changes") {
		t.Fatalf("no-op update: %s", out)
	}

	// Data sources are read, not stored.
	if out := e.ok("", "p", "mcpdtest", "echo", "read", "--input", "ping", "--query", "output"); strings.TrimSpace(out) != "echo: ping" {
		t.Fatalf("read: %q", out)
	}

	// Profiles.
	e.ok("", "plugin", "configure", "mcpdtest", "--profile", "loud", "--config", "prefix=secret://pfx")
	g := filepath.Join(dir, "g.txt")
	e.ok("", "p", "mcpdtest", "--profile", "loud", "file", "create", "--ref", "g", "--filename", g, "--content", "x")
	if b, _ := os.ReadFile(g); string(b) != "pre: x" {
		t.Fatalf("profile: %q", b)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "--profile", "nope", "file", "create", "--ref", "h", "--filename", g, "--content", "x"); code == 0 || !strings.Contains(errs, "no profile") {
		t.Fatalf("missing profile: %s", errs)
	}
	if out := e.ok("", "p", "mcpdtest", "test"); !strings.Contains(out, "accepted") {
		t.Fatalf("test: %s", out)
	}

	// Paging.
	if out := e.ok("", "p", "mcpdtest", "file", "list", "--max-items", "1"); !strings.Contains(out, "NextToken: a") {
		t.Fatalf("page 1: %s", out)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "list", "--starting-token", "a"); !strings.Contains(out, "g ") || strings.Contains(out, "\na ") {
		t.Fatalf("page 2: %s", out)
	}

	// Plans made by these commands stay out of plan listings.
	if out := e.ok("", "plan", "list"); strings.Contains(out, "p.mcpdtest") {
		t.Fatalf("plan list: %s", out)
	}

	// Types, aliases, defaults and filters.
	if out := e.ok("", "p", "mcpdtest", "types", "--search", "echo"); !strings.Contains(out, "echo") || strings.Contains(out, "file ") {
		t.Fatalf("types: %s", out)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "show", "--ref", "g", "--query", "content"); out != "x\n" {
		t.Fatalf("show alias: %q", out)
	}
	e.ok("", "p", "mcpdtest", "configure", "--default", "content=from-default")
	d := filepath.Join(dir, "d.txt")
	e.ok("", "p", "mcpdtest", "file", "create", "--ref", "d", "--filename", d, "--tags", "Env=prod")
	if b, _ := os.ReadFile(d); string(b) != "from-default" {
		t.Fatalf("default: %q", b)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "list", "--filter", "tags.Env=prod"); !strings.Contains(out, "d ") || strings.Contains(out, "g ") {
		t.Fatalf("filter: %s", out)
	}
	e.ok("", "p", "mcpdtest", "configure", "--default", "content=")
	e.ok("", "p", "mcpdtest", "file", "delete", "--ref", "d", "--yes")

	// Delete asks; --yes skips the question.
	if out, errs, code := e.run("", "p", "mcpdtest", "file", "delete", "--ref", "a"); code == 0 || !strings.Contains(out, "Delete it?") || !strings.Contains(errs, "nothing was changed") {
		t.Fatalf("delete without answer: exit %d: %s %s", code, out, errs)
	}
	e.ok("", "p", "mcpdtest", "file", "delete", "--ref", "a", "--yes")
	if _, err := os.Stat(f); err == nil {
		t.Fatal("delete left the file")
	}

	// Import an existing object by id; its attributes become its config.
	imp := filepath.Join(dir, "imp.txt")
	os.WriteFile(imp, []byte("existing"), 0o644)
	e.ok("", "p", "mcpdtest", "file", "import", "--ref", "i", "--id", imp)
	if out := e.ok("", "p", "mcpdtest", "file", "get", "--ref", "i", "--query", "content"); out != "existing\n" {
		t.Fatalf("imported: %q", out)
	}
	// Nothing to change after import: the read values are its config.
	if out := e.ok("", "p", "mcpdtest", "file", "update", "--ref", "i", "--yes"); !strings.Contains(out, "No changes") {
		t.Fatalf("after import: %s", out)
	}
	if out := e.ok("", "p", "mcpdtest", "file", "update", "--ref", "i", "--content", "changed", "--dry-run"); !strings.Contains(out, "content: existing -> changed") {
		t.Fatalf("update imported: %s", out)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "import", "--ref", "i", "--id", imp); code == 0 || !strings.Contains(errs, "already exists") {
		t.Fatalf("import twice: %s", errs)
	}
}

// An --output the CLI cannot give is refused, not printed as a table.
func TestOutputFormatChecked(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	for _, o := range []string{"json", "yaml", "txt"} {
		if out, errs, code := e.run("", "p", "mcpdtest", "file", "list", "-o", o); code == 0 || !strings.Contains(errs, "want table or text") {
			t.Fatalf("-o %s: exit %d: %s%s", o, code, out, errs)
		}
	}
	e.ok("", "p", "mcpdtest", "file", "list", "-o", "text")
}

// Importing an object whose text holds ${...} keeps it as text: the
// next update has nothing to change instead of failing on a reference.
func TestImportLiteralDollarBrace(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	imp := filepath.Join(t.TempDir(), "init.sh")
	os.WriteFile(imp, []byte("echo ${HOSTNAME} ${resource.x.id}"), 0o644)
	e.ok("", "p", "mcpdtest", "file", "import", "--ref", "i", "--id", imp)
	if out := e.ok("", "p", "mcpdtest", "file", "update", "--ref", "i", "--yes"); !strings.Contains(out, "No changes") {
		t.Fatalf("after import: %s", out)
	}
	if b, _ := os.ReadFile(imp); string(b) != "echo ${HOSTNAME} ${resource.x.id}" {
		t.Fatalf("file changed: %q", b)
	}
}
