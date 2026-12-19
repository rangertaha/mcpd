package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// $${ is a literal "${", in plans and through modules.
func TestEscapedInterpolation(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	put(t, st, "blk", fmt.Sprintf(`{
	  "inputs": {"who": {"type": "string"}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "%s/m", "content": "hi $${USER} ${var.who}"}}}
	}`, dir))
	put(t, st, "esc", fmt.Sprintf(`{
	  "inputs": {"x": {"type": "string", "default": "v"}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "%s/f", "content": "echo $${HOME} ${var.x}"}},
	                "g": {"type": "mcpdtest_file", "config": {"filename": "%s/g", "content": "$${only}"}}},
	  "modules": {"m": {"plan": "blk", "inputs": {"who": "$${me}"}}}
	}`, dir, dir))
	rep, err := e.Execute(ctx, "esc", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	for f, want := range map[string]string{"f": "echo ${HOME} v", "g": "${only}", "m": "hi ${USER} ${me}"} {
		if got := read(t, filepath.Join(dir, f)); got != want {
			t.Errorf("%s: %q, want %q", f, got, want)
		}
	}
}
