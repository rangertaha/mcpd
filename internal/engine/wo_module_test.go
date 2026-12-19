package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/catalog"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/zclconf/go-cty/cty"
)

// Write-only values passed through modules and input defaults are
// checked as the parent wrote them.
func TestWriteOnlyThroughModules(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	put(t, st, "child", fmt.Sprintf(`{
	  "inputs": {"pw": {"type": "string", "sensitive": true}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "secret_wo": "${var.pw}"}}}
	}`, filepath.Join(dir, "f")))

	// A secret reference through a module input is accepted.
	put(t, st, "ok", `{"modules": {"m": {"plan": "child", "inputs": {"pw": "${secret.token}"}}}}`)
	if rep, err := e.Execute(ctx, "ok", Options{Action: ActionPlan}); err != nil || rep.Status != StatusOK {
		t.Fatalf("secret through module refused: %v %+v", err, rep)
	}
	// A literal through a module input is refused.
	put(t, st, "lit", `{"modules": {"m": {"plan": "child", "inputs": {"pw": "hunter2"}}}}`)
	if rep, _ := e.Execute(ctx, "lit", Options{Action: ActionPlan}); rep == nil || !strings.Contains(fmt.Sprint(rep), "write-only") {
		t.Fatalf("literal through module accepted: %+v", rep)
	}
	// A literal default of the parent's input is stored too: refused.
	put(t, st, "def", `{"variables": {"p": "hunter2"}, "modules": {"m": {"plan": "child", "inputs": {"pw": "${var.p}"}}}}`)
	if rep, _ := e.Execute(ctx, "def", Options{Action: ActionPlan}); rep == nil || !strings.Contains(fmt.Sprint(rep), "write-only") {
		t.Fatalf("literal default accepted: %+v", rep)
	}

	// The catalog check (used before saving) sees through modules too.
	spec, err := e.Prepare(ctx, []byte(`{"modules": {"m": {"plan": "child", "inputs": {"pw": "${secret.token}"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	b := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{
		"filename":  {Type: cty.String, Required: true},
		"content":   {Type: cty.String, Required: true},
		"secret_wo": {Type: cty.String, Optional: true, WriteOnly: true},
	}}
	cat := catalog.Build("mcpdtest", "", &tfplugin.ProviderSchema{Resources: map[string]*tfplugin.Schema{"mcpdtest_file": {Block: b}}})
	typ, _ := cat.Type("mcpdtest_file")
	if p := catalog.WriteOnlyLiteral(typ.Resource, WriteOnlyView(spec, spec.Resources["m/f"].Config)); p != "" {
		t.Fatalf("catalog refused a secret through a module: %s", p)
	}
	nested := map[string]any{"settings": moduleExpr{V: map[string]any{"pw": "hunter2"}}}
	if got, _ := WriteOnlyView(spec, nested)["settings"].(map[string]any); got["pw"] != "hunter2" {
		t.Fatalf("nested module value hidden from checks: %#v", got)
	}
}

// A path into a literal default reaching a write-only attribute is a
// literal too: refused, directly and through a module.
func TestWriteOnlyDefaultPath(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	put(t, st, "direct", fmt.Sprintf(`{
	  "inputs": {"creds": {"default": {"password": "hunter2"}}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "secret_wo": "${var.creds.password}"}}}
	}`, filepath.Join(dir, "a")))
	if rep, _ := e.Execute(ctx, "direct", Options{Action: ActionPlan}); rep == nil || !strings.Contains(fmt.Sprint(rep), "write-only") {
		t.Fatalf("literal default by path accepted: %+v", rep)
	}
	put(t, st, "child", fmt.Sprintf(`{
	  "inputs": {"creds": {}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "secret_wo": "${var.creds.password}"}}}
	}`, filepath.Join(dir, "b")))
	put(t, st, "parent", `{"inputs": {"c": {"default": {"password": "hunter2"}}}, "modules": {"m": {"plan": "child", "inputs": {"creds": "${var.c}"}}}}`)
	if rep, _ := e.Execute(ctx, "parent", Options{Action: ActionPlan}); rep == nil || !strings.Contains(fmt.Sprint(rep), "write-only") {
		t.Fatalf("literal default by path through a module accepted: %+v", rep)
	}
}

// Sensitive attributes get the same run-time check as write-only ones,
// for specs stored without a cached schema: a literal is refused before
// anything is applied or stored in state.
func TestSensitiveLiteralRefusedAtRun(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "lit", fmt.Sprintf(`{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "password": "hunter2"}}}}`, f))
	if rep, _ := e.Execute(ctx, "lit", Options{Action: ActionApply}); rep == nil || !strings.Contains(fmt.Sprint(rep), "sensitive") {
		t.Fatalf("literal sensitive value accepted: %+v", rep)
	}
	if res, _ := st.Resources(ctx, "lit"); len(res) != 0 {
		t.Fatal("state stored")
	}
	put(t, st, "ref", fmt.Sprintf(`{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "password": "${secret.token}"}}}}`, f))
	if rep, err := e.Execute(ctx, "ref", Options{Action: ActionPlan}); err != nil || rep.Status != StatusOK {
		t.Fatalf("secret refused: %v %+v", err, rep)
	}
}

// An empty default means the value comes at run time: it is not a stored
// literal. A literal default that is refused names its input.
func TestEmptyDefaultNotLiteral(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	f := filepath.Join(t.TempDir(), "f")
	body := func(def string) string {
		return fmt.Sprintf(`{"inputs": {"pw": {"type": "string", "default": %q}},
		  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x", "password": "${var.pw}", "secret_wo": "${var.pw}"}}}}`, def, f)
	}
	put(t, st, "empty", body(""))
	if rep, err := e.Execute(ctx, "empty", Options{Action: ActionPlan}); err != nil || rep.Status != StatusOK {
		t.Fatalf("empty default refused: %v %+v", err, rep)
	}
	put(t, st, "lit", body("hunter2"))
	rep, _ := e.Execute(ctx, "lit", Options{Action: ActionPlan})
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "default of var.pw") {
		t.Fatalf("refusal does not name the input: %+v", rep)
	}
}

// DefaultSource blames an input only when its default is the value
// refused at that path.
func TestDefaultSource(t *testing.T) {
	s, err := Parse([]byte(`{"inputs": {
	  "env": {"type": "string", "default": "prod"},
	  "pw": {"type": "string", "default": "hunter2"},
	  "empty": {"type": "string", "default": ""},
	  "creds": {"type": "map(string)", "default": {"user": "u", "password": "p"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		cfg  string
		path string
		want string
	}{
		{`{"headers": {"Authorization": "tok123", "X-Env": "${var.env}"}}`, "headers", ""},
		{`{"password": "${var.pw}"}`, "password", "pw"},
		{`{"password": "${var.empty}"}`, "password", ""},
		{`{"password": "pre-${var.pw}"}`, "password", ""},
		{`{"login": {"password": "${var.creds.password}", "user": "${var.env}"}}`, "login.password", "creds"},
		{`{"login": {"password": "lit", "user": "${var.env}"}}`, "login.password", ""},
		{`{"block": [{"secret": "${var.pw}"}]}`, "block.secret", "pw"},
	} {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(c.cfg), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := s.DefaultSource(cfg, c.path); got != c.want {
			t.Errorf("%s at %s: got %q, want %q", c.cfg, c.path, got, c.want)
		}
	}
}
