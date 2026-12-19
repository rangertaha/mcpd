package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderLifecycle(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	f := filepath.Join(t.TempDir(), "f.txt")

	e.ok("", "p", "mcpdtest", "file", "create", "--ref", "k", "--filename", f, "--content", "one", "--prevent-destroy")
	// --yes does not override protection.
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "delete", "--ref", "k", "--yes"); code == 0 || !strings.Contains(errs, "protected") {
		t.Fatalf("delete of protected: %d %s", code, errs)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "update", "--ref", "k", "--filename", f+".2", "--yes"); code == 0 || !strings.Contains(errs, "protected") {
		t.Fatalf("replace of protected: %d %s", code, errs)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("protected file gone")
	}

	// ignore_changes: content changes are not applied.
	e.ok("", "p", "mcpdtest", "file", "update", "--ref", "k", "--ignore-changes", "content", "--yes")
	if out := e.ok("", "p", "mcpdtest", "file", "update", "--ref", "k", "--content", "two", "--yes"); !strings.Contains(out, "No changes") {
		t.Fatalf("ignored change applied: %s", out)
	}
	if b, _ := os.ReadFile(f); string(b) != "one" {
		t.Fatalf("content: %q", b)
	}
	e.ok("", "p", "mcpdtest", "file", "update", "--ref", "k", "--ignore-changes", "", "--yes")

	// unprotect lifts it (plan flag included); then delete works.
	e.ok("", "p", "mcpdtest", "file", "unprotect", "--ref", "k")
	e.ok("", "p", "mcpdtest", "file", "delete", "--ref", "k", "--yes")
	if _, err := os.Stat(f); err == nil {
		t.Fatal("not deleted")
	}

	// protect on an existing resource.
	e.ok("", "p", "mcpdtest", "file", "create", "--ref", "m", "--filename", f, "--content", "x")
	e.ok("", "p", "mcpdtest", "file", "protect", "--ref", "m")
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "delete", "--ref", "m", "--yes"); code == 0 || !strings.Contains(errs, "protected") {
		t.Fatalf("protect: %s", errs)
	}
	if _, errs, code := e.run("", "p", "mcpdtest", "file", "protect", "--ref", "nope"); code == 0 || !strings.Contains(errs, "no ") {
		t.Fatalf("protect missing: %s", errs)
	}
}
