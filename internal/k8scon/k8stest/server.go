// Package k8stest is a small fake Kubernetes API server for tests: the
// version, pods, services and deployments, and pod exec over the
// WebSocket channel protocol (v4/v5), running commands locally.
package k8stest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Server is a fake API server.
type Server struct {
	*httptest.Server
	Token string
	mu    sync.Mutex
	pods  map[string]*corev1.Pod
	svcs  map[string]*corev1.Service
	deps  map[string]*appsv1.Deployment
	// Execs records each exec: pod, container, command.
	Execs   [][]string
	Resizes []string
	// NoWebSocket refuses WebSocket exec, like servers before 1.29 or
	// proxies that strip it; Upgrades records the protocols clients asked for.
	NoWebSocket bool
	Upgrades    []string
}

// Start runs a fake API server over TLS that wants a bearer token.
func Start(t testing.TB, token string) *Server {
	s := &Server{Token: token, pods: map[string]*corev1.Pod{}, svcs: map[string]*corev1.Service{}, deps: map[string]*appsv1.Deployment{}}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.handle))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{newCert(t)}}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// newCert makes a fresh self-signed certificate for 127.0.0.1, so each
// server has its own fingerprint.
func newCert(t testing.TB) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "k8stest"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// Cert is the server's certificate.
func (s *Server) Cert() *x509.Certificate { return s.TLS.Certificates[0].Leaf }

// ExecLog returns the execs so far: pod, container, command.
func (s *Server) ExecLog() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.Execs...)
}

// UpgradeLog returns the Upgrade headers of exec requests.
func (s *Server) UpgradeLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.Upgrades...)
}

// SetNoWebSocket makes exec refuse WebSocket upgrades.
func (s *Server) SetNoWebSocket(on bool) {
	s.mu.Lock()
	s.NoWebSocket = on
	s.mu.Unlock()
}

// ResizeLog returns the terminal sizes clients sent.
func (s *Server) ResizeLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.Resizes...)
}

// AddPod adds a pod; ready sets the Ready condition.
func (s *Server) AddPod(ns, name string, lbl map[string]string, ready bool, containers ...corev1.Container) {
	if len(containers) == 0 {
		containers = []corev1.Container{{Name: "app"}}
	}
	cond := corev1.ConditionFalse
	if ready {
		cond = corev1.ConditionTrue
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pods[ns+"/"+name] = &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: lbl},
		Spec:       corev1.PodSpec{Containers: containers, NodeName: "node1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: cond}}},
	}
}

// DeletePod removes a pod.
func (s *Server) DeletePod(ns, name string) {
	s.mu.Lock()
	delete(s.pods, ns+"/"+name)
	s.mu.Unlock()
}

// AddService adds a service.
func (s *Server) AddService(svc *corev1.Service) {
	svc.TypeMeta = metav1.TypeMeta{Kind: "Service", APIVersion: "v1"}
	s.mu.Lock()
	s.svcs[svc.Namespace+"/"+svc.Name] = svc
	s.mu.Unlock()
}

// AddDeployment adds a deployment.
func (s *Server) AddDeployment(d *appsv1.Deployment) {
	d.TypeMeta = metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"}
	s.mu.Lock()
	s.deps[d.Namespace+"/"+d.Name] = d
	s.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter, what string) {
	writeJSON(w, 404, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure",
		Message: what + " not found", Reason: metav1.StatusReasonNotFound, Code: 404})
}

