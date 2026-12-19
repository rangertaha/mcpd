package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

func TestModulesComposeIntoOneDAG(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()

	// A building block: writes a file, returns its id and contents.
	put(t, st, "file-block", `{
	  "description": "Writes one file",
	  "instructions": "Use to place a text file. Returns its path and content.",
	  "inputs": {
	    "path":    {"type": "string", "required": true, "description": "where", "pattern": "/.*"},
	    "text":    {"type": "string", "default": "hello"},
	    "copies":  {"type": "number", "default": 1, "min": 1, "max": 3},
	    "labels":  {"type": "map(string)", "default": {}}
	  },
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "${var.path}", "content": "${var.text} x${var.copies}", "tags": "${var.labels}"}}},
	  "outputs": {
	    "id":      {"value": "${resource.f.id}", "description": "file id", "type": "string"},
	    "written": "${resource.f.written}"
	  },
	  "prompts": {"place": {"description": "Place a file", "template": "Write {{text}} to {{path}} with plan_run.", "arguments": [{"name": "path", "required": true}, {"name": "text"}]}}
	}`)
	// A block using a block (nesting).
	put(t, st, "pair", `{
	  "inputs": {"base": {"type": "string", "required": true}},
	  "modules": {
	    "one": {"plan": "file-block", "inputs": {"path": "${var.base}/one", "text": "first"}},
	    "two": {"plan": "file-block", "inputs": {"path": "${var.base}/two", "text": "after ${module.one.written}"}}
	  },
	  "outputs": {"last": "${module.two.written}"}
	}`)
	put(t, st, "site", fmt.Sprintf(`{
	  "inputs": {"dir": {"type": "string", "default": %q}},
	  "modules": {
	    "pair": {"plan": "pair", "inputs": {"base": "${var.dir}"}},
	    "solo": {"plan": "file-block", "inputs": {"path": "${var.dir}/solo", "copies": 2, "labels": {"from": "${module.pair.last}"}}}
	  },
	  "resources": {"index": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/index", "content": "${module.solo.id}"}, "depends_on": ["module.pair"]}},
	  "outputs": {"index": "${resource.index.written}", "solo": "${module.solo.written}"}
	}`, dir))

	rep, err := e.Execute(ctx, "site", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if got := read(t, filepath.Join(dir, "two")); got != "after first x1 x1" {
		t.Fatalf("nested wiring: %q", got)
	}
	if got := read(t, filepath.Join(dir, "solo")); got != "hello x2" {
		t.Fatalf("defaults: %q", got)
	}
	if rep.Outputs["solo"] != "hello x2" || !strings.HasSuffix(fmt.Sprint(rep.Outputs["index"]), "solo") {
		t.Fatalf("outputs %v", rep.Outputs)
	}
	// Namespaced addresses, dependencies across module boundaries.
	views, _ := st.Views(ctx, "site")
	var addrs []string
	for _, v := range views {
		addrs = append(addrs, v.Address)
	}
	want := "resource.index resource.pair/one/f resource.pair/two/f resource.solo/f"
	if strings.Join(addrs, " ") != want {
		t.Fatalf("addresses %v", addrs)
	}
	if deps, _ := st.Walk(ctx, "site", "resource.pair/one/f", true); strings.Join(deps, " ") != "resource.index resource.pair/two/f resource.solo/f" {
		t.Fatalf("downstream of pair/one: %v", deps)
	}
	// Re-apply: nothing changes.
	rep, _ = e.Execute(ctx, "site", Options{Action: ActionApply})
	if !strings.Contains(rep.Summary, "nothing to do") && strings.Contains(rep.Summary, "create") {
		t.Fatalf("re-apply: %s", rep.Summary)
	}
	// Signature for agents.
	s, _ := e.Prepare(ctx, []byte(mustSpec(t, st, "file-block")))
	sig := s.Signature()
	if !sig.Inputs["path"].Required || sig.Inputs["copies"].Type != "number" || sig.Outputs["id"].Description != "file id" || sig.Prompts["place"] != "Place a file" {
		t.Fatalf("signature %+v", sig)
	}
	text, err := s.Prompts["place"].Render(map[string]string{"path": "/x", "text": "hi"})
	if err != nil || text != "Write hi to /x with plan_run." {
		t.Fatalf("prompt %q %v", text, err)
	}
	if _, err := s.Prompts["place"].Render(nil); err == nil {
		t.Fatal("missing prompt argument accepted")
	}
}

func mustSpec(t *testing.T, st *store.Store, name string) string {
	t.Helper()
	p, err := st.GetPlan(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return p.Spec
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

func TestModuleErrors(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	put(t, st, "block", `{"inputs": {"n": {"type": "number", "required": true, "max": 5}}, "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "/tmp/x${var.n}", "content": "x"}}}, "outputs": {"id": "${resource.f.id}"}}`)
	put(t, st, "loop-a", `{"modules": {"b": {"plan": "loop-b"}}}`)
	put(t, st, "loop-b", `{"modules": {"a": {"plan": "loop-a"}}}`)
	cases := map[string]string{
		`{"modules": {"m": {"plan": "block"}}}`:                                                                                               "input n is required",
		`{"modules": {"m": {"plan": "block", "inputs": {"n": 9}}}}`:                                                                           "at most 5",
		`{"modules": {"m": {"plan": "block", "inputs": {"n": "x"}}}}`:                                                                         "want number",
		`{"modules": {"m": {"plan": "block", "inputs": {"n": 1, "zz": 1}}}}`:                                                                  "has no input \"zz\"",
		`{"modules": {"m": {"plan": "nope"}}}`:                                                                                                "nope",
		`{"modules": {"m": {"plan": "loop-a"}}}`:                                                                                              "uses itself",
		`{"modules": {"m": {"plan": "block", "inputs": {"n": 1}}}, "outputs": {"o": "${module.m.zz}"}}`:                                       "no output \"zz\"",
		`{"modules": {"a": {"plan": "block", "inputs": {"n": "${module.b.id}"}}, "b": {"plan": "block", "inputs": {"n": "${module.a.id}"}}}}`: "depend on each other",
	}
	for spec, want := range cases {
		_, err := e.Prepare(ctx, []byte(spec))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", spec, err, want)
		}
	}
	// Typed inputs at run time.
	put(t, st, "typed", `{"inputs": {"env": {"type": "string", "enum": ["dev", "prod"], "default": "dev"}, "n": {"type": "number", "required": true}}, "resources": {}}`)
	for given, want := range map[string]string{`{}`: "input n is required", `{"n": 1, "env": "qa"}`: "must be one of", `{"n": 1, "x": 2}`: "not declared"} {
		var vars map[string]any
		_ = jsonUnmarshal(given, &vars)
		if _, err := e.Execute(ctx, "typed", Options{Action: ActionPlan, Variables: vars}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", given, err, want)
		}
	}
	if _, err := e.Execute(ctx, "typed", Options{Action: ActionPlan, Variables: map[string]any{"n": 2}}); err != nil {
		t.Fatal(err)
	}
	// Required context is checked before running.
	put(t, st, "needs", `{"context": [{"scope": "aws", "key": "region", "required": true}], "resources": {}}`)
	if _, err := e.Execute(ctx, "needs", Options{Action: ActionPlan}); err == nil || !strings.Contains(err.Error(), "needs context aws.region") {
		t.Fatalf("context: %v", err)
	}
	// Bad declarations are caught when parsing.
	for spec, want := range map[string]string{
		`{"inputs": {"x": {"type": "lst(string)"}}}`:            "type",
		`{"inputs": {"x": {"required": true, "default": 1}}}`:   "no default",
		`{"inputs": {"x": {"type": "number", "default": "a"}}}`: "default",
		`{"variables": {"x": 1}, "inputs": {"x": {}}}`:          "both",
		`{"prompts": {"p": {"description": "no template"}}}`:    "template is required",
		`{"modules": {"m": {}}}`:                                "plan is required",
		`{"outputs": {"o": {"value": 1, "type": "strin"}}}`:     "type",
	} {
		if _, err := Parse([]byte(spec)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", spec, err, want)
		}
	}
}

// Sensitivity survives module boundaries, and inputs fed by references
// are type-checked once the reference has a value.
func TestModuleSensitivityAndTypes(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	put(t, st, "secretfile", `{
	  "inputs": {"path": {"type": "string"}, "pw": {"type": "string", "sensitive": true}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "${var.path}", "content": "pw=${var.pw}"}}},
	  "outputs": {"content": {"value": "${resource.f.content}", "sensitive": true}, "id": "${resource.f.id}"}
	}`)
	put(t, st, "parent", fmt.Sprintf(`{
	  "modules": {"m": {"plan": "secretfile", "inputs": {"path": %q, "pw": "hunter2"}}},
	  "outputs": {"leak": "${module.m.content}", "id": "${module.m.id}"}
	}`, filepath.Join(dir, "f")))
	rep, err := e.Execute(ctx, "parent", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if rep.Outputs["leak"] != "(sensitive)" || rep.Outputs["id"] == "(sensitive)" {
		t.Fatalf("outputs %v", rep.Outputs)
	}
	// The input reached the node as sensitive: its content is masked in
	// the report, history and state view. (written is computed by the
	// provider, which decides its own sensitivity, as in Terraform.)
	after, _ := rep.Nodes[0].After.(map[string]any)
	if after["content"] != "(sensitive)" {
		t.Fatalf("node view: %v", after)
	}
	changes, _ := st.Changes(ctx, store.ChangeFilter{Plan: "parent"})
	views, _ := st.Views(ctx, "parent")
	for _, x := range []any{changes, views} {
		b, _ := json.Marshal(x)
		if strings.Contains(string(b), `"content":"pw=hunter2"`) {
			t.Fatalf("history or state view shows the secret: %s", b)
		}
	}
	if got := read(t, filepath.Join(dir, "f")); got != "pw=hunter2" {
		t.Fatalf("file %q", got)
	}

	// A number input fed a non-number reference fails when evaluated.
	put(t, st, "numbered", `{
	  "inputs": {"path": {"type": "string"}, "n": {"type": "number"}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "${var.path}", "content": "n=${var.n}"}}}
	}`)
	put(t, st, "typed", fmt.Sprintf(`{
	  "resources": {"src": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "not a number"}}},
	  "modules": {"m": {"plan": "numbered", "inputs": {"path": %q, "n": "${resource.src.content}"}}}
	}`, filepath.Join(dir, "src"), filepath.Join(dir, "n")))
	rep, _ = e.Execute(ctx, "typed", Options{Action: ActionApply})
	if rep == nil || rep.Status == StatusOK || !strings.Contains(fmt.Sprint(rep), "input m.n") {
		t.Fatalf("bad reference type accepted: %+v", rep)
	}
}

// Objects made through a module's own provider can still be deleted
// after the module is removed from the plan.
func TestOrphanAfterModuleRemoved(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "block", fmt.Sprintf(`{
	  "providers": {"alt": {"plugin": "mcpdtest"}},
	  "resources": {"f": {"type": "mcpdtest_file", "provider": "alt", "config": {"filename": %q, "content": "x"}}}
	}`, f))
	put(t, st, "outer", `{"modules": {"m": {"plan": "block"}}}`)
	if rep, err := e.Execute(ctx, "outer", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if r, _ := st.GetResource(ctx, "outer", "resource.m/f"); r.Plugin != "m/alt" {
		t.Fatalf("plugin key %q", r.Plugin)
	}
	put(t, st, "outer", `{}`)
	rep, err := e.Execute(ctx, "outer", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("orphan delete: %v %+v", err, rep)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("orphaned file not deleted")
	}
}

// Import works on a resource inside a module and takes plan inputs.
func TestImportIntoModule(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	f := filepath.Join(dir, "existing")
	if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	put(t, st, "block", `{
	  "inputs": {"path": {"type": "string", "required": true}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "${var.path}", "content": "old"}}}
	}`)
	put(t, st, "outer", `{
	  "inputs": {"path": {"type": "string", "required": true}},
	  "modules": {"m": {"plan": "block", "inputs": {"path": "${var.path}"}}}
	}`)
	if _, err := e.Import(ctx, "outer", "m/f", f, nil); err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("missing required input accepted: %v", err)
	}
	rep, err := e.Import(ctx, "outer", "m/f", f, map[string]any{"path": f})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if _, err := st.GetResource(ctx, "outer", "resource.m/f"); err != nil {
		t.Fatal(err)
	}
	rep, err = e.Execute(ctx, "outer", Options{Action: ActionPlan, Variables: map[string]any{"path": f}})
	if err != nil || rep.Status != StatusOK || strings.Contains(rep.Summary, "create") {
		t.Fatalf("imported object not managed: %v %+v", err, rep)
	}
}

// A parent's objects made from a module can still be destroyed after the
// module plan is deleted: destroy works from state.
func TestDestroyAfterModuleDeleted(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "child", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}}}`)
	put(t, st, "parent", `{"modules": {"m": {"plan": "child"}}}`)
	if rep, err := e.Execute(ctx, "parent", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if users, err := e.ModuleUsers(ctx, "child"); err != nil || len(users) != 1 || users[0] != "parent" {
		t.Fatalf("module users: %v %v", users, err)
	}
	if err := st.DeletePlan(ctx, "child"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, "parent", Options{Action: ActionPlan}); err == nil {
		t.Fatal("plan without its module worked")
	}
	rep, err := e.Execute(ctx, "parent", Options{Action: ActionDestroy})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("destroy without the module: %v %+v", err, rep)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("object not destroyed")
	}
	if res, _ := st.Resources(ctx, "parent"); len(res) != 0 {
		t.Fatalf("state left: %+v", res)
	}
}

// A module's provider fed by a sensitive input is recorded with the
// expression itself, so destroy can configure it after the module is
// gone; never as "(sensitive)", never as the resolved value.
func TestModuleProviderSensitiveRecorded(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "cloud", `{"inputs": {"key": {"type": "string", "sensitive": true}},
	  "providers": {"mcpdtest": {"config": {"prefix": "${var.key}"}}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}}}`)
	put(t, st, "app", `{"modules": {"m": {"plan": "cloud", "inputs": {"key": "${secret.token}"}}}}`)
	if rep, err := e.Execute(ctx, "app", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	res, err := st.Resources(ctx, "app")
	if err != nil || len(res) != 1 {
		t.Fatalf("%v %+v", err, res)
	}
	decl := res[0].ProviderDecl
	if !strings.Contains(decl, "${secret.token}") || strings.Contains(decl, "(sensitive)") {
		t.Fatalf("recorded provider: %s", decl)
	}
	if b, _ := os.ReadFile(f); strings.Contains(decl, strings.TrimSuffix(string(b), "x")) && len(b) > 1 {
		t.Fatalf("resolved value recorded: %s", decl)
	}
	if err := st.DeletePlan(ctx, "cloud"); err != nil {
		t.Fatal(err)
	}
	if rep, err := e.Execute(ctx, "app", Options{Action: ActionDestroy}); err != nil || rep.Status != StatusOK {
		t.Fatalf("destroy: %v %+v", err, rep)
	}
}
