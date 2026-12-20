package k8scon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/rangertaha/mcpd/internal/k8scon/k8stest"
)

func secrets(m map[string]string) SecretFunc {
	return func(_ context.Context, _, name string) (string, error) {
		if v, ok := m[name]; ok {
			return v, nil
		}
		return "", errors.New("no secret " + name)
	}
}

func setup(t *testing.T) (*k8stest.Server, *Manager, Target) {
	t.Helper()
	s := k8stest.Start(t, "tok")
	m := New(secrets(map[string]string{"tok": "tok", "bad": "nope"}))
	return s, m, Target{Server: s.URL, TokenSecret: "tok", Namespace: "web"}
}

func TestValidateAndParse(t *testing.T) {
	for _, bad := range []Target{{}, {Kubeconfig: "k", Server: "https://x"}, {Server: "http://x", TokenSecret: "t"},
		{Server: "https://x"}, {Server: "https://x", ClientCertSecret: "c"}, {Kubeconfig: "k", CertPin: "md5:x"}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	for in, want := range map[string]PodRef{
		"web-0":        {Kind: "pod", Name: "web-0"},
		"pod/web-0":    {Kind: "pod", Name: "web-0"},
		"svc/api":      {Kind: "svc", Name: "api"},
		"service/api":  {Kind: "svc", Name: "api"},
		"deploy/api":   {Kind: "deploy", Name: "api"},
		"deployment/x": {Kind: "deploy", Name: "x"},
	} {
		got, err := ParsePodRef(in, "", "")
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"job/x", "pod/", "pod/a/b"} {
		if _, err := ParsePodRef(bad, "", ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for in, want := range map[string]PortSpec{
		"8080:80":           {Bind: "127.0.0.1", Local: 8080, Remote: "80"},
		"0:http":            {Bind: "127.0.0.1", Local: 0, Remote: "http"},
		"0.0.0.0:5432:5432": {Bind: "0.0.0.0", Local: 5432, Remote: "5432"},
	} {
		got, err := ParsePort(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"80", "x:80", "80:", "a:b:c:d"} {
		if _, err := ParsePort(bad); err == nil {
			t.Errorf("port %q accepted", bad)
		}
	}
}

func TestPinning(t *testing.T) {
	s, m, tgt := setup(t)
	ctx := context.Background()
	if _, err := m.Pods(ctx, tgt, "", ""); err == nil || !strings.Contains(err.Error(), "no pinned certificate") {
		t.Fatalf("unpinned: %v", err)
	}
	info, err := m.Check(ctx, tgt)
	if err != nil || info.Version != "v1.33.0-fake" || info.CertPin != Fingerprint(s.Cert().Raw) || info.Namespace != "web" {
		t.Fatalf("check: %v %+v", err, info)
	}
	tgt.CertPin = info.CertPin
	if _, err := m.Pods(ctx, tgt, "", ""); err != nil {
		t.Fatal(err)
	}
	// Another server at the same name: refused.
	other := k8stest.Start(t, "tok")
	bad := tgt
	bad.Server = other.URL
	if _, err := m.Pods(ctx, bad, "", ""); err == nil || !strings.Contains(err.Error(), "is pinned") {
		t.Fatalf("pin mismatch: %v", err)
	}
	// insecure skips the pin.
	ins := Target{Server: other.URL, TokenSecret: "tok", Insecure: true}
	if _, err := m.Pods(ctx, ins, "", ""); err != nil {
		t.Fatalf("insecure: %v", err)
	}
	// Wrong token.
	wrong := tgt
	wrong.TokenSecret = "bad"
	if _, err := m.Pods(ctx, wrong, "", ""); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("token: %v", err)
	}
	if !m.Disconnect(tgt) || m.Disconnect(tgt) {
		t.Fatal("disconnect")
	}
}

func kubeconfig(t *testing.T, server, user string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	cfg := `apiVersion: v1
kind: Config
current-context: c
contexts:
- name: c
  context: {cluster: k, user: u, namespace: shop}
- name: tok
  context: {cluster: k, user: t}
clusters:
- name: k
  cluster: {server: ` + server + `, insecure-skip-tls-verify: true}
users:
- name: u
  user:
` + user + `
- name: t
  user: {token: tok}
`
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestKubeconfig(t *testing.T) {
	s, m, _ := setup(t)
	ctx := context.Background()
	exec := "    exec: {apiVersion: client.authentication.k8s.io/v1, command: /bin/false, interactiveMode: Never}"
	k := kubeconfig(t, s.URL, exec)
	if _, err := m.Check(ctx, Target{Kubeconfig: k}); err == nil || !strings.Contains(err.Error(), "allow_exec_plugin") {
		t.Fatalf("exec plugin: %v", err)
	}
	info, err := m.Check(ctx, Target{Kubeconfig: k, Context: "tok"})
	if err != nil || info.Namespace != "default" {
		t.Fatalf("token context: %v %+v", err, info)
	}
	if _, err := m.Check(ctx, Target{Kubeconfig: k, Context: "nope"}); err == nil {
		t.Fatal("missing context")
	}
	if _, err := m.Check(ctx, Target{Kubeconfig: filepath.Join(t.TempDir(), "none")}); err == nil {
		t.Fatal("missing file")
	}
	// Pinned through a kubeconfig: insecure-skip-tls-verify no longer applies.
	tgt := Target{Kubeconfig: k, Context: "tok", CertPin: info.CertPin}
	if _, err := m.Pods(ctx, tgt, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestResolveExecFiles(t *testing.T) {
	s, m, tgt := setup(t)
	ctx := context.Background()
	info, err := m.Check(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	tgt.CertPin = info.CertPin
	s.AddPod("web", "api-1", map[string]string{"app": "api"}, false)
	s.AddPod("web", "api-2", map[string]string{"app": "api"}, true, corev1.Container{Name: "app", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}}, corev1.Container{Name: "side"})
	s.AddPod("other", "db-0", nil, true)
	s.AddService(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "api"}, Spec: corev1.ServiceSpec{
		Selector: map[string]string{"app": "api"}, Ports: []corev1.ServicePort{{Name: "web", Port: 80, TargetPort: intstr.FromString("http")}}}})
	s.AddDeployment(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "api"}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}}})

	pods, err := m.Pods(ctx, tgt, "", "")
	if err != nil || len(pods) != 2 || pods[0].Name != "api-1" || pods[0].Ready || !pods[1].Ready {
		t.Fatalf("pods: %v %+v", err, pods)
	}
	if all, _ := m.Pods(ctx, tgt, "*", ""); len(all) != 3 {
		t.Fatalf("all namespaces: %+v", all)
	}
	if sel, _ := m.Pods(ctx, tgt, "web", "app=api"); len(sel) != 2 {
		t.Fatalf("selector: %+v", sel)
	}

	c, _ := m.connect(ctx, tgt, false)
	for _, ref := range []string{"svc/api", "deploy/api"} {
		r, _ := ParsePodRef(ref, "", "")
		res, err := c.resolve(ctx, r)
		if err != nil || res.pod.Name != "api-2" || res.container != "app" {
			t.Fatalf("%s: %v", ref, err)
		}
		if p, err := res.remotePort(map[string]string{"svc/api": "web", "deploy/api": "http"}[ref]); err != nil || p != 8080 {
			t.Fatalf("%s port: %d %v", ref, p, err)
		}
	}
	for ref, want := range map[string]string{"svc/none": "not found", "pod/api-1x": "not found", "deploy/none": "not found"} {
		r, _ := ParsePodRef(ref, "", "")
		if _, err := c.resolve(ctx, r); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	s.AddPod("web", "api-2", map[string]string{"app": "api"}, false)
	if r, _ := ParsePodRef("svc/api", "", ""); true {
		if _, err := c.resolve(ctx, r); err == nil || !strings.Contains(err.Error(), "no ready pod") {
			t.Fatalf("no ready: %v", err)
		}
	}
	s.AddPod("web", "api-2", map[string]string{"app": "api"}, true, corev1.Container{Name: "app"}, corev1.Container{Name: "side"})
	if r, _ := ParsePodRef("pod/api-2", "", "nope"); true {
		if _, err := c.resolve(ctx, r); err == nil || !strings.Contains(err.Error(), "no container") {
			t.Fatalf("container: %v", err)
		}
	}

	// Exec: output, exit status, the chosen container.
	ref, _ := ParsePodRef("svc/api", "", "side")
	res, err := m.Run(ctx, tgt, ref, "echo out; echo err >&2; exit 3", nil, 10*time.Second)
	if err != nil || res.ExitCode != 3 || res.Stdout != "out\n" || res.Stderr != "err\n" || res.Pod != "web/api-2" || res.Container != "side" {
		t.Fatalf("run: %v %+v", err, res)
	}
	res, err = m.Run(ctx, tgt, ref, "cat", strings.NewReader("from stdin"), 10*time.Second)
	if err != nil || res.Stdout != "from stdin" || res.ExitCode != 0 {
		t.Fatalf("stdin: %v %+v", err, res)
	}

	// Files.
	dir := t.TempDir()
	f := filepath.Join(dir, "it's.txt")
	pod, _ := ParsePodRef("api-2", "", "")
	if err := m.WriteFile(ctx, tgt, pod, f, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := m.ReadFile(ctx, tgt, pod, f, 0); err != nil || string(b) != "hello" {
		t.Fatalf("read: %q %v", b, err)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	// The temp file is private from creation and never written through a
	// file already at its name; nothing is left behind.
	wexecs := s.ExecLog()
	if last := strings.Join(wexecs[len(wexecs)-2], " "); !strings.Contains(last, "umask 077") || !strings.Contains(last, "set -eC") || !strings.Contains(last, "trap") {
		t.Fatalf("write script: %s", last)
	}
	// A directory, or a link to one, is not written into.
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o755)
	os.Symlink(sub, filepath.Join(dir, "link"))
	for _, target := range []string{sub, filepath.Join(dir, "link")} {
		if err := m.WriteFile(ctx, tgt, pod, target, []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("write onto %s: %v", target, err)
		}
	}
	if e, _ := os.ReadDir(sub); len(e) != 0 {
		t.Fatalf("written into the directory: %v", e)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.mcpd-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	if _, err := m.ReadFile(ctx, tgt, pod, f, 2); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("limit: %v", err)
	}
	// A huge limit is capped: an endless file fails at MaxFile instead of
	// filling memory.
	start := time.Now()
	if _, err := m.ReadFile(ctx, tgt, pod, "/dev/zero", 8<<30); err == nil || !strings.Contains(err.Error(), "larger") || time.Since(start) > 30*time.Second {
		t.Fatalf("uncapped read: %v after %s", err, time.Since(start))
	}
	if _, err := m.ReadFile(ctx, tgt, pod, filepath.Join(dir, "none"), 0); err == nil {
		t.Fatal("missing file")
	}

	// A terminal session: resize reaches the server.
	resize := make(chan Size, 1)
	var out bytes.Buffer
	pr, pw := io.Pipe()
	done := make(chan int)
	go func() {
		code, _ := m.Exec(ctx, tgt, pod, ExecRequest{Command: []string{"/bin/sh"}, Stdin: pr, Stdout: &out, TTY: true, Size: Size{Cols: 120, Rows: 40}, Resize: resize})
		done <- code
	}()
	resize <- Size{Cols: 100, Rows: 30}
	// Sizes are sent asynchronously: end the session only once the server
	// has both, or a quick exit can close the stream before they go out.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r := strings.Join(s.ResizeLog(), " "); strings.Contains(r, "120") && strings.Contains(r, "100") {
			break
		}
	}
	pw.Write([]byte("echo tty; exit 5\n"))
	select {
	case code := <-done:
		if code != 5 || !strings.Contains(out.String(), "tty") {
			t.Fatalf("tty: %d %q", code, out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("tty session hung")
	}
	if r := s.ResizeLog(); len(r) == 0 || !strings.Contains(strings.Join(r, " "), "120") || !strings.Contains(strings.Join(r, " "), "100") {
		t.Fatalf("resize: %v", r)
	}
	execs := s.ExecLog()
	if last := execs[len(execs)-1]; last[0] != "api-2" || last[2] != "/bin/sh" {
		t.Fatalf("execs: %v", last)
	}
	// The default command is a login shell, bash if present.
	if code, err := m.Exec(ctx, tgt, pod, ExecRequest{Stdin: strings.NewReader("exit 0\n"), Stdout: io.Discard}); err != nil || code != 0 {
		t.Fatalf("default shell: %d %v", code, err)
	}
	execs = s.ExecLog()
	if last := execs[len(execs)-1]; !strings.Contains(strings.Join(last, " "), "bash") {
		t.Fatalf("default shell: %v", last)
	}
}

// A server that refuses WebSocket exec gets a SPDY attempt next.
func TestExecFallsBackToSPDY(t *testing.T) {
	s, m, tgt := setup(t)
	ctx := context.Background()
	info, err := m.Check(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	tgt.CertPin = info.CertPin
	s.AddPod("web", "p", nil, true)
	s.SetNoWebSocket(true)
	ref, _ := ParsePodRef("p", "", "")
	if _, err := m.Run(ctx, tgt, ref, "true", nil, 10*time.Second); err == nil {
		t.Fatal("the fake has no SPDY; exec should fail")
	}
	ups := strings.ToLower(strings.Join(s.UpgradeLog(), " "))
	if !strings.Contains(ups, "websocket") || !strings.Contains(ups, "spdy") {
		t.Fatalf("no SPDY fallback: %v", s.UpgradeLog())
	}
}

// A cached client is never reused across different trust settings.
func TestCacheKeyCoversTrust(t *testing.T) {
	base := Target{Server: "https://k", TokenSecret: "t", CertPin: "sha256:aa"}
	variants := []func(*Target){
		func(t *Target) { t.Insecure = true },
		func(t *Target) { t.AllowExecPlugin = true },
		func(t *Target) { t.Namespace = "other" },
		func(t *Target) { t.CACertSecret = "ca" },
		func(t *Target) { t.ClientKeySecret = "k" },
		func(t *Target) { t.CertPin = "" },
		func(t *Target) { t.Timeout = time.Second },
	}
	for i, f := range variants {
		v := base
		f(&v)
		if v.Key() == base.Key() {
			t.Errorf("variant %d shares the cache key", i)
		}
	}
	// The trust bypass itself: an insecure client must not serve a pinned target.
	s, m, tgt := setup(t)
	other := k8stest.Start(t, "tok")
	ctx := context.Background()
	ins := Target{Server: other.URL, TokenSecret: "tok", Insecure: true}
	if _, err := m.Pods(ctx, ins, "", ""); err != nil {
		t.Fatal(err)
	}
	pinned := ins
	pinned.Insecure, pinned.CertPin = false, Fingerprint(s.Cert().Raw)
	if _, err := m.Pods(ctx, pinned, "", ""); err == nil || !strings.Contains(err.Error(), "is pinned") {
		t.Fatalf("pinned target reused an insecure client: %v", err)
	}
	_ = tgt
}

// Failed calls are reported as failed (the convention every connection
// manager shares, so the app wires them to one metric), named k8s_*.
func TestObserveFailures(t *testing.T) {
	m := New(func(context.Context, string, string) (string, error) { return "tok", nil })
	type obs struct {
		op     string
		failed bool
	}
	var got []obs
	m.Observe = func(op string, _ time.Duration, failed bool) { got = append(got, obs{op, failed}) }
	if _, err := m.Check(context.Background(), Target{Server: "https://127.0.0.1:1", TokenSecret: "t", Insecure: true, Timeout: time.Second}); err == nil {
		t.Fatal("check of a closed port succeeded")
	}
	if len(got) == 0 || !got[len(got)-1].failed || got[len(got)-1].op != "k8s_check" {
		t.Fatalf("observed %+v", got)
	}
}

// Reading an endless file stops at the limit instead of streaming forever.
func TestReadFileEndless(t *testing.T) {
	s, m, tgt := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	info, err := m.Check(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	tgt.CertPin = info.CertPin
	s.AddPod("web", "api-2", nil, true, corev1.Container{Name: "app"})
	pod, _ := ParsePodRef("api-2", "", "")
	if _, err := m.ReadFile(ctx, tgt, pod, "/dev/zero", 1000); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("endless file: %v", err)
	}
}

// A refused token drops the cached client, so a rotated secret is used
// on the next call; cached clients also expire.
func TestRotatedTokenPickedUp(t *testing.T) {
	s := k8stest.Start(t, "tok")
	var mu sync.Mutex
	val := "old"
	m := New(func(context.Context, string, string) (string, error) { mu.Lock(); defer mu.Unlock(); return val, nil })
	ctx := context.Background()
	tgt := Target{Server: s.URL, TokenSecret: "t", Namespace: "web", CertPin: Fingerprint(s.Cert().Raw)}
	if _, err := m.Pods(ctx, tgt, "", ""); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("old token: %v", err)
	}
	mu.Lock()
	val = "tok"
	mu.Unlock()
	if _, err := m.Pods(ctx, tgt, "", ""); err != nil {
		t.Fatalf("rotated token not used: %v", err)
	}
	// Expiry: a client older than the TTL is rebuilt.
	old := clientTTL
	clientTTL = 0
	defer func() { clientTTL = old }()
	mu.Lock()
	val = "old"
	mu.Unlock()
	if _, err := m.Pods(ctx, tgt, "", ""); err == nil {
		t.Fatal("expired client still used the old token")
	}
}

// A forward refused for its credentials drops the cached client, so the
// next attempt reads the secrets again.
func TestForwardUnauthorizedEvicts(t *testing.T) {
	s := k8stest.Start(t, "tok")
	m := New(secrets(map[string]string{"t": "old"}))
	tgt := Target{Server: s.URL, TokenSecret: "t", Namespace: "web", CertPin: Fingerprint(s.Cert().Raw)}
	pod, _ := ParsePodRef("api-2", "", "")
	if _, err := m.Forward(context.Background(), tgt, pod, []PortSpec{{Bind: "127.0.0.1", Remote: "80"}}); err == nil || !unauthorized(err) {
		t.Fatalf("forward with a bad token: %v", err)
	}
	m.mu.Lock()
	_, cached := m.conns[tgt.Key()]
	m.mu.Unlock()
	if cached {
		t.Fatal("client with refused credentials still cached")
	}
}
