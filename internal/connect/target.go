// Package connect keeps connections to remote hosts for agents and
// plans: SSH command execution, persistent shells and file transfer.
// Connections open on first use, are shared by every caller that names
// the same target, and close after they sit idle.
package connect

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"
	"golang.org/x/crypto/ssh"
)

// Target says how to reach a host. Credentials are named secrets, never
// values, so a Target can be kept in state and shown to agents.
type Target struct {
	Host             string `json:"host"`
	Port             int    `json:"port,omitempty"`
	User             string `json:"user"`
	PasswordSecret   string `json:"password_secret,omitempty"`
	PrivateKeySecret string `json:"private_key_secret,omitempty"`
	PassphraseSecret string `json:"passphrase_secret,omitempty"`
	Agent            bool   `json:"agent,omitempty"`    // use the daemon's SSH agent (SSH_AUTH_SOCK)
	HostKey          string `json:"host_key,omitempty"` // pinned key, authorized_keys format
	Insecure         bool   `json:"insecure,omitempty"` // skip host key verification
	Timeout          string `json:"timeout,omitempty"`  // dial timeout, default 15s

	BastionHost             string `json:"bastion_host,omitempty"`
	BastionPort             int    `json:"bastion_port,omitempty"`
	BastionUser             string `json:"bastion_user,omitempty"`
	BastionPasswordSecret   string `json:"bastion_password_secret,omitempty"`
	BastionPrivateKeySecret string `json:"bastion_private_key_secret,omitempty"`
	BastionHostKey          string `json:"bastion_host_key,omitempty"`

	// Author labels who last set this host's target (Resource.Author),
	// passed to the secret function: a person's credentials go only to
	// hosts a person pointed at. Set by mcpd, never read from state.
	Author string `json:"-"`
}

// Type is the cty object type of a Target, as used in provider schemas.
var Type = cty.Object(map[string]cty.Type{
	"host": cty.String, "port": cty.Number, "user": cty.String,
	"password_secret": cty.String, "private_key_secret": cty.String, "passphrase_secret": cty.String,
	"agent": cty.Bool, "host_key": cty.String, "insecure": cty.Bool, "timeout": cty.String,
	"bastion_host": cty.String, "bastion_port": cty.Number, "bastion_user": cty.String,
	"bastion_password_secret": cty.String, "bastion_private_key_secret": cty.String, "bastion_host_key": cty.String,
})

// Validate checks that the target can be dialed.
func (t Target) Validate() error {
	if t.Host == "" {
		return errors.New("host is required")
	}
	if t.User == "" {
		return errors.New("user is required")
	}
	if t.Port < 0 || t.Port > 65535 || t.BastionPort < 0 || t.BastionPort > 65535 {
		return errors.New("port out of range")
	}
	if t.PasswordSecret == "" && t.PrivateKeySecret == "" && !t.Agent {
		return errors.New("no credentials: set password_secret, private_key_secret or agent")
	}
	if t.HostKey != "" {
		if _, err := ParseKey(t.HostKey); err != nil {
			return fmt.Errorf("host_key: %w", err)
		}
	}
	if t.BastionHost != "" && t.BastionPasswordSecret == "" && t.BastionPrivateKeySecret == "" && !t.Agent {
		return errors.New("bastion: set bastion_password_secret, bastion_private_key_secret or agent")
	}
	if _, err := t.timeout(); err != nil {
		return err
	}
	return nil
}

func (t Target) timeout() (time.Duration, error) {
	if t.Timeout == "" {
		return 15 * time.Second, nil
	}
	d, err := time.ParseDuration(t.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("timeout %q is not a duration", t.Timeout)
	}
	return d, nil
}

// Addr is host:port.
func (t Target) Addr() string {
	p := t.Port
	if p == 0 {
		p = 22
	}
	return net.JoinHostPort(t.Host, strconv.Itoa(p))
}

// String names the target as user@host:port.
func (t Target) String() string { return t.User + "@" + t.Addr() }

// Key identifies connections that can be shared: same endpoint,
// credentials and trust settings.
func (t Target) Key() string {
	b, _ := json.Marshal(t)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// FromValue decodes a Target from a cty object of Type (or any object
// with a subset of its attributes).
func FromValue(v cty.Value) (Target, error) {
	var t Target
	if v.IsNull() || !v.IsKnown() {
		return t, errors.New("connection is not set")
	}
	m := map[string]any{}
	for k, av := range v.AsValueMap() {
		if av.IsNull() {
			continue
		}
		if !av.IsKnown() {
			return t, fmt.Errorf("connection.%s is not known yet", k)
		}
		switch {
		case av.Type() == cty.String:
			m[k] = av.AsString()
		case av.Type() == cty.Bool:
			m[k] = av.True()
		case av.Type() == cty.Number:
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
	str := func(s string) cty.Value {
		if s == "" {
			return cty.NullVal(cty.String)
		}
		return cty.StringVal(s)
	}
	num := func(i int) cty.Value {
		if i == 0 {
			return cty.NullVal(cty.Number)
		}
		return cty.NumberIntVal(int64(i))
	}
	bl := func(b bool) cty.Value {
		if !b {
			return cty.NullVal(cty.Bool)
		}
		return cty.True
	}
	return cty.ObjectVal(map[string]cty.Value{
		"host": str(t.Host), "port": num(t.Port), "user": str(t.User),
		"password_secret": str(t.PasswordSecret), "private_key_secret": str(t.PrivateKeySecret), "passphrase_secret": str(t.PassphraseSecret),
		"agent": bl(t.Agent), "host_key": str(t.HostKey), "insecure": bl(t.Insecure), "timeout": str(t.Timeout),
		"bastion_host": str(t.BastionHost), "bastion_port": num(t.BastionPort), "bastion_user": str(t.BastionUser),
		"bastion_password_secret": str(t.BastionPasswordSecret), "bastion_private_key_secret": str(t.BastionPrivateKeySecret),
		"bastion_host_key": str(t.BastionHostKey),
	})
}

// ParseKey parses a public key in authorized_keys format ("ssh-ed25519 AAAA...").
func ParseKey(s string) (ssh.PublicKey, error) {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(s)))
	return k, err
}

// FormatKey writes a public key in authorized_keys format.
func FormatKey(k ssh.PublicKey) string {
	return k.Type() + " " + base64.StdEncoding.EncodeToString(k.Marshal())
}

// Sum is the hex SHA-256 of b.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CheckEnv refuses environment names that are not plain identifiers and
// values or a directory with NUL bytes: names are written into command
// lines (export NAME=..., $env:NAME=...), where anything else could run
// a command of its own.
func CheckEnv(env map[string]string, dir string) error {
	for k, v := range env {
		if !envNameRE.MatchString(k) {
			return fmt.Errorf("environment variable name %q: use letters, digits and _", k)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("environment variable %s: value has a NUL byte", k)
		}
	}
	if strings.ContainsRune(dir, 0) {
		return errors.New("directory has a NUL byte")
	}
	return nil
}
