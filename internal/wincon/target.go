// Package wincon reaches Windows hosts: WinRM for commands and files,
// and an RDP handshake probe for reachability and certificate pinning.
// RDP itself is a remote desktop protocol with no command channel.
package wincon

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"
)

// Target says how to reach a Windows host over WinRM. Credentials are
// named secrets, never values.
type Target struct {
	Host           string `json:"host"`
	Port           int    `json:"port,omitempty"` // default 5986 (https) or 5985
	User           string `json:"user"`
	Domain         string `json:"domain,omitempty"`
	PasswordSecret string `json:"password_secret"`
	HTTP           bool   `json:"http,omitempty"` // plain HTTP instead of HTTPS; needs insecure
	Auth           string `json:"auth,omitempty"` // ntlm (default) or basic
	CertPin        string `json:"cert_pin,omitempty"`
	Insecure       bool   `json:"insecure,omitempty"`
	Timeout        string `json:"timeout,omitempty"`

	// Author labels who last set this host's target (Resource.Author),
	// passed to the secret function: a person's credentials go only to
	// hosts a person pointed at. Set by mcpd, never read from state.
	Author string `json:"-"`
}

// Type is the cty object type of a Target.
var Type = cty.Object(map[string]cty.Type{
	"host": cty.String, "port": cty.Number, "user": cty.String, "domain": cty.String, "password_secret": cty.String,
	"http": cty.Bool, "auth": cty.String, "cert_pin": cty.String, "insecure": cty.Bool, "timeout": cty.String,
})

// Validate checks the target, including transport security: credentials
// never cross the network without TLS unless insecure is set.
func (t Target) Validate() error {
	switch {
	case t.Host == "":
		return errors.New("host is required")
	case t.User == "":
		return errors.New("user is required")
	case t.PasswordSecret == "":
		return errors.New("password_secret is required")
	case t.Port < 0 || t.Port > 65535:
		return errors.New("port out of range")
	}
	switch t.Auth {
	case "", "ntlm", "basic":
	default:
		return fmt.Errorf("auth %q: want ntlm or basic", t.Auth)
	}
	if t.HTTP && !t.Insecure {
		return errors.New("WinRM over plain HTTP exposes credentials and commands (basic auth in clear text, NTLM without full message encryption); use HTTPS, or set insecure")
	}
	if t.CertPin != "" && !strings.HasPrefix(t.CertPin, "sha256:") {
		return fmt.Errorf("cert_pin %q: want sha256:HEX", t.CertPin)
	}
	_, err := t.timeout()
	return err
}

func (t Target) timeout() (time.Duration, error) {
	if t.Timeout == "" {
		return 30 * time.Second, nil
	}
	d, err := time.ParseDuration(t.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("timeout %q is not a duration", t.Timeout)
	}
	return d, nil
}

func (t Target) port() int {
	switch {
	case t.Port != 0:
		return t.Port
	case t.HTTP:
		return 5985
	}
	return 5986
}

// Addr is host:port.
func (t Target) Addr() string { return net.JoinHostPort(t.Host, strconv.Itoa(t.port())) }

// String names the target.
func (t Target) String() string {
	u := t.User
	if t.Domain != "" {
		u = t.Domain + `\` + u
	}
	return u + "@" + t.Addr()
}

// Key identifies clients that can be shared.
func (t Target) Key() string {
	b, _ := json.Marshal(t)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// FromValue decodes a Target from a cty object.
func FromValue(v cty.Value) (Target, error) {
	var t Target
	if v.IsNull() || !v.IsKnown() {
		return t, errors.New("connection is not set")
	}
	m := map[string]any{}
	for k, av := range v.AsValueMap() {
		if av.IsNull() || !av.IsKnown() {
			continue
		}
		switch av.Type() {
		case cty.String:
			m[k] = av.AsString()
		case cty.Bool:
			m[k] = av.True()
		case cty.Number:
			i, _ := av.AsBigFloat().Int64()
			m[k] = i
		}
	}
	b, _ := json.Marshal(m)
	err := json.Unmarshal(b, &t)
	return t, err
}

// Value encodes the target as a cty object of Type.
func (t Target) Value() cty.Value {
	s := func(v string) cty.Value {
		if v == "" {
			return cty.NullVal(cty.String)
		}
		return cty.StringVal(v)
	}
	b := func(v bool) cty.Value {
		if !v {
			return cty.NullVal(cty.Bool)
		}
		return cty.True
	}
	port := cty.NullVal(cty.Number)
	if t.Port != 0 {
		port = cty.NumberIntVal(int64(t.Port))
	}
	return cty.ObjectVal(map[string]cty.Value{
		"host": s(t.Host), "port": port, "user": s(t.User), "domain": s(t.Domain), "password_secret": s(t.PasswordSecret),
		"http": b(t.HTTP), "auth": s(t.Auth), "cert_pin": s(t.CertPin), "insecure": b(t.Insecure), "timeout": s(t.Timeout),
	})
}

// Fingerprint is a certificate's pin: sha256 of its DER encoding.
func Fingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.Raw)
	return "sha256:" + hex.EncodeToString(h[:])
}

// Sum is the hex SHA-256 of b.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
