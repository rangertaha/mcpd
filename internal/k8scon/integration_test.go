package k8scon

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// TestIntegration runs against a real cluster set up by scripts/k3s-test.sh
// (MCPD_K8S_KUBECONFIG). It is skipped otherwise and never runs in CI.
func TestIntegration(t *testing.T) {
	kc := os.Getenv("MCPD_K8S_KUBECONFIG")
	if kc == "" {
		t.Skip("set MCPD_K8S_KUBECONFIG (scripts/k3s-test.sh) to run")
	}
	ctx := context.Background()
	m := New(func(context.Context, string, string) (string, error) { return "", fmt.Errorf("no secrets") })
	defer m.Close()
	info, err := m.Check(ctx, Target{Kubeconfig: kc, Namespace: "mcpd-it"})
	if err != nil {
		t.Fatal(err)
	}
	tgt := Target{Kubeconfig: kc, Namespace: "mcpd-it", CertPin: info.CertPin}
	t.Logf("cluster %s, pin %s", info.Version, info.CertPin)

	pods, err := m.Pods(ctx, tgt, "", "app=echo")
	if err != nil || len(pods) != 1 || !pods[0].Ready {
		t.Fatalf("pods: %v %+v", err, pods)
	}
	ref, _ := ParsePodRef("deploy/echo", "", "")
	res, err := m.Run(ctx, tgt, ref, "echo hi; exit 3", nil, 30*time.Second)
	if err != nil || res.ExitCode != 3 || res.Stdout != "hi\n" {
		t.Fatalf("exec: %v %+v", err, res)
	}
	if err := m.WriteFile(ctx, tgt, ref, "/tmp/it", []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := m.ReadFile(ctx, tgt, ref, "/tmp/it", 0); err != nil || string(b) != "data" {
		t.Fatalf("file: %q %v", b, err)
	}

	// Port forward to the service by port name, then survive the pod going away.
	svc, _ := ParsePodRef("svc/echo", "", "")
	f, err := m.Forward(ctx, tgt, svc, []PortSpec{{Bind: "127.0.0.1", Local: 0, Remote: "web"}})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", f.Active[0].Local)
	ping := func() string {
		c, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			return err.Error()
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintln(c, "ping")
		line, _ := bufio.NewReader(c).ReadString('\n')
		return strings.TrimSpace(line)
	}
	if got := ping(); got != "pong" {
		t.Fatalf("forward: %q", got)
	}
	old := f.Pod()
	c, err := m.connect(ctx, tgt, false)
	if err != nil {
		t.Fatal(err)
	}
	ns, name, _ := strings.Cut(old, "/")
	if err := c.core.Delete().Namespace(ns).Resource("pods").Name(name).Do(ctx).Error(); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	deadline := time.Now().Add(180 * time.Second)
	for {
		if got := ping(); got == "pong" && f.Pod() != old {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("forward did not recover (pod was %s)", old)
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("forward recovered: %s -> %s", old, f.Pod())
}
