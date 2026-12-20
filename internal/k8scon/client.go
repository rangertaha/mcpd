package k8scon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// SecretFunc returns a secret's value, for a cluster whose target author
// labels (Target.Author).
type SecretFunc func(ctx context.Context, author, name string) (string, error)

// Manager reaches clusters. Its clients are cheap and cached per target.
type Manager struct {
	secret SecretFunc
	mu     sync.Mutex
	conns  map[string]*cluster
	// Observe, if set, is told how long each operation took and whether
	// it failed. Operations are named k8s_*.
	Observe func(op string, d time.Duration, failed bool)
	// Probe dials the API server to read its certificate; tests replace it.
	Probe func(ctx context.Context, addr, serverName string) ([]*x509.Certificate, error)
}

type cluster struct {
	cfg       *rest.Config // pinned; for exec and port forwards
	core      *rest.RESTClient
	apps      *rest.RESTClient
	params    runtime.ParameterCodec
	namespace string
	pin       string
	made      time.Time
}

var scheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	return s
}()

// New returns a manager.
func New(secret SecretFunc) *Manager {
	return &Manager{secret: secret, conns: map[string]*cluster{}, Probe: probeTLS}
}

func (m *Manager) observe(op string, t Target, start time.Time, err error) {
	if m.Observe != nil {
		m.Observe("k8s_"+op, time.Since(start), err != nil)
	}
	if unauthorized(err) {
		// The credentials may have been rotated: build the client anew
		// next time, from the current secrets.
		m.Disconnect(t)
	}
}

// unauthorized reports whether the API server refused the credentials.
func unauthorized(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsUnauthorized(err) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "Unauthorized") // exec and port-forward upgrades
}

// clientTTL bounds how long a cached client is used, so credentials read
// from secrets are read again even when nothing failed.
var clientTTL = 10 * time.Minute

func probeTLS(ctx context.Context, addr, serverName string) ([]*x509.Certificate, error) {
	d := &tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, ServerName: serverName}} //nolint:gosec // mcpd:pinned: the certificate is checked against the pin by the caller
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.(*tls.Conn).ConnectionState().PeerCertificates, nil
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// base builds the unpinned client config and the default namespace.
func (m *Manager) base(ctx context.Context, t Target) (*rest.Config, string, error) {
	if t.Server != "" {
		cfg := &rest.Config{Host: t.Server}
		get := func(name string) ([]byte, error) {
			if name == "" {
				return nil, nil
			}
			v, err := m.secret(ctx, t.Author, name)
			return []byte(v), err
		}
		var err error
		if cfg.BearerToken, err = func() (string, error) { b, err := get(t.TokenSecret); return strings.TrimSpace(string(b)), err }(); err != nil {
			return nil, "", fmt.Errorf("token: %w", err)
		}
		if cfg.CertData, err = get(t.ClientCertSecret); err != nil {
			return nil, "", fmt.Errorf("client certificate: %w", err)
		}
		if cfg.KeyData, err = get(t.ClientKeySecret); err != nil {
			return nil, "", fmt.Errorf("client key: %w", err)
		}
		if cfg.CAData, err = get(t.CACertSecret); err != nil {
			return nil, "", fmt.Errorf("CA certificate: %w", err)
		}
		ns := t.Namespace
		if ns == "" {
			ns = "default"
		}
		return cfg, ns, nil
	}
	raw, err := clientcmd.LoadFromFile(expand(t.Kubeconfig))
	if err != nil {
		return nil, "", fmt.Errorf("kubeconfig: %w", err)
	}
	ctxName := t.Context
	if ctxName == "" {
		ctxName = raw.CurrentContext
	}
	kctx, ok := raw.Contexts[ctxName]
	if !ok {
		return nil, "", fmt.Errorf("kubeconfig %s has no context %q", t.Kubeconfig, ctxName)
	}
	if ai := raw.AuthInfos[kctx.AuthInfo]; ai != nil && !t.AllowExecPlugin {
		if ai.Exec != nil {
			return nil, "", fmt.Errorf("kubeconfig user %s gets credentials by running %q; set allow_exec_plugin to allow that", kctx.AuthInfo, ai.Exec.Command)
		}
		if ai.AuthProvider != nil {
			return nil, "", fmt.Errorf("kubeconfig user %s uses the %s auth provider, which runs other code; set allow_exec_plugin to allow that", kctx.AuthInfo, ai.AuthProvider.Name)
		}
	}
	cc := clientcmd.NewNonInteractiveClientConfig(*raw, ctxName, &clientcmd.ConfigOverrides{}, nil)
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("kubeconfig: %w", err)
	}
	ns := t.Namespace
	if ns == "" {
		if ns, _, err = cc.Namespace(); err != nil || ns == "" {
			ns = "default"
		}
	}
	return cfg, ns, nil
}

