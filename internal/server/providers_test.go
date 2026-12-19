package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentProviderTools(t *testing.T) {
	c, a := start(t)
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	dir := t.TempDir()
	f := filepath.Join(dir, "x.txt")

	// Progressive discovery.
	provs, _ := c.call("provider_list", struct{}{})
	if !strings.Contains(provs, `"mcpdtest"`) || !strings.Contains(provs, `"ssh"`) {
		t.Fatalf("providers: %s", provs)
	}
	types, _ := c.call("type_list", map[string]any{"provider": "mcpdtest"})
	if !strings.Contains(types, "mcpdtest_file") || !strings.Contains(types, `"read"`) {
		t.Fatalf("types: %s", types)
	}
	desc := c.ok("type_describe", map[string]any{"provider": "mcpdtest", "type": "file"})
	if desc["verbs"].(map[string]any)["delete"] != "destructive" || desc["resource_schema"] == nil {
		t.Fatalf("describe: %v", desc)
	}
	c.ok("provider_test", map[string]any{"provider": "mcpdtest"})

	// Validation before anything runs.
	for in, want := range map[string]map[string]any{
		"unknown attribute": {"filename": f, "content": "x", "colour": "red"},
		"computed":          {"filename": f, "content": "x", "written": "y"},
	} {
		res, isErr := c.call("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "x", "attributes": want})
		if !isErr || !strings.Contains(res, in) {
			t.Fatalf("%s: %s", in, res)
		}
	}
	if res, isErr := c.call("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "x", "attributes": map[string]any{"filename": f, "content": "x"},
		"provider_config": map[string]any{"prefix": "plain"}}); !isErr || !strings.Contains(res, "sensitive") {
		t.Fatalf("plain sensitive provider setting: %s", res)
	}
	os.Remove(f)

	// Create, dry run first.
	attrs := map[string]any{"filename": f, "content": "one"}
	dry := c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web", "attributes": attrs, "dry_run": true})
	if dry["action"] != "plan" {
		t.Fatalf("dry run: %v", dry)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("dry run wrote the file")
	}
	rep := c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web", "attributes": attrs})
	if rep["status"] != "ok" {
		t.Fatalf("create: %v", rep)
	}
	got := c.ok("resource_get", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web"})
	if got["written"] != "one" {
		t.Fatalf("get: %v", got)
	}
	list := c.ok("resource_list", map[string]any{"provider": "mcpdtest", "type": "file", "filter": map[string]string{"content": "one"}})
	if len(list["items"].([]any)) != 1 {
		t.Fatalf("list: %v", list)
	}

	// Update in place; a replacing update is refused unless allowed.
	c.ok("resource_update", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web", "attributes": map[string]any{"content": "two"}})
	if b, _ := os.ReadFile(f); string(b) != "two" {
		t.Fatalf("update: %q", b)
	}
	g := filepath.Join(dir, "moved.txt")
	// Refused as a tool error, so an agent loop does not take it as done.
	if res, isErr := c.call("resource_update", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web", "attributes": map[string]any{"filename": g}}); !isErr || !strings.Contains(res, "allow_replace") {
		t.Fatalf("replace not refused as an error: %v %s", isErr, res)
	}
	if _, err := os.Stat(g); err == nil {
		t.Fatal("refused update was applied")
	}
	c.ok("resource_update", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web", "attributes": map[string]any{"filename": g}, "allow_replace": true})
	if b, _ := os.ReadFile(g); string(b) != "two" {
		t.Fatalf("replace: %q", b)
	}

	// Data sources.
	if d := c.ok("data_read", map[string]any{"provider": "mcpdtest", "type": "echo", "attributes": map[string]any{"input": "hi"}}); d["output"] != "echo: hi" {
		t.Fatalf("data: %v", d)
	}
	if _, isErr := c.call("data_read", map[string]any{"provider": "mcpdtest", "type": "file"}); !isErr {
		t.Fatal("resource read as data source")
	}

	// Delete.
	c.ok("resource_delete", map[string]any{"provider": "mcpdtest", "type": "file", "name": "web"})
	if _, err := os.Stat(g); err == nil {
		t.Fatal("delete left the file")
	}

	// Read-only mode refuses changes but allows reads and previews.
	a.Config.ReadOnly = true
	ro := startWith(t, a)
	if res, isErr := ro.call("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "w", "attributes": attrs}); !isErr || !strings.Contains(res, "read-only") {
		t.Fatalf("read-only create: %s", res)
	}
	if res, isErr := ro.call("plan_run", map[string]any{"name": "x", "action": "apply"}); !isErr || !strings.Contains(res, "read-only") {
		t.Fatalf("read-only apply: %s", res)
	}
	ro.ok("type_list", map[string]any{"provider": "mcpdtest"})
	// Arbitrary commands and file writes can't be classed as safe.
	for tool, in := range map[string]map[string]any{
		"shell_exec": {"host": "p/h", "command": "id"},
		"shell_open": {"host": "p/h"},
		"file_write": {"host": "p/h", "path": "/tmp/x", "content": "x"},
		"file_copy":  {"from_host": "p/h", "from_path": "/a", "to_host": "p/h", "to_path": "/b"},
	} {
		if res, isErr := ro.call(tool, in); !isErr || !strings.Contains(res, "read-only") {
			t.Fatalf("read-only %s: %s", tool, res)
		}
	}
	if res, _ := ro.call("file_read", map[string]any{"host": "p/h", "path": "/etc/hostname"}); strings.Contains(res, "read-only") {
		t.Fatalf("file_read refused in read-only mode: %s", res)
	}
	ro.ok("data_read", map[string]any{"provider": "mcpdtest", "type": "echo", "attributes": map[string]any{"input": "hi"}})
}

func TestAgentWriteOnlyRefusedBeforeSave(t *testing.T) {
	c, _ := start(t)
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	f := filepath.Join(t.TempDir(), "x.txt")
	spec := map[string]any{"resources": map[string]any{"x": map[string]any{"type": "mcpdtest_file",
		"config": map[string]any{"filename": f, "content": "c", "secret_wo": "plain"}}}}
	res, isErr := c.call("plan_create", map[string]any{"name": "wo", "spec": spec})
	if !isErr || !strings.Contains(res, "write-only") {
		t.Fatalf("literal saved: %s", res)
	}
	if _, isErr := c.call("plan_get", map[string]any{"name": "wo"}); !isErr {
		t.Fatal("plan was stored")
	}
	// The resource tools treat it as secret-only.
	res, isErr = c.call("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "x",
		"attributes": map[string]any{"filename": f, "content": "c", "secret_wo": "plain"}})
	if !isErr || !strings.Contains(res, "secret") {
		t.Fatalf("resource tool: %s", res)
	}
	spec["resources"].(map[string]any)["x"].(map[string]any)["config"].(map[string]any)["secret_wo"] = "${secret.wo}"
	c.ok("plan_create", map[string]any{"name": "wo", "spec": spec})
}

func TestAgentLifecycle(t *testing.T) {
	c, _ := start(t)
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	f := filepath.Join(t.TempDir(), "x.txt")
	base := map[string]any{"provider": "mcpdtest", "type": "file", "name": "k"}
	with := func(extra map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	c.ok("resource_create", with(map[string]any{"attributes": map[string]any{"filename": f, "content": "a"}, "lifecycle": map[string]any{"prevent_destroy": true}}))
	if res, isErr := c.call("resource_delete", base); !isErr || !strings.Contains(res, "protected") {
		t.Fatalf("delete: %s", res)
	}
	if res, isErr := c.call("resource_update", with(map[string]any{"lifecycle": map[string]any{"prevent_destroy": false}})); !isErr || !strings.Contains(res, "only be lifted by a person") {
		t.Fatalf("agent unprotect: %s", res)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("file gone")
	}
	// resource_protect on another resource.
	g := filepath.Join(t.TempDir(), "y.txt")
	c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "m", "attributes": map[string]any{"filename": g, "content": "b"}})
	c.ok("resource_protect", map[string]any{"provider": "mcpdtest", "type": "file", "name": "m"})
	if res, isErr := c.call("resource_delete", map[string]any{"provider": "mcpdtest", "type": "file", "name": "m"}); !isErr || !strings.Contains(res, "protected") {
		t.Fatalf("protect tool: %s", res)
	}
	tools, err := c.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if strings.Contains(tl.Name, "unprotect") {
			t.Fatalf("agents have %s", tl.Name)
		}
	}
}

