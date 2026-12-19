package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/k8scon/k8stest"
)

func TestAgentKubernetes(t *testing.T) {
	c, a := start(t)
	k := k8stest.Start(t, "tok-value")
	k.AddPod("web", "api-0", map[string]string{"app": "api"}, true)
	k.AddPod("web", "api-1", map[string]string{"app": "api"}, false)
	c.ok("secret_set", map[string]any{"name": "k8s/tok", "value": "tok-value"})
	c.ok("resource_create", map[string]any{"provider": "k8s", "type": "cluster", "name": "prod",
		"attributes": map[string]any{"server": k.URL, "token_secret": "tok", "namespace": "web"}})

	hosts := c.ok("connection_list", map[string]any{})
	if !strings.Contains(toJSON(hosts), `"kubernetes"`) {
		t.Fatalf("connection_list: %v", hosts)
	}
	ref := "p.k8s.k8s_cluster.prod/prod"
	pods := c.ok("pod_list", map[string]any{"host": ref})
	if n := len(pods["pods"].([]any)); n != 2 {
		t.Fatalf("pod_list: %v", pods)
	}
	if res, isErr := c.call("shell_exec", map[string]any{"host": ref, "command": "true"}); !isErr || !strings.Contains(res, "give pod") {
		t.Fatalf("no pod: %s", res)
	}
	res := c.ok("shell_exec", map[string]any{"host": ref, "pod": "api-0", "command": "echo $X; pwd; exit 2", "env": map[string]any{"X": "it's"}, "dir": "/"})
	if res["exit_code"].(float64) != 2 || res["stdout"] != "it's\n/\n" {
		t.Fatalf("exec: %v", res)
	}
	// A namespace in the pod name; svc and deploy pick a ready pod (the fake has no service, so this fails clearly).
	// max_output_bytes is honoured on pods, past the 1 MiB default.
	big := c.ok("shell_exec", map[string]any{"host": ref, "pod": "api-0", "command": "head -c 1500000 /dev/zero | tr '\\0' a", "max_output_bytes": 2 << 20})
	if s, _ := big["stdout"].(string); len(s) != 1500000 || big["truncated"] == true {
		t.Fatalf("pod output cut at %d bytes", len(s))
	}
	if res := c.ok("shell_exec", map[string]any{"host": ref, "pod": "web/api-0", "command": "echo ok"}); res["stdout"] != "ok\n" {
		t.Fatalf("ns/pod: %v", res)
	}
	if res, isErr := c.call("shell_exec", map[string]any{"host": ref, "pod": "svc/none", "command": "true"}); !isErr || !strings.Contains(res, "not found") {
		t.Fatalf("missing svc: %s", res)
	}

	dir := t.TempDir()
	f := filepath.Join(dir, "conf")
	c.ok("file_write", map[string]any{"host": ref, "pod": "api-0", "path": f, "content": "hello", "mode": "0600"})
	if b, _ := os.ReadFile(f); string(b) != "hello" {
		t.Fatalf("write: %q", b)
	}
	if r := c.ok("file_read", map[string]any{"host": ref, "pod": "api-0", "path": f}); r["content"] != "hello" {
		t.Fatalf("read: %v", r)
	}
	g := filepath.Join(dir, "copy")
	c.ok("file_copy", map[string]any{"from_host": ref, "from_pod": "api-0", "from_path": f, "to_host": ref, "to_pod": "web/api-0", "to_path": g})
	if b, _ := os.ReadFile(g); string(b) != "hello" {
		t.Fatalf("copy: %q", b)
	}
	if res, isErr := c.call("shell_open", map[string]any{"host": ref}); !isErr || !strings.Contains(res, "SSH only") {
		t.Fatalf("shell_open on a cluster: %s", res)
	}

	// Read-only: listing pods and reading files stay allowed; exec and writes don't.
	a.Config.ReadOnly = true
	ro := startWith(t, a)
	ro.ok("pod_list", map[string]any{"host": ref})
	ro.ok("file_read", map[string]any{"host": ref, "pod": "api-0", "path": f})
	for tool, in := range map[string]map[string]any{
		"shell_exec": {"host": ref, "pod": "api-0", "command": "true"},
		"file_write": {"host": ref, "pod": "api-0", "path": f, "content": "x"},
	} {
		if res, isErr := ro.call(tool, in); !isErr || !strings.Contains(res, "read-only") {
			t.Fatalf("read-only %s: %s", tool, res)
		}
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