// pinConfig checks the API server certificate against the pin (or pins
// it, with tofu) and makes cfg trust only that certificate.
func (m *Manager) pinConfig(ctx context.Context, t Target, cfg *rest.Config, tofu bool) (string, error) {
	u, err := url.Parse(cfg.Host)
	if err != nil || u.Scheme != "https" {
		return "", fmt.Errorf("API server %q: want an https:// URL", cfg.Host)
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "443")
	}
	serverName := cfg.TLSClientConfig.ServerName
	if serverName == "" {
		serverName = u.Hostname()
	}
	pctx, cancel := context.WithTimeout(ctx, t.timeout())
	defer cancel()
	chain, err := m.Probe(pctx, addr, serverName)
	if err != nil {
		return "", fmt.Errorf("reach %s: %w", cfg.Host, err)
	}
	if len(chain) == 0 {
		return "", fmt.Errorf("%s sent no certificate", cfg.Host)
	}
	leaf := chain[0]
	fp := Fingerprint(leaf.Raw)
	// A configured CA must still vouch for the server.
	ca := cfg.CAData
	if len(ca) == 0 && cfg.CAFile != "" {
		if ca, err = os.ReadFile(cfg.CAFile); err != nil {
			return "", fmt.Errorf("CA file: %w", err)
		}
	}
	if len(ca) > 0 && !cfg.Insecure {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return "", errors.New("CA certificate: no PEM certificates")
		}
		inter := x509.NewCertPool()
		for _, c := range chain[1:] {
			inter.AddCert(c)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, DNSName: serverName}); err != nil && !t.Insecure {
			return "", fmt.Errorf("%s: certificate not signed by the configured CA: %w", cfg.Host, err)
		}
	}
	switch {
	case t.CertPin != "" && t.CertPin != fp:
		return "", fmt.Errorf("%s presented certificate %s, but %s is pinned: refusing (if the cluster's certificate really changed, clear cert_pin to pin the new one)", cfg.Host, fp, t.CertPin)
	case t.CertPin == "" && !tofu && !t.Insecure:
		return "", fmt.Errorf("%s has no pinned certificate; create or refresh its k8s_cluster resource to pin it", cfg.Host)
	case t.CertPin == "" && t.Insecure && !tofu:
		if len(ca) == 0 {
			cfg.Insecure = true
		}
		return fp, nil
	}
	// Trust exactly this certificate from now on.
	cfg.CAData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})
	cfg.CAFile, cfg.Insecure = "", false
	if cfg.TLSClientConfig.ServerName == "" && net.ParseIP(u.Hostname()) == nil {
		cfg.TLSClientConfig.ServerName = u.Hostname()
	}
	return fp, nil
}

func (m *Manager) connect(ctx context.Context, t Target, tofu bool) (*cluster, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	key := t.Key()
	if !tofu {
		m.mu.Lock()
		c := m.conns[key]
		if c != nil && time.Since(c.made) > clientTTL {
			c.close()
			delete(m.conns, key)
			c = nil
		}
		m.mu.Unlock()
		if c != nil {
			return c, nil
		}
	}
	cfg, ns, err := m.base(ctx, t)
	if err != nil {
		return nil, err
	}
	pin, err := m.pinConfig(ctx, t, cfg, tofu)
	if err != nil {
		return nil, err
	}
	codecs := serializer.NewCodecFactory(scheme)
	mk := func(path, group, version string) (*rest.RESTClient, error) {
		c := rest.CopyConfig(cfg)
		c.APIPath = path
		c.GroupVersion = &schema.GroupVersion{Group: group, Version: version}
		c.NegotiatedSerializer = codecs.WithoutConversion()
		if c.UserAgent == "" {
			c.UserAgent = "mcpd"
		}
		return rest.RESTClientFor(c)
	}
	core, err := mk("/api", "", "v1")
	if err != nil {
		return nil, err
	}
	apps, err := mk("/apis", "apps", "v1")
	if err != nil {
		return nil, err
	}
	c := &cluster{cfg: cfg, core: core, apps: apps, params: runtime.NewParameterCodec(scheme), namespace: ns, pin: pin, made: time.Now()}
	if !tofu || t.CertPin == "" {
		m.mu.Lock()
		if t.CertPin != "" || t.Insecure {
			m.conns[key] = c
		}
		m.mu.Unlock()
	}
	return c, nil
}