func matches(sel string, lbl map[string]string) bool {
	if sel == "" {
		return true
	}
	for _, kv := range strings.Split(sel, ",") {
		k, v, _ := strings.Cut(kv, "=")
		if lbl[k] != v {
			return false
		}
	}
	return true
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		writeJSON(w, 401, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure", Message: "Unauthorized", Code: 401})
		return
	}
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.URL.Path == "/version":
		writeJSON(w, 200, map[string]string{"gitVersion": "v1.33.0-fake"})
	case len(p) == 3 && p[0] == "api" && p[2] == "pods": // all namespaces
		s.listPods(w, "", r.URL.Query().Get("labelSelector"))
	case len(p) == 5 && p[0] == "api" && p[4] == "pods":
		s.listPods(w, p[3], r.URL.Query().Get("labelSelector"))
	case len(p) == 6 && p[0] == "api" && p[4] == "pods":
		if pod := s.pods[p[3]+"/"+p[5]]; pod != nil {
			writeJSON(w, 200, pod)
		} else {
			notFound(w, "pods \""+p[5]+"\"")
		}
	case len(p) == 7 && p[0] == "api" && p[4] == "pods" && p[6] == "exec":
		pod := s.pods[p[3]+"/"+p[5]]
		if pod == nil {
			notFound(w, "pods \""+p[5]+"\"")
			return
		}
		s.Upgrades = append(s.Upgrades, r.Header.Get("Upgrade"))
		if s.NoWebSocket && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "upgrade refused", http.StatusBadRequest)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "SPDY is not supported by this fake", http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		s.Execs = append(s.Execs, append([]string{pod.Name, q.Get("container")}, q["command"]...))
		s.mu.Unlock()
		s.exec(w, r, q["command"], q.Get("tty") == "true")
		s.mu.Lock()
	case len(p) == 6 && p[0] == "api" && p[4] == "services":
		if svc := s.svcs[p[3]+"/"+p[5]]; svc != nil {
			writeJSON(w, 200, svc)
		} else {
			notFound(w, "services \""+p[5]+"\"")
		}
	case len(p) == 7 && p[0] == "apis" && p[1] == "apps" && p[5] == "deployments":
		if d := s.deps[p[4]+"/"+p[6]]; d != nil {
			writeJSON(w, 200, d)
		} else {
			notFound(w, "deployments \""+p[6]+"\"")
		}
	default:
		notFound(w, r.URL.Path)
	}
}

func (s *Server) listPods(w http.ResponseWriter, ns, sel string) {
	l := corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}}
	for _, p := range s.pods {
		if (ns == "" || p.Namespace == ns) && matches(sel, p.Labels) {
			l.Items = append(l.Items, *p)
		}
	}
	writeJSON(w, 200, l)
}

// Channels of the exec protocol.
const (
	chStdin  = 0
	chStdout = 1
	chStderr = 2
	chError  = 3
	chResize = 4
	chClose  = 255
)

type wsWriter struct {
	mu *sync.Mutex
	c  *websocket.Conn
	ch byte
}

func (w wsWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.c.WriteMessage(websocket.BinaryMessage, append([]byte{w.ch}, p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request, command []string, tty bool) {
	var proto string
	for _, offered := range websocket.Subprotocols(r) {
		if offered == "v5.channel.k8s.io" || offered == "v4.channel.k8s.io" {
			proto = offered
			break
		}
	}
	if proto == "" {
		http.Error(w, "no supported protocol", http.StatusBadRequest)
		return
	}
	up := websocket.Upgrader{Subprotocols: []string{proto}, CheckOrigin: func(*http.Request) bool { return true }}
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	if len(command) == 0 {
		return
	}
	cmd := exec.Command(command[0], command[1:]...)
	var mu sync.Mutex
	cmd.Stdout = wsWriter{&mu, c, chStdout}
	cmd.Stderr = wsWriter{&mu, c, chStderr}
	if tty {
		cmd.Stderr = cmd.Stdout
	}
	stdin, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		s.status(c, &mu, 127)
		return
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			_, msg, err := c.ReadMessage()
			if err != nil || len(msg) == 0 {
				stdin.Close()
				return
			}
			switch msg[0] {
			case chStdin:
				_, _ = stdin.Write(msg[1:])
			case chResize:
				s.mu.Lock()
				s.Resizes = append(s.Resizes, string(msg[1:]))
				s.mu.Unlock()
			case chClose:
				if len(msg) > 1 && msg[1] == chStdin {
					stdin.Close()
				}
			}
		}
	}()
	code := 0
	if err := cmd.Wait(); err != nil {
		code = 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	s.status(c, &mu, code)
	mu.Lock()
	_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	mu.Unlock()
	// Wait for the client's close reply, as the API server does: closing
	// with its frames (pings) unread would reset the connection and drop
	// output it has not read yet.
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
	}
}

func (s *Server) status(c *websocket.Conn, mu *sync.Mutex, code int) {
	st := metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess}
	if code != 0 {
		st = metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
			Reason: "NonZeroExitCode", Message: "command terminated with non-zero exit code",
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: "ExitCode", Message: itoa(code)}}}}
	}
	b, _ := json.Marshal(st)
	mu.Lock()
	_ = c.WriteMessage(websocket.BinaryMessage, append([]byte{chError}, b...))
	mu.Unlock()
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

var _ = io.Discard
