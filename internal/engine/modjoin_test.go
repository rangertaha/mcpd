package engine

import (
	"context"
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