// Info is what Check learns about a cluster.
type Info struct {
	CertPin   string `json:"cert_pin"`
	Version   string `json:"version"`
	Namespace string `json:"namespace"`
}

// Check connects, pinning the API server certificate on first contact,
// and reads the server version.
func (m *Manager) Check(ctx context.Context, t Target) (_ *Info, err error) {
	defer func(start time.Time) { m.observe("check", t, start, err) }(time.Now())
	c, err := m.connect(ctx, t, true)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, t.timeout())
	defer cancel()
	body, err := c.core.Get().AbsPath("/version").DoRaw(rctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t, err)
	}
	var v struct {
		GitVersion string `json:"gitVersion"`
	}
	_ = json.Unmarshal(body, &v)
	return &Info{CertPin: c.pin, Version: v.GitVersion, Namespace: c.namespace}, nil
}

func (c *cluster) close() {
	for _, r := range []*rest.RESTClient{c.core, c.apps} {
		if r != nil && r.Client != nil {
			r.Client.CloseIdleConnections()
		}
	}
}

// Disconnect forgets a cluster's cached client and closes its idle
// connections.
func (m *Manager) Disconnect(t Target) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conns[t.Key()]
	if ok {
		c.close()
	}
	delete(m.conns, t.Key())
	return ok
}

// Close forgets every cluster.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, c := range m.conns {
		c.close()
		delete(m.conns, k)
	}
}

