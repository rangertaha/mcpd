package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Plan files are read one way: what is saved is what runs, and what the
// users check sees. Trailing data and a BOM are refused at save; a
// duplicated key resolves the same way for the run and for the users
// check; whitespace around the object is fine.
func TestPlanFileForms(t *testing.T) {
	e := newEnv(t)
	e.ok("", "init", "--yes")
	dir := t.TempDir()
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	e.ok("", "plan", "create", "c", "-f", file("c.json", `{"inputs":{"name":{"type":"string"}}}`))
	uses := `{"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`

	for name, body := range map[string]string{
		"trailing object": uses + ` {}`,
		"trailing text":   uses + `x`,
		"BOM":             "\uFEFF" + uses,
	} {
		if out, errs, code := e.run("", "plan", "create", "t", "-f", file("t.json", body)); code == 0 {
			t.Errorf("%s: saved: %s", name, out)
		} else if name != "BOM" && !strings.Contains(errs, "data after the plan") {
			t.Errorf("%s: %s", name, errs)
		}
		if _, _, code := e.run("", "plan", "show", "t"); code == 0 {
			t.Fatalf("%s: stored", name)
		}
	}

	// A duplicated key is refused, at any depth: decoders disagree on it.
	for name, body := range map[string]string{
		"top level": `{"modules":{"z":{"plan":"nowhere"}},"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`,
		"nested":    `{"modules":{"m":{"plan":"c","plan":"nowhere","inputs":{"name":"x"}}}}`,
		// encoding/json matches field names case-insensitively and
		// would merge these.
		"modules and Modules": `{"modules":{"z":{"plan":"nowhere"}},"Modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`,
		"outputs and Outputs": `{"outputs":{"a":{"value":"1"}},"Outputs":{"b":{"value":"2"}}}`,
		"plan and Plan":       `{"modules":{"m":{"plan":"c","Plan":"nowhere","inputs":{"name":"x"}}}}`,
	} {
		if _, errs, code := e.run("", "plan", "create", "dup", "-f", file("dup.json", body)); code == 0 || !strings.Contains(errs, "given twice") {
			t.Errorf("duplicate key, %s: exit %d %s", name, code, errs)
		}
	}
	e.ok("", "plan", "create", "dup", "-f", file("dup.json", `{"modules":{"m":{"plan":"c","inputs":{"name":"x"}},"n":{"plan":"c","inputs":{"name":"y"}}}}`))
	e.ok("", "plan", "create", "ws", "-f", file("ws.json", "\n\t "+uses+" \n\n"))
	// Each user is recorded: the change is refused while either remains.
	for _, user := range []string{"dup", "ws"} {
		out, errs, code := e.run("", "plan", "update", "c", "-f", file("c2.json", `{}`))
		if code == 0 || !strings.Contains(out+errs, "would break plan "+user) {
			t.Fatalf("breaking update with %s using c: exit %d %s%s", user, code, out, errs)
		}
		e.ok("", "plan", "delete", user, "--yes")
	}
	e.ok("", "plan", "update", "c", "-f", file("c2.json", `{}`))
}
