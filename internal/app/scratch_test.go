package app

import (
	"context"
	"testing"
)

// Scratch plan names don't repeat, even across processes (which a
// per-process counter could not promise).
func TestScratchIDUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := scratchID()
		if seen[id] || len(id) != 16 {
			t.Fatalf("id %q repeated or malformed", id)
		}
		seen[id] = true
	}
}

// The audit records the directory and environment names, not values.
func TestExecDetail(t *testing.T) {
	d := ExecDetail(HostExec{Command: "make", Dir: "/srv", Env: map[string]string{"TOKEN": "s3cret", "A": "1"}})
	if d != "make\n(in /srv)\n(env A, TOKEN)" {
		t.Fatalf("%q", d)
	}
}

// cmd.exe cannot quote a double quote: refused before anything runs.
func TestExecCmdQuotes(t *testing.T) {
	a := &App{}
	h := Host{Kind: KindWindows}
	if _, err := a.Exec(context.Background(), h, HostExec{Command: "dir", Shell: "cmd", Dir: `C:\x" & del /q C:\ & "`}); err == nil {
		t.Fatal("quote in cmd directory accepted")
	}
	if _, err := a.Exec(context.Background(), h, HostExec{Command: "dir", Shell: "cmd", Env: map[string]string{"A": `x" & calc & "`}}); err == nil {
		t.Fatal("quote in cmd env value accepted")
	}
}
