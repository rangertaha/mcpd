package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Values joined into module text cannot make or break references.
func TestModuleJoinKeepsMeaning(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	put(t, st, "child", `{
	  "inputs": {"prefix": {"type": "string"}, "id": {"type": "string", "default": "x"}},
	  "outputs": {
	    "dep":    {"value": "${var.prefix}${var.id}"},
	    "secret": {"value": "${var.prefix}{secret.db}"},
	    "plain":  {"value": "<${var.prefix}>"}
	  }
	}`)
	for _, c := range []struct{ name, input, out string }{
		{"dep", `{"prefix": "$", "id": "${var.parent}"}`, "dep"},
		{"secret", `{"prefix": "$"}`, "secret"},
	} {
		spec := `{"inputs": {"parent": {"type": "string", "default": "p"}}, "modules": {"m": {"plan": "child", "inputs": ` + c.input + `}},
		  "outputs": {"o": {"value": "${module.m.` + c.out + `}"}}}`
		if _, err := e.Prepare(ctx, []byte(spec)); err == nil || !strings.Contains(err.Error(), "different expression") {
			t.Errorf("%s: join accepted: %v", c.name, err)
		}
	}
	// Ordinary joins, and escapes passed in, keep working.
	put(t, st, "ok", `{"modules": {"m": {"plan": "child", "inputs": {"prefix": "a$${b}"}}}, "outputs": {"o": {"value": "${module.m.plain}"}}}`)
	rep, err := e.Execute(ctx, "ok", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK || rep.Outputs["o"] != "<a${b}>" {
		t.Fatalf("%v %+v", err, rep)
	}
	// An escaped default means the same inside a module and outside it.
	put(t, st, "esc", `{"inputs": {"v": {"type": "string", "default": "$${x}"}}, "outputs": {"o": {"value": "${var.v}"}}}`)
	top, _ := e.Execute(ctx, "esc", Options{Action: ActionApply})
	put(t, st, "wrap", `{"modules": {"m": {"plan": "esc"}}, "outputs": {"o": {"value": "${module.m.o}"}}}`)
	mod, _ := e.Execute(ctx, "wrap", Options{Action: ActionApply})
	if top == nil || mod == nil || top.Outputs["o"] != mod.Outputs["o"] {
		t.Fatalf("escaped default differs: top %v, module %v", top.Outputs["o"], mod.Outputs["o"])
	}
}

// Module outputs declare types that are checked, as top-level ones are.
func TestModuleOutputTypes(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	put(t, st, "child", `{
	  "inputs": {"c": {"type": "string"}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+dir+`/f", "content": "${var.c}"}}},
	  "outputs": {"n": {"value": "${resource.f.content}", "type": "number"}}
	}`)
	put(t, st, "bad", `{"modules": {"m": {"plan": "child", "inputs": {"c": "abc"}}}, "outputs": {"o": {"value": "${module.m.n}"}}}`)
	if rep, _ := e.Execute(ctx, "bad", Options{Action: ActionApply}); rep == nil || !strings.Contains(fmt.Sprint(rep), "module m output n") {
		t.Fatalf("mistyped module output accepted: %+v", rep)
	}
	put(t, st, "good", `{"modules": {"m": {"plan": "child", "inputs": {"c": "42"}}}, "outputs": {"o": {"value": "${module.m.n}"}}}`)
	if rep, err := e.Execute(ctx, "good", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "lit", `{"outputs": {"n": {"value": "abc", "type": "number"}}}`)
	if _, err := e.Prepare(ctx, []byte(`{"modules": {"m": {"plan": "lit"}}}`)); err == nil {
		t.Fatal("mistyped literal module output accepted")
	}
}

// Sensitive literals are type checked as written, and a typed literal
// output reaches the parent converted.
func TestModuleTypedSensitiveLiterals(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	put(t, st, "child", `{
	  "inputs": {"port": {"type": "number", "sensitive": true}},
	  "outputs": {"p": {"value": "${var.port}", "type": "number"}, "five": {"value": "5", "type": "number"}}
	}`)
	put(t, st, "top", `{"modules": {"m": {"plan": "child", "inputs": {"port": 8080}}},
	  "outputs": {"five": {"value": "${module.m.five}"}, "ok": {"value": "${module.m.p}", "sensitive": true}}}`)
	rep, err := e.Execute(ctx, "top", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if b, _ := json.Marshal(rep.Outputs["five"]); string(b) != "5" {
		t.Fatalf("typed literal output not converted: %s", b)
	}
}

// A typed output keeps the marks of the parts inside it.
func TestTypedOutputKeepsInnerSensitive(t *testing.T) {
	e, st, _ := setup(t)
	put(t, st, "child", `{
	  "inputs": {"pw": {"sensitive": true}},
	  "outputs": {"conn": {"value": {"user": "a", "pw": "${var.pw}"}, "type": "object({user=string,pw=string})"}}
	}`)
	put(t, st, "top", `{"modules": {"m": {"plan": "child", "inputs": {"pw": "hunter2"}}},
	  "outputs": {"conn": {"value": "${module.m.conn}"}}}`)
	rep, err := e.Execute(context.Background(), "top", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if b, _ := json.Marshal(rep); strings.Contains(string(b), "hunter2") {
		t.Fatalf("password in report: %s", b)
	}
	if p, _ := st.GetPlan(context.Background(), "top"); strings.Contains(fmt.Sprint(p.Outputs), "hunter2") {
		t.Fatalf("password in stored outputs: %s", p.Outputs)
	}
}
