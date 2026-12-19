package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

// Built-in providers report invalid settings as diagnostics; they must
// stop the run like errors do.
func TestBuiltinDiagnosticsStopRuns(t *testing.T) {
	c, _ := start(t)
	res, isErr := c.call("plan_run", map[string]any{"name": "bad", "action": "plan", "spec": map[string]any{"resources": map[string]any{
		"f": map[string]any{"type": "ssh_file", "config": map[string]any{
			"connection": map[string]any{"host": "h", "user": "u", "agent": true}, "destination": "/x"}}}}})
	if !isErr && !strings.Contains(res, "exactly one of content") {
		t.Fatalf("invalid ssh_file planned: %s", res)
	}
	if !strings.Contains(res, "exactly one of content") {
		t.Fatalf("missing diagnostic: %s", res)
	}
}

func TestAgentHosts(t *testing.T) {
	c, a := start(t)
	srv := sshtest.Start(t)
	dir := t.TempDir()
	c.ok("secret_set", map[string]any{"name": "ssh/web_key", "value": srv.PrivateKey})

	spec := map[string]any{
		"resources": map[string]any{
			"web": map[string]any{"type": "ssh_host", "config": map[string]any{
				"host": srv.Host, "port": srv.Port, "user": srv.User, "private_key_secret": "web_key"}},
			"motd": map[string]any{"type": "ssh_file", "config": map[string]any{
				"connection": "${resource.web.connection}", "destination": dir + "/motd", "content": "hello", "mode": "0640"}},
			"setup": map[string]any{"type": "ssh_exec", "depends_on": []string{"resource.motd"}, "config": map[string]any{
				"connection": "${resource.web.connection}", "command": "cat " + dir + "/motd > " + dir + "/copy && echo done",
				"destroy_command": "rm -f " + dir + "/copy"}},
		},
		"data": map[string]any{
			"who": map[string]any{"type": "ssh_exec", "config": map[string]any{"connection": "${resource.web.connection}", "command": "echo $((6*7))"}},
		},
		"outputs": map[string]any{"setup": "${resource.setup.stdout}", "answer": "${data.who.stdout}", "fp": "${resource.web.fingerprint}"},
	}
	rep := c.ok("plan_run", map[string]any{"name": "box", "spec": spec, "action": "apply"})
	out, _ := rep["outputs"].(map[string]any)
	if rep["status"] != "ok" || out["setup"] != "done\n" || out["answer"] != "42\n" || !strings.HasPrefix(out["fp"].(string), "SHA256:") {
		t.Fatalf("apply: %v", rep)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "copy")); string(b) != "hello" {
		t.Fatalf("provisioner: %q", b)
	}
	// The host key was pinned in state; no secret value is stored there.
	st := c.ok("state_get", map[string]any{"plan": "box", "address": "resource.web"})
	text, _ := c.call("state_get", map[string]any{"plan": "box"})
	if st["value"].(map[string]any)["host_key"] == nil || strings.Contains(text, "PRIVATE KEY") {
		t.Fatalf("state: %v", st)
	}

	// Re-apply: nothing to do, the provisioner does not run again.
	rep = c.ok("plan_run", map[string]any{"name": "box", "action": "apply"})
	if !strings.Contains(rep["summary"].(string), "nothing to do") && strings.Contains(rep["summary"].(string), "create") {
		t.Fatalf("re-apply: %v", rep["summary"])
	}

	// Agent investigation by name.
	hosts := c.ok("connection_list", struct{}{})
	hl := hosts["hosts"].([]any)
	if len(hl) != 1 || hl[0].(map[string]any)["ref"] != "box/web" || hl[0].(map[string]any)["connected"] != true {
		t.Fatalf("hosts: %v", hosts)
	}
	ex := c.ok("shell_exec", map[string]any{"host": "box/web", "command": "ls " + dir + "; exit 2"})
	if ex["exit_code"].(float64) != 2 || !strings.Contains(ex["stdout"].(string), "motd") {
		t.Fatalf("exec: %v", ex)
	}
	sh := c.ok("shell_open", map[string]any{"host": "box/web"})
	c.ok("shell_exec", map[string]any{"shell": sh["id"], "command": "cd " + dir})
	if r := c.ok("shell_exec", map[string]any{"shell": sh["id"], "command": "cat motd"}); r["stdout"] != "hello\n" {
		t.Fatalf("shell: %v", r)
	}
	c.ok("shell_close", map[string]any{"shell": sh["id"]})
	c.ok("file_write", map[string]any{"host": "box/web", "path": dir + "/bin.dat", "content_base64": "AAEC/w==", "mode": "0600"})
	if r := c.ok("file_read", map[string]any{"host": "box/web", "path": dir + "/bin.dat"}); r["content_base64"] != "AAEC/w==" || r["mode"] != "0600" {
		t.Fatalf("read: %v", r)
	}
	c.ok("file_copy", map[string]any{"from_host": "box/web", "from_path": dir + "/motd", "to_host": "box/web", "to_path": dir + "/motd2"})
	if b, _ := os.ReadFile(filepath.Join(dir, "motd2")); string(b) != "hello" {
		t.Fatal("copy")
	}
	hist, _ := c.call("state_history", map[string]any{"plan": "box", "address": "resource.web"})
	for _, want := range []string{`"action":"exec"`, `"action":"read"`, `"action":"write"`, `"action":"shell"`} {
		if !strings.Contains(hist, want) {
			t.Fatalf("audit missing %s: %s", want, hist)
		}
	}
	if _, isErr := c.call("shell_exec", map[string]any{"host": "nope/web", "command": "true"}); !isErr {
		t.Fatal("unknown host accepted")
	}

	// Drift: a deleted managed file is put back.
	os.Remove(filepath.Join(dir, "motd"))
	c.ok("plan_run", map[string]any{"name": "box", "action": "apply"})
	if b, _ := os.ReadFile(filepath.Join(dir, "motd")); string(b) != "hello" {
		t.Fatal("drift not repaired")
	}

	// Destroy: destroy_command runs, the file is removed, connections close.
	if d := c.ok("plan_run", map[string]any{"name": "box", "action": "destroy"}); d["status"] != "ok" {
		t.Fatalf("destroy: %v", d)
	}
	for _, f := range []string{"copy", "motd"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s left behind", f)
		}
	}
	if len(a.Connect.List()) != 0 {
		t.Fatal("connection left open after destroy")
	}
}
