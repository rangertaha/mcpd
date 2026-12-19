package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBuildingBlocksAndPrompts(t *testing.T) {
	c, _ := start(t)
	ctx := context.Background()
	dir := t.TempDir()
	c.ok("plugin_install", map[string]any{"source": testProvider})

	block := map[string]any{
		"description":  "Writes a file",
		"instructions": "Places one text file and returns what was written.",
		"inputs": map[string]any{
			"path": map[string]any{"type": "string", "required": true, "description": "absolute path"},
			"text": map[string]any{"type": "string", "default": "hi"},
		},
		"resources": map[string]any{"f": map[string]any{"type": "mcpdtest_file", "config": map[string]any{"filename": "${var.path}", "content": "${var.text}"}}},
		"outputs":   map[string]any{"written": map[string]any{"value": "${resource.f.written}", "type": "string", "description": "file content"}},
		"prompts": map[string]any{"place": map[string]any{"description": "Place a file", "template": "Put {{text}} at {{path}}.",
			"arguments": []any{map[string]any{"name": "path", "required": true}, map[string]any{"name": "text"}}}},
	}
	c.ok("plan_create", map[string]any{"name": "file", "spec": block})

	// Prompts are published and stay in sync with plans.
	list, err := c.cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range list.Prompts {
		names[p.Name] = true
	}
	if !names["file"] || !names["file.place"] {
		t.Fatalf("prompts %v", names)
	}
	got, err := c.cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "file.place", Arguments: map[string]string{"path": "/tmp/x", "text": "yo"}})
	if err != nil {
		t.Fatal(err)
	}
	text := got.Messages[0].Content.(*mcp.TextContent).Text
	if !strings.HasPrefix(text, "Put yo at /tmp/x.") || !strings.Contains(text, "path (string, required)") || !strings.Contains(text, "plan_run") {
		t.Fatalf("prompt text %q", text)
	}
	if _, err := c.cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "file.place"}); err == nil {
		t.Fatal("missing required argument accepted")
	}

	// Search shows signatures.
	res, _ := c.call("plan_search", map[string]any{"query": "file"})
	if !strings.Contains(res, `"required":true`) || !strings.Contains(res, `"instructions":"Places one text file`) {
		t.Fatalf("search %s", res)
	}

	// Compose: one request creates and applies a plan using the block twice.
	site := map[string]any{
		"inputs": map[string]any{"dir": map[string]any{"type": "string", "required": true}},
		"modules": map[string]any{
			"a": map[string]any{"plan": "file", "inputs": map[string]any{"path": "${var.dir}/a", "text": "one"}},
			"b": map[string]any{"plan": "file", "inputs": map[string]any{"path": "${var.dir}/b", "text": "${module.a.written}+two"}},
		},
		"outputs": map[string]any{"b": "${module.b.written}"},
	}
	v := c.ok("plan_validate", map[string]any{"spec": site})
	if v["nodes"].(float64) != 2 {
		t.Fatalf("validate %v", v)
	}
	if _, isErr := c.call("plan_run", map[string]any{"name": "site", "spec": site, "action": "apply"}); !isErr {
		t.Fatal("missing required input accepted")
	}
	rep := c.ok("plan_run", map[string]any{"name": "site", "action": "apply", "inputs": map[string]any{"dir": dir}})
	if rep["status"] != "ok" || rep["outputs"].(map[string]any)["b"] != "one+two" {
		t.Fatalf("apply %v", rep)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "b")); string(b) != "one+two" {
		t.Fatalf("b = %q", b)
	}
	st := c.ok("state_get", map[string]any{"plan": "site", "address": "resource.b/f", "path": "written"})
	if st["value"] != "one+two" {
		t.Fatalf("module state %v", st)
	}

	// Deleting the block's plan removes its prompts. site still uses it
	// as a module, so the delete needs force.
	if res, isErr := c.call("plan_delete", map[string]any{"name": "file"}); !isErr || !strings.Contains(res, "site") {
		t.Fatalf("used module deleted without force: %s", res)
	}
	c.ok("plan_delete", map[string]any{"name": "file", "force": true})
	list, _ = c.cs.ListPrompts(ctx, nil)
	for _, p := range list.Prompts {
		if strings.HasPrefix(p.Name, "file") {
			t.Fatalf("stale prompt %s", p.Name)
		}
	}
}
