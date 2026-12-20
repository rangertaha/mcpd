// Package k8scon reaches Kubernetes clusters for shells, commands, files
// and port forwards into pods.
//
// A cluster's API server certificate is pinned on first contact, as SSH
// host keys are; later connections trust only that exact certificate.
// Credentials come from the secret store or a kubeconfig on disk, never
// from state. Kubeconfig exec plugins run other programs to get
// credentials, so they are refused unless allowed.
package k8scon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"
)

// Target is how to reach one cluster.
type Target struct {
	Kubeconfig       string        `json:"kubeconfig,omitempty"` // path; or Server with secrets
	Context          string        `json:"context,omitempty"`
	Server           string        `json:"server,omitempty"` // https://host:port
	CACertSecret     string        `json:"ca_cert_secret,omitempty"`
	TokenSecret      string        `json:"token_secret,omitempty"`
	ClientCertSecret string        `json:"client_cert_secret,omitempty"`
	ClientKeySecret  string        `json:"client_key_secret,omitempty"`
	Namespace        string        `json:"namespace,omitempty"` // default namespace
	CertPin          string        `json:"cert_pin,omitempty"`  // sha256:HEX of the API server certificate
	Insecure         bool          `json:"insecure,omitempty"`  // allow an unpinned server
	AllowExecPlugin  bool          `json:"allow_exec_plugin,omitempty"`
	Timeout          time.Duration `json:"timeout,omitempty"`

	// Author labels who last set this host's target (Resource.Author),
	// passed to the secret function: a person's credentials go only to
	// hosts a person pointed at. Set by mcpd, never read from state.
	Author string `json:"-"`
}

// Type is the cty type of a cluster's settings.
var Type = cty.Object(map[string]cty.Type{
	"kubeconfig": cty.String, "context": cty.String, "server": cty.String,
	"ca_cert_secret": cty.String, "token_secret": cty.String, "client_cert_secret": cty.String, "client_key_secret": cty.String,
	"namespace": cty.String, "cert_pin": cty.String, "insecure": cty.Bool, "allow_exec_plugin": cty.Bool, "timeout": cty.Number,
})

// Validate checks the settings.
func (t Target) Validate() error {
	switch {
	case t.Kubeconfig == "" && t.Server == "":
		return errors.New("give kubeconfig, or server with token_secret or client certificate secrets")
	case t.Kubeconfig != "" && t.Server != "":
		return errors.New("give kubeconfig or server, not both")
	case t.Server != "" && !strings.HasPrefix(t.Server, "https://"):
		return errors.New("server must be an https:// URL")
	case t.Server != "" && t.TokenSecret == "" && (t.ClientCertSecret == "" || t.ClientKeySecret == ""):
		return errors.New("server needs token_secret, or client_cert_secret and client_key_secret")
	case t.CertPin != "" && !strings.HasPrefix(t.CertPin, "sha256:"):
		return errors.New("cert_pin must look like sha256:HEX")
	}
	return nil
}

// Key identifies a connection.
// Key identifies a cached client. Every field is part of it, so a client
// built with one trust setting (insecure, exec plugins, pin, CA) or
// default namespace is never reused for a target with another.
func (t Target) Key() string {
	b, _ := json.Marshal(t)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

func (t Target) String() string {
	if t.Server != "" {
		return t.Server
	}
	if t.Context != "" {
		return t.Kubeconfig + " (" + t.Context + ")"
	}
	return t.Kubeconfig
}

func (t Target) timeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return 30 * time.Second
}

// FromValue reads settings from a cty object.
func FromValue(v cty.Value) (Target, error) {
	var t Target
	if v.IsNull() || !v.IsKnown() {
		return t, errors.New("cluster settings are not known yet")
	}
	str := func(n string) string {
		if !v.Type().HasAttribute(n) {
			return ""
		}
		a := v.GetAttr(n)
		if a.IsNull() || !a.IsKnown() {
			return ""
		}
		return a.AsString()
	}
	boolean := func(n string) bool {
		if !v.Type().HasAttribute(n) {
			return false
		}
		a := v.GetAttr(n)
		return !a.IsNull() && a.IsKnown() && a.True()
	}
	t = Target{Kubeconfig: str("kubeconfig"), Context: str("context"), Server: str("server"),
		CACertSecret: str("ca_cert_secret"), TokenSecret: str("token_secret"), ClientCertSecret: str("client_cert_secret"),
		ClientKeySecret: str("client_key_secret"), Namespace: str("namespace"), CertPin: str("cert_pin"),
		Insecure: boolean("insecure"), AllowExecPlugin: boolean("allow_exec_plugin")}
	if v.Type().HasAttribute("timeout") {
		if a := v.GetAttr("timeout"); !a.IsNull() && a.IsKnown() {
			f, _ := a.AsBigFloat().Float64()
			t.Timeout = time.Duration(f * float64(time.Second))
		}
	}
	return t, t.Validate()
}

// Fingerprint is the pin form of a DER certificate.
func Fingerprint(der []byte) string {
	h := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(h[:])
}

// PodRef names a pod-level target: a pod, or a service or deployment
// resolved to one of its ready pods.
type PodRef struct {
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind"` // pod, svc or deploy
	Name      string `json:"name"`
	Container string `json:"container,omitempty"`
}

func (p PodRef) String() string {
	s := p.Kind + "/" + p.Name
	if p.Namespace != "" {
		s = p.Namespace + "/" + s
	}
	if p.Container != "" {
		s += " (" + p.Container + ")"
	}
	return s
}

// ParsePodRef reads pod/NAME, svc/NAME, deploy/NAME or a bare pod name.
func ParsePodRef(s, namespace, container string) (PodRef, error) {
	kind, name, ok := strings.Cut(s, "/")
	if !ok {
		kind, name = "pod", s
	}
	switch kind {
	case "pod", "pods", "po":
		kind = "pod"
	case "svc", "service", "services":
		kind = "svc"
	case "deploy", "deployment", "deployments":
		kind = "deploy"
	default:
		return PodRef{}, fmt.Errorf("%q: want pod/NAME, svc/NAME or deploy/NAME", s)
	}
	if name == "" || strings.Contains(name, "/") {
		return PodRef{}, fmt.Errorf("%q: want pod/NAME, svc/NAME or deploy/NAME", s)
	}
	return PodRef{Namespace: namespace, Kind: kind, Name: name, Container: container}, nil
}
