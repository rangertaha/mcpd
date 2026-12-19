// Package runtime connects mcpd to its plugins: it resolves secrets,
// starts Terraform providers and keeps sessions with MCP servers.
package runtime

import (
	"context"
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
	if _, _, err := SplitName(join(scope, name)); err != nil {
		return err
	}
	box, err := v.s.Seal(scope, name, []byte(value))
	if err != nil {
		return err
	}
	return v.st.PutSecret(ctx, scope, name, box, description)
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
