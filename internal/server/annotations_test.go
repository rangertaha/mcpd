package server

import (
	"context"
	"testing"
)

// Tool hints tell clients what needs approval: tools that can destroy
// or overwrite are destructive, and tools that reach outside mcpd are
// open-world.
func TestToolAnnotations(t *testing.T) {
	c, _ := start(t)
	tools, err := c.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tl := range tools.Tools {
		got[tl.Name] = true
		a := tl.Annotations
		if a == nil || a.OpenWorldHint == nil {
			t.Fatalf("%s: no hints", tl.Name)
		}
		if *a.OpenWorldHint != openWorld[tl.Name] {
			t.Errorf("%s: openWorldHint %v", tl.Name, *a.OpenWorldHint)
		}
		switch tl.Name {
		case "server_call", "secret_set", "secret_delete", "plugin_configure", "resource_update", "resource_delete", "shell_exec", "file_write":
			if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
				t.Errorf("%s is not marked destructive", tl.Name)
			}
		}
	}
	for name := range openWorld {
		if !got[name] {
			t.Errorf("openWorld names %s, which is not a tool", name)
		}
	}
	for _, name := range []string{"server_call", "shell_exec", "plan_run", "data_read"} {
		if !openWorld[name] {
			t.Errorf("%s is not open-world", name)
		}
	}
}