// A clear value for a sensitive attribute is refused in a plan spec, as
// for the resource tools; references (secrets, variables) are fine.
func TestAgentSensitiveRefusedBeforeSave(t *testing.T) {
	c, _ := start(t)
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	f := filepath.Join(t.TempDir(), "x.txt")
	cfg := map[string]any{"filename": f, "content": "c", "password": "hunter2"}
	spec := map[string]any{"resources": map[string]any{"x": map[string]any{"type": "mcpdtest_file", "config": cfg}}}
	for _, tool := range []string{"plan_create", "plan_validate"} {
		args := map[string]any{"name": "pw", "spec": spec}
		if tool == "plan_validate" {
			delete(args, "name")
		}
		if res, isErr := c.call(tool, args); !isErr || !strings.Contains(res, "sensitive") {
			t.Fatalf("%s took a clear password: %s", tool, res)
		}
	}
	if _, isErr := c.call("plan_get", map[string]any{"name": "pw"}); !isErr {
		t.Fatal("plan was stored")
	}
	// A variable default is stored too.
	spec["variables"] = map[string]any{"pw": map[string]any{"default": "hunter2"}}
	cfg["password"] = "${var.pw}"
	if res, isErr := c.call("plan_create", map[string]any{"name": "pw", "spec": spec}); !isErr || !strings.Contains(res, "sensitive") {
		t.Fatalf("clear default accepted: %s", res)
	}
	delete(spec, "variables")
	cfg["password"] = "${secret.pw}"
	c.ok("plan_create", map[string]any{"name": "pw", "spec": spec})
}

