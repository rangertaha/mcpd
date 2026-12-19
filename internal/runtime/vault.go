// Package runtime connects mcpd to its plugins: it resolves secrets,
// starts Terraform providers and keeps sessions with MCP servers.
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rangertaha/mcpd/internal/secrets"
	"github.com/rangertaha/mcpd/internal/store"
)

// Vault stores and resolves secrets. Values are sealed before they reach
// the database.
type Vault struct {
	st *store.Store
	s  *secrets.Sealer
}

// NewVault returns a vault over st, sealing with s.
func NewVault(st *store.Store, s *secrets.Sealer) *Vault { return &Vault{st: st, s: s} }

var secretName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// SplitName splits "scope/name" into its parts; a bare name is global.
func SplitName(full string) (scope, name string, err error) {
	scope, name, ok := strings.Cut(full, "/")
	if !ok {
		scope, name = "", full
	}
	if !secretName.MatchString(name) || (ok && !secretName.MatchString(scope)) {
		return "", "", fmt.Errorf("secret name %q: use [plugin/]name with letters, digits, '.', '_' and '-'", full)
	}
	return scope, name, nil
}

// Set stores a secret.
func (v *Vault) Set(ctx context.Context, scope, name, value, description string) error {
	return v.SetBy(ctx, scope, name, value, description, false)
}

// SetBy is Set, recording whether an agent set the value.
func (v *Vault) SetBy(ctx context.Context, scope, name, value, description string, byAgent bool) error {
	if _, _, err := SplitName(join(scope, name)); err != nil {
		return err
	}
	box, err := v.s.Seal(scope, name, []byte(value))
	if err != nil {
		return err
	}
	return v.st.PutSecretBy(ctx, scope, name, box, description, byAgent)
}

// MinSecretLen is the shortest secret value mcpd scrubs from output:
// shorter ones would blank out ordinary words.
const MinSecretLen = 4

// CheckValue refuses a secret value too short to be scrubbed from
// errors, history and run reports. People and agents storing secrets
// call it; values set by mcpd itself are not checked.
func CheckValue(value string) error {
	if len(value) < MinSecretLen {
		return fmt.Errorf("secret values shorter than %d characters can't be scrubbed from output, so they are refused", MinSecretLen)
	}
	return nil
}

// Seal seals value for the secret scope/name without storing it.
func (v *Vault) Seal(scope, name, value string) ([]byte, error) {
	return v.s.Seal(scope, name, []byte(value))
}

// Get returns a secret's value.
func (v *Vault) Get(ctx context.Context, scope, name string) (string, error) {
	box, err := v.st.SealedSecret(ctx, scope, name)
	if err != nil {
		return "", err
	}
	b, err := v.s.Open(scope, name, box)
	return string(b), err
}

// Lookup finds a secret for a plugin: the plugin's own scope first, then
// global. A name with an explicit scope ("aws/key") is looked up as is.
func (v *Vault) Lookup(ctx context.Context, plugin, ref string) (string, error) {
	scope, name, err := SplitName(ref)
	if err != nil {
		return "", err
	}
	if scope != "" {
		return v.Get(ctx, scope, name)
	}
	if plugin != "" {
		val, err := v.Get(ctx, plugin, name)
		if err == nil || !errors.Is(err, store.ErrNotFound) {
			return val, err
		}
	}
	return v.Get(ctx, "", name)
}

// Delete removes a secret.
func (v *Vault) Delete(ctx context.Context, scope, name string) error {
	return v.st.DeleteSecret(ctx, scope, name)
}

// List returns secret metadata, never values.
func (v *Vault) List(ctx context.Context, scope string, all bool) ([]store.Secret, error) {
	return v.st.ListSecrets(ctx, scope, all)
}

// SecretPrefix marks a plugin env value or header that names a secret.
const SecretPrefix = "secret:"

// Env resolves a plugin's env map into KEY=VALUE pairs, replacing
// "secret:NAME" values with the secret's value.
func (v *Vault) Env(ctx context.Context, p store.Plugin) ([]string, error) {
	keys := make([]string, 0, len(p.Env))
	for k := range p.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		val, err := v.resolve(ctx, p.Name, p.Env[k])
		if err != nil {
			return nil, fmt.Errorf("plugin %s env %s: %w", p.Name, k, err)
		}
		out = append(out, k+"="+val)
	}
	return out, nil
}

func (v *Vault) resolve(ctx context.Context, plugin, val string) (string, error) {
	ref, ok := strings.CutPrefix(val, SecretPrefix)
	if !ok {
		return val, nil
	}
	return v.Lookup(ctx, plugin, ref)
}

func join(scope, name string) string {
	if scope == "" {
		return name
	}
	return scope + "/" + name
}

// settingsHash hashes what a plugin process is started with.
func settingsHash(p store.Plugin, env []string) (string, error) {
	b, err := json.Marshal(struct {
		Kind, Path, URL, Transport, Version string
		Args, Env                           []string
		Enabled                             bool
	}{p.Kind, p.Path, p.URL, p.Transport, p.Version, p.Args, env, p.Enabled})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// changed says, from a fresh fingerprint (or the error reading it),
// whether settings differ from old. Only a definite answer counts: a
// different fingerprint, or a plugin or secret that is gone. A cancelled
// context or a failed read keeps what is running.
func changed(fp, old string, err error) (yes, sure bool) {
	switch {
	case err == nil:
		return fp != old, true
	case errors.Is(err, store.ErrNotFound):
		return true, true
	}
	return false, false
}
