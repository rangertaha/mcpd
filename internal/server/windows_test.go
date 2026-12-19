package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
	"github.com/rangertaha/mcpd/internal/wincon/wintest"
)

func TestAgentWindowsHosts(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	c, _ := start(t)
	rdp := wintest.NewRDP(t)
	wr := wintest.NewWinRM(t, "admin", "s3cret")
	host, port := wr.Addr()
	dir := t.TempDir()
	c.ok("secret_set", map[string]any{"name": "rdp/admin_pw", "value": "s3cret"})

	hostCfg := map[string]any{"host": host, "port": rdp.Port(), "user": "admin", "password_secret": "admin_pw",
		"winrm_port": port, "winrm_auth": "basic"}
	spec := map[string]any{
		"resources": map[string]any{
			"win": map[string]any{"type": "rdp_host", "config": hostCfg},
			"cfg": map[string]any{"type": "rdp_file", "config": map[string]any{
				"connection": "${resource.win.connection}", "destination": dir + "/app.ini", "content": "[app]\nport=80\n"}},
			"svc": map[string]any{"type": "rdp_exec", "depends_on": []string{"resource.cfg"}, "config": map[string]any{
				"connection": "${resource.win.connection}", "command": "(Get-Content -Raw -LiteralPath '" + dir + "/app.ini').Length",
				"destroy_command": "Set-Content -LiteralPath '" + dir + "/destroyed' -Value yes"}},
		},
		"data": map[string]any{
			"chk": map[string]any{"type": "rdp_check", "config": map[string]any{"host": host, "port": rdp.Port()}},
			"two": map[string]any{"type": "rdp_exec", "config": map[string]any{"connection": "${resource.win.connection}", "command": "echo 2", "shell": "cmd"}},
		},
		"outputs": map[string]any{"len": "${resource.svc.stdout}", "nla": "${resource.win.nla}", "pin": "${resource.win.rdp_cert_pin}",
			"chk": "${data.chk.cert_fingerprint}", "two": "${data.two.stdout}"},
	}
	rep := c.ok("plan_run", map[string]any{"name": "dc", "spec": spec, "action": "apply"})
	out, _ := rep["outputs"].(map[string]any)
	if rep["status"] != "ok" || strings.TrimSpace(out["len"].(string)) != "14" || out["nla"] != true ||
		out["pin"] != out["chk"] || strings.TrimSpace(out["two"].(string)) != "2" {
		t.Fatalf("apply: %v", rep)
	}
	// Both certificates are pinned; secrets never reach state.
	st := c.ok("state_get", map[string]any{"plan": "dc", "address": "resource.win"})["value"].(map[string]any)
	text, _ := c.call("state_get", map[string]any{"plan": "dc"})
	if !strings.HasPrefix(st["winrm_cert_pin"].(string), "sha256:") || !strings.HasPrefix(st["rdp_cert_pin"].(string), "sha256:") || strings.Contains(text, "s3cret") {
		t.Fatalf("state: %v", st)
	}
	if rep := c.ok("plan_run", map[string]any{"name": "dc", "action": "plan"}); strings.Contains(rep["summary"].(string), "create") || strings.Contains(rep["summary"].(string), "update") {
		t.Fatalf("re-plan: %v", rep["summary"])
	}

	// Agents reach Windows and SSH hosts the same way.
	srv := sshtest.Start(t)
	c.ok("secret_set", map[string]any{"name": "ssh/k", "value": srv.PrivateKey})
	c.ok("plan_run", map[string]any{"name": "lx", "action": "apply", "spec": map[string]any{"resources": map[string]any{
		"web": map[string]any{"type": "ssh_host", "config": map[string]any{"host": srv.Host, "port": srv.Port, "user": srv.User, "private_key_secret": "k"}}}}})
	hosts := c.ok("connection_list", struct{}{})["hosts"].([]any)
	kinds := map[string]string{}
	for _, h := range hosts {
		m := h.(map[string]any)
		kinds[m["ref"].(string)] = m["kind"].(string)
	}
	if kinds["dc/win"] != "windows" || kinds["lx/web"] != "ssh" {
		t.Fatalf("hosts: %v", hosts)
	}
	ex := c.ok("shell_exec", map[string]any{"host": "dc/win", "command": "Write-Output $env:GREETING; (Get-Location).Path; exit 4",
		"env": map[string]string{"GREETING": "hi"}, "dir": dir})
	if ex["exit_code"].(float64) != 4 || !strings.Contains(ex["stdout"].(string), "hi") || !strings.Contains(ex["stdout"].(string), filepath.Base(dir)) {
		t.Fatalf("exec: %v", ex)
	}
	// max_output_bytes is honoured on Windows hosts, past the 1 MiB default.
	big := c.ok("shell_exec", map[string]any{"host": "dc/win", "command": "[Console]::Out.Write('a' * 1500000)", "max_output_bytes": 2 << 20})
	if s, _ := big["stdout"].(string); len(s) < 1500000 || big["truncated"] == true {
		t.Fatalf("Windows output cut at %d bytes", len(s))
	}
	if _, isErr := c.call("shell_open", map[string]any{"host": "dc/win"}); !isErr {
		t.Fatal("persistent shell on a Windows host")
	}
	c.ok("file_write", map[string]any{"host": "dc/win", "path": dir + "/bin.dat", "content_base64": "AAEC/w=="})
	if r := c.ok("file_read", map[string]any{"host": "dc/win", "path": dir + "/bin.dat"}); r["content_base64"] != "AAEC/w==" {
		t.Fatalf("read: %v", r)
	}
	// Across kinds: Windows to Linux and back.
	c.ok("file_copy", map[string]any{"from_host": "dc/win", "from_path": dir + "/app.ini", "to_host": "lx/web", "to_path": dir + "/copied.ini"})
	c.ok("file_copy", map[string]any{"from_host": "lx/web", "from_path": dir + "/copied.ini", "to_host": "dc/win", "to_path": dir + "/back.ini"})
	if b, _ := os.ReadFile(filepath.Join(dir, "back.ini")); string(b) != "[app]\nport=80\n" {
		t.Fatalf("copy: %q", b)
	}
	hist, _ := c.call("state_history", map[string]any{"plan": "dc", "address": "resource.win"})
	for _, want := range []string{`"action":"exec"`, `"action":"read"`, `"action":"write"`} {
		if !strings.Contains(hist, want) {
			t.Fatalf("audit lacks %s: %s", want, hist)
		}
	}

	// Drift: a deleted file is put back.
	os.Remove(filepath.Join(dir, "app.ini"))
	rep = c.ok("plan_run", map[string]any{"name": "dc", "action": "apply"})
	if b, _ := os.ReadFile(filepath.Join(dir, "app.ini")); rep["status"] != "ok" || string(b) != "[app]\nport=80\n" {
		t.Fatalf("drift: %v %q", rep["summary"], b)
	}
	// A different certificate is refused.
	bad := map[string]any{}
	for k, v := range hostCfg {
		bad[k] = v
	}
	bad["winrm_cert_pin"] = "sha256:00"
	spec["resources"].(map[string]any)["win"] = map[string]any{"type": "rdp_host", "config": bad}
	if rep, _ := c.call("plan_run", map[string]any{"name": "dc", "spec": spec, "action": "apply"}); !strings.Contains(rep, "mismatch") {
		t.Fatalf("pin: %s", rep)
	}
	spec["resources"].(map[string]any)["win"] = map[string]any{"type": "rdp_host", "config": hostCfg}

	// Plain HTTP is refused when the provider validates the plan.
	h2 := map[string]any{"host": host, "user": "a", "password_secret": "admin_pw", "winrm_http": true}
	if v, _ := c.call("plan_run", map[string]any{"name": "plain", "action": "plan", "spec": map[string]any{"resources": map[string]any{"w": map[string]any{"type": "rdp_host", "config": h2}}}}); !strings.Contains(v, "plain HTTP") {
		t.Fatalf("http: %s", v)
	}

	// Destroy runs destroy_command and removes the file.
	rep = c.ok("plan_run", map[string]any{"name": "dc", "spec": spec, "action": "destroy"})
	if _, err := os.Stat(filepath.Join(dir, "app.ini")); rep["status"] != "ok" || err == nil {
		t.Fatalf("destroy: %v", rep)
	}
	if _, err := os.Stat(filepath.Join(dir, "destroyed")); err != nil {
		t.Fatal("destroy_command did not run")
	}
}