// A clear value stored before the check existed is not carried into a
// new spec by an update that does not touch it.
func TestAgentUpdateRefusesStoredClearValue(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	c.ok("secret_set", map[string]any{"name": "mcpdtest/pw", "value": "s3cret"})
	f := filepath.Join(t.TempDir(), "x.txt")
	c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "k",
		"attributes": map[string]any{"filename": f, "content": "a", "password": "${secret.pw}"}})
	p, err := a.Store.GetPlan(ctx, "p.mcpdtest.mcpdtest_file.k")
	if err != nil || !strings.Contains(p.Spec, "${secret.pw}") {
		t.Fatalf("stored spec: %v %s", err, p.Spec)
	}
	p.Spec = strings.Replace(p.Spec, "${secret.pw}", "hunter2", 1)
	if err := a.Store.UpdatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	res, isErr := c.call("resource_update", map[string]any{"provider": "mcpdtest", "type": "file", "name": "k",
		"attributes": map[string]any{"content": "b"}})
	if !isErr || !strings.Contains(res, "password") {
		t.Fatalf("update kept a clear password: %s", res)
	}
	c.ok("resource_update", map[string]any{"provider": "mcpdtest", "type": "file", "name": "k",
		"attributes": map[string]any{"content": "b", "password": "${secret.pw}"}})
}

// An empty input default is not a stored literal; a refused literal
// default is named.
func TestAgentEmptyDefaultAccepted(t *testing.T) {
	c, _ := start(t)
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	f := filepath.Join(t.TempDir(), "x.txt")
	spec := func(def string) map[string]any {
		return map[string]any{"inputs": map[string]any{"pw": map[string]any{"type": "string", "default": def}},
			"resources": map[string]any{"x": map[string]any{"type": "mcpdtest_file",
				"config": map[string]any{"filename": f, "content": "c", "password": "${var.pw}"}}}}
	}
	c.ok("plan_create", map[string]any{"name": "e", "spec": spec("")})
	if res, isErr := c.call("plan_create", map[string]any{"name": "l", "spec": spec("hunter2")}); !isErr || !strings.Contains(res, "default of var.pw") {
		t.Fatalf("literal default: %s", res)
	}
}

// Deleting a resource already deleted outside mcpd removes it from
// state; it does not report "no changes" and stay recorded.
func TestAgentDeleteGoneResource(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider, "name": "mcpdtest"})
	f := filepath.Join(t.TempDir(), "x.txt")
	args := map[string]any{"provider": "mcpdtest", "type": "file", "name": "g"}
	c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "g", "attributes": map[string]any{"filename": f, "content": "a"}})
	_ = os.Remove(f)
	c.ok("resource_delete", args)
	if _, err := a.Store.GetPlan(ctx, "p.mcpdtest.mcpdtest_file.g"); err == nil {
		t.Fatal("gone resource still recorded")
	}
	if res, isErr := c.call("resource_delete", args); !isErr || !strings.Contains(res, "no ") {
		t.Fatalf("second delete: %s", res)
	}
}

// A plan another plan uses as a module is not deleted without force.
func TestAgentDeleteUsedModule(t *testing.T) {
	c, _ := start(t)
	c.ok("plan_create", map[string]any{"name": "child", "spec": map[string]any{"outputs": map[string]any{"x": map[string]any{"value": "1"}}}})
	c.ok("plan_create", map[string]any{"name": "parent", "spec": map[string]any{"modules": map[string]any{"m": map[string]any{"plan": "child"}}}})
	if res, isErr := c.call("plan_delete", map[string]any{"name": "child"}); !isErr || !strings.Contains(res, "parent") {
		t.Fatalf("used module deleted: %s", res)
	}
	c.ok("plan_delete", map[string]any{"name": "child", "force": true})
}
