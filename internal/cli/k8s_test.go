package cli

import (
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/k8scon/k8stest"
)

func TestKubernetesCLI(t *testing.T) {
	e := newEnv(t)
	k := k8stest.Start(t, "tok-value")
	k.AddPod("web", "api-0", map[string]string{"app": "api"}, true)
	e.ok("tok-value\n", "s", "set", "k8s/tok")
	e.ok("", "p", "k8s", "cluster", "create", "--ref", "prod", "--server", k.URL, "--token-secret", "tok", "--namespace", "web")

	out := e.ok("", "p", "k8s", "cluster", "get", "--ref", "prod")
	if !strings.Contains(out, "sha256:") || !strings.Contains(out, "v1.33.0-fake") {
		t.Fatalf("pin and version recorded: %s", out)
	}
	if out := e.ok("", "c", "list"); !strings.Contains(out, "prod") || !strings.Contains(out, "kubernetes") {
		t.Fatalf("list: %s", out)
	}
	if _, errs, code := e.run("", "c", "prod", "-c", "true"); code == 0 || !strings.Contains(errs, "--pod") {
		t.Fatalf("no pod: %s", errs)
	}
	out, _, code := e.run("", "c", "prod", "--pod", "api-0", "-c", "echo in-pod; exit 4")
	if code != 4 || out != "in-pod\n" {
		t.Fatalf("pod command: %d %q", code, out)
	}
	if out := e.ok("echo from-stdin\nexit\n", "c", "prod", "--pod", "api-0"); !strings.Contains(out, "from-stdin") {
		t.Fatalf("pod shell: %q", out)
	}
	if _, errs, code := e.run("", "c", "prod", "--pod", "api-0", "--connector", "ssh", "-c", "true"); code == 0 || !strings.Contains(errs, "not ssh") {
		t.Fatalf("connector: %s", errs)
	}
	// Forward sets for clusters are validated and saved with their target.
	if _, errs, code := e.run("", "f", "prod", "8080:80"); code == 0 || !strings.Contains(errs, "pod/NAME") {
		t.Fatalf("forward without pod: %s", errs)
	}
	if _, errs, code := e.run("", "f", "prod", "job/x", "8080:80"); code == 0 || !strings.Contains(errs, "job") {
		t.Fatalf("bad kind: %s", errs)
	}
	if out := e.ok("", "p", "k8s", "cluster", "connect", "--help"); !strings.Contains(out, "--pod") {
		t.Fatalf("connect verb: %s", out)
	}
	if out := e.ok("", "state", "history", "p.k8s.k8s_cluster.prod"); !strings.Contains(out, "connect") {
		t.Fatalf("audit: %s", out)
	}
}