// List returns the keys of cached clusters.
func (m *Manager) List() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.conns))
	for k := range m.conns {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PodInfo summarizes a pod.
type PodInfo struct {
	Namespace  string   `json:"namespace"`
	Name       string   `json:"name"`
	Phase      string   `json:"phase"`
	Ready      bool     `json:"ready"`
	Containers []string `json:"containers"`
	Node       string   `json:"node,omitempty"`
	IP         string   `json:"ip,omitempty"`
}

func ready(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func info(p *corev1.Pod) PodInfo {
	pi := PodInfo{Namespace: p.Namespace, Name: p.Name, Phase: string(p.Status.Phase), Ready: ready(p), Node: p.Spec.NodeName, IP: p.Status.PodIP}
	for _, c := range p.Spec.Containers {
		pi.Containers = append(pi.Containers, c.Name)
	}
	return pi
}

func (c *cluster) ns(n string) string {
	if n != "" {
		return n
	}
	return c.namespace
}

func (c *cluster) listPods(ctx context.Context, ns, selector string) ([]corev1.Pod, error) {
	var l corev1.PodList
	req := c.core.Get().Resource("pods")
	if ns != "*" {
		req = req.Namespace(ns)
	}
	if selector != "" {
		req = req.Param("labelSelector", selector)
	}
	if err := req.Do(ctx).Into(&l); err != nil {
		return nil, err
	}
	sort.Slice(l.Items, func(i, j int) bool {
		if l.Items[i].Namespace != l.Items[j].Namespace {
			return l.Items[i].Namespace < l.Items[j].Namespace
		}
		return l.Items[i].Name < l.Items[j].Name
	})
	return l.Items, nil
}

// Pods lists pods in a namespace ("*" for all), optionally by label
// selector.
func (m *Manager) Pods(ctx context.Context, t Target, namespace, selector string) (_ []PodInfo, err error) {
	defer func(start time.Time) { m.observe("pods", t, start, err) }(time.Now())
	c, err := m.connect(ctx, t, false)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, t.timeout())
	defer cancel()
	pods, err := c.listPods(rctx, c.ns(namespace), selector)
	if err != nil {
		return nil, err
	}
	out := make([]PodInfo, len(pods))
	for i := range pods {
		out[i] = info(&pods[i])
	}
	return out, nil
}

// resolved is a pod a reference points at.
type resolved struct {
	pod       *corev1.Pod
	container string
	svc       *corev1.Service
}

// resolve finds the pod a reference names: the pod itself, or the first
// ready pod (by name) a service or deployment selects.
func (c *cluster) resolve(ctx context.Context, ref PodRef) (*resolved, error) {
	ns := c.ns(ref.Namespace)
	out := &resolved{}
	var selector labels.Selector
	switch ref.Kind {
	case "pod":
		var p corev1.Pod
		if err := c.core.Get().Namespace(ns).Resource("pods").Name(ref.Name).Do(ctx).Into(&p); err != nil {
			return nil, fmt.Errorf("pod %s/%s: %w", ns, ref.Name, err)
		}
		if p.Status.Phase != corev1.PodRunning {
			return nil, fmt.Errorf("pod %s/%s is %s, not running", ns, ref.Name, p.Status.Phase)
		}
		out.pod = &p
	case "svc":
		var s corev1.Service
		if err := c.core.Get().Namespace(ns).Resource("services").Name(ref.Name).Do(ctx).Into(&s); err != nil {
			return nil, fmt.Errorf("service %s/%s: %w", ns, ref.Name, err)
		}
		if len(s.Spec.Selector) == 0 {
			return nil, fmt.Errorf("service %s/%s has no pod selector", ns, ref.Name)
		}
		out.svc = &s
		selector = labels.SelectorFromSet(s.Spec.Selector)
	case "deploy":
		var d appsv1.Deployment
		if err := c.apps.Get().Namespace(ns).Resource("deployments").Name(ref.Name).Do(ctx).Into(&d); err != nil {
			return nil, fmt.Errorf("deployment %s/%s: %w", ns, ref.Name, err)
		}
		if d.Spec.Selector == nil || len(d.Spec.Selector.MatchLabels) == 0 {
			return nil, fmt.Errorf("deployment %s/%s has no matchLabels selector", ns, ref.Name)
		}
		selector = labels.SelectorFromSet(d.Spec.Selector.MatchLabels)
	default:
		return nil, fmt.Errorf("unknown kind %q", ref.Kind)
	}
	if out.pod == nil {
		pods, err := c.listPods(ctx, ns, selector.String())
		if err != nil {
			return nil, err
		}
		for i := range pods {
			if ready(&pods[i]) {
				out.pod = &pods[i]
				break
			}
		}
		if out.pod == nil {
			return nil, fmt.Errorf("%s/%s/%s has no ready pod", ns, ref.Kind, ref.Name)
		}
	}
	out.container = ref.Container
	if out.container == "" && len(out.pod.Spec.Containers) > 0 {
		out.container = out.pod.Spec.Containers[0].Name
		if d := out.pod.Annotations["kubectl.kubernetes.io/default-container"]; d != "" {
			out.container = d
		}
	}
	if out.container != "" {
		found := false
		for _, ct := range out.pod.Spec.Containers {
			found = found || ct.Name == out.container
		}
		if !found {
			return nil, fmt.Errorf("pod %s/%s has no container %q", ns, out.pod.Name, out.container)
		}
	}
	return out, nil
}

// remotePort turns a port given for a reference (a number, or a name of
// a service port or container port) into the pod's container port.
func (r *resolved) remotePort(p string) (int, error) {
	if r.svc != nil {
		for _, sp := range r.svc.Spec.Ports {
			if sp.Name == p || fmt.Sprint(sp.Port) == p {
				if sp.TargetPort.Type == 0 && sp.TargetPort.IntVal != 0 { // number
					return int(sp.TargetPort.IntVal), nil
				}
				if sp.TargetPort.StrVal != "" {
					return r.containerPort(sp.TargetPort.StrVal)
				}
				return int(sp.Port), nil
			}
		}
		return 0, fmt.Errorf("service %s has no port %q", r.svc.Name, p)
	}
	return r.containerPort(p)
}

func (r *resolved) containerPort(p string) (int, error) {
	var n int
	if _, err := fmt.Sscan(p, &n); err == nil && n > 0 && n < 65536 {
		return n, nil
	}
	for _, c := range r.pod.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name == p {
				return int(cp.ContainerPort), nil
			}
		}
	}
	return 0, fmt.Errorf("pod %s has no port named %q", r.pod.Name, p)
}
