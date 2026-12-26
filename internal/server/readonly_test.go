package server

import (
	"strings"
	"testing"
)

// Read-only agents can't run commands through data sources,
// plans or refreshes.
func TestReadOnlyDataSources(t *testing.T) {
	c, a := start(t)
	// A plan with a data source that would run a command.
	c.ok("plan_create", map[string]any{"name": "probe", "spec": map[string]any{
		"data": map[string]any{"x": map[string]any{"type": "ssh_exec", "config": map[string]any{
			"connection": map[string]any{"host": "127.0.0.1", "user": "u", "port": 1, "password_secret": "pw"}, "command": "rm -rf /tmp/x"}}},
	}})

	a.Config.ReadOnly = true
	ro := startWith(t, a)
	expectRefused := func(tool string, in map[string]any) {
		t.Helper()
		res, isErr := ro.call(tool, in)
		if !strings.Contains(res, "read-only") {
			t.Fatalf("%s not refused (error=%v): %s", tool, isErr, res)
		}
	}
	expectRefused("data_read", map[string]any{"provider": "ssh", "type": "exec", "attributes": map[string]any{
		"connection": map[string]any{"host": "127.0.0.1", "user": "u", "port": 1, "password_secret": "pw"}, "command": "id"}})
	expectRefused("plan_run", map[string]any{"name": "probe", "action": "plan"})

	// Refresh writes state: refused.
	a.Config.ReadOnly = false
	dir := t.TempDir()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	c.ok("resource_create", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f", "attributes": map[string]any{"filename": dir + "/f", "content": "x"}})
	expectRefused("resource_get", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f", "refresh": true})
	ro.ok("resource_get", map[string]any{"provider": "mcpdtest", "type": "file", "name": "f"})
}
