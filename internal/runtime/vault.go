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
	"sync"
	"time"

	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/policy"
	"github.com/rangertaha/mcpd/internal/secrets"
	"github.com/rangertaha/mcpd/internal/store"
)

// Vault stores and resolves secrets. Values are sealed before they reach
// the database.
type Vault struct {
	st *store.Store
	s  *secrets.Sealer

	// The active set, in memory only, never logged or persisted: what
	// output is scrubbed against (see Active).
	mu       sync.Mutex
	current  map[string]string // secret id -> value last handed out
	retired  []retired         // replaced or deleted values, still scrubbed
	holds    map[uint64]bool   // runs in progress (Hold)
	nextHold uint64
	now      func() time.Time // for tests
}

// retired is a replaced or deleted value: scrubbed until every run that
// was in progress when it changed has ended, plus RetireAfter.
type retired struct {
	val     string
	holders map[uint64]bool // runs it waits for
	endedAt time.Time       // when the last of them ended
}

// RetireAfter is how long a replaced or deleted value is still scrubbed
// once the runs that could have used it end (thinker: echoes arrive only
// during runs; holding old secrets longer adds risk for nothing).
const RetireAfter = time.Hour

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

// Set stores a secret, owned by whoever ctx says asks. An agent may
// replace only a secret it owns (store.ErrNotOwner).
func (v *Vault) Set(ctx context.Context, scope, name, value, description string) error {
	if _, _, err := SplitName(join(scope, name)); err != nil {
		return err
	}
	box, err := v.s.Seal(scope, name, []byte(value))
	if err != nil {
		return err
	}
	if err := v.st.PutSecret(ctx, scope, name, box, description); err != nil {
		return err
	}
	v.forget(join(scope, name))
	return nil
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

// Resolve returns the value of secret ref for use: the use's plugin
// scope first, then global; an explicit scope ("aws/key") as is. It is
// the only way a secret's value leaves the vault for a plugin, a host or
// a run: policy.MaySecret decides from the secret's owner and the use.
func (v *Vault) Resolve(ctx context.Context, use policy.Use, ref string) (string, error) {
	sec, err := v.find(ctx, use.Plugin, ref, use.Requester.IsPerson())
	if err != nil {
		return "", err
	}
	if err := policy.MaySecret(use, actor.ParseLabel(sec.Owner)); err != nil {
		return "", fmt.Errorf("secret %s: %w", join(sec.Scope, sec.Name), err)
	}
	b, err := v.s.Open(sec.Scope, sec.Name, sec.Value)
	if err != nil {
		return "", err
	}
	v.remember(join(sec.Scope, sec.Name), string(b))
	return string(b), nil
}

// remember records a value handed to a plugin, host or run as the
// current value of secret id, so output that echoes it is scrubbed
// wherever it came from (a header, plugin env, a host credential), not
// only in the run that resolved it. A different earlier value is retired.
func (v *Vault) remember(id, val string) {
	if len(val) < MinSecretLen {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.current == nil {
		v.current = map[string]string{}
	}
	if old, ok := v.current[id]; ok && old != val {
		v.retireLocked(old)
	}
	v.current[id] = val
}

// forget retires secret id's value when it is replaced or deleted.
func (v *Vault) forget(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if old, ok := v.current[id]; ok {
		delete(v.current, id)
		v.retireLocked(old)
	}
}

func (v *Vault) retireLocked(val string) {
	r := retired{val: val, holders: map[uint64]bool{}}
	for h := range v.holds {
		r.holders[h] = true
	}
	if len(r.holders) == 0 {
		r.endedAt = v.clock()
	}
	v.retired = append(v.retired, r)
}

func (v *Vault) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

// Hold marks a run in progress until the returned release is called, so
// values retired meanwhile stay scrubbed until it ends (plus RetireAfter).
func (v *Vault) Hold() (release func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.holds == nil {
		v.holds = map[uint64]bool{}
	}
	v.nextHold++
	h := v.nextHold
	v.holds[h] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			v.mu.Lock()
			defer v.mu.Unlock()
			delete(v.holds, h)
			now := v.clock()
			for i := range v.retired {
				r := &v.retired[i]
				if r.holders[h] {
					delete(r.holders, h)
					if len(r.holders) == 0 {
						r.endedAt = now
					}
				}
			}
		})
	}
}

// Active returns the secret values output is scrubbed against: every
// current value handed out, and retired values whose runs ended less
// than RetireAfter ago. Expired retired values are dropped here.
func (v *Vault) Active() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	kept := v.retired[:0]
	for _, r := range v.retired {
		if len(r.holders) == 0 && now.Sub(r.endedAt) >= RetireAfter {
			continue
		}
		kept = append(kept, r)
	}
	for i := len(kept); i < len(v.retired); i++ {
		v.retired[i] = retired{}
	}
	v.retired = kept
	out := make([]string, 0, len(v.current)+len(v.retired))
	for _, val := range v.current {
		out = append(out, val)
	}
	for _, r := range v.retired {
		out = append(out, r.val)
	}
	return out
}

// Reveal returns a secret's value to the person at the CLI. Anyone else
// is refused: agents get values only through Resolve, inside a use.
func (v *Vault) Reveal(ctx context.Context, scope, name string) (string, error) {
	if !actor.From(ctx).IsPerson() {
		return "", fmt.Errorf("secret %s: %w: only a person may read a value back", join(scope, name), policy.ErrSecretNotAllowed)
	}
	return v.open(ctx, scope, name)
}

// Internal returns the value of a secret named in mcpd's own config file
// (which only a person edits), for mcpd's own use, such as the GitHub
// token installs send. Never for a plugin, host or run: those use
// Resolve.
func (v *Vault) Internal(ctx context.Context, scope, name string) (string, error) {
	return v.open(ctx, scope, name)
}

func (v *Vault) open(ctx context.Context, scope, name string) (string, error) {
	box, err := v.st.SealedSecret(ctx, scope, name)
	if err != nil {
		return "", err
	}
	b, err := v.s.Open(scope, name, box)
	return string(b), err
}

// Owner returns who owns the secret ref would resolve to for plugin, to
// check a plan's uses before running it; never its value.
func (v *Vault) Owner(ctx context.Context, plugin, ref string) (actor.Actor, error) {
	sec, err := v.find(ctx, plugin, ref, false)
	if err != nil {
		return actor.Actor{}, err
	}
	return actor.ParseLabel(sec.Owner), nil
}

// find returns the record ref names for plugin: the plugin's own scope
// first, then global; an explicit scope as is. For a person
// (personOnly) only person-owned secrets count: an agent's secret of the
// same name is skipped, so an agent cannot pre-create or take over a name
// a person's run looks up; if no person's secret matches, it is not
// found.
func (v *Vault) find(ctx context.Context, plugin, ref string, personOnly bool) (store.Secret, error) {
	scope, name, err := SplitName(ref)
	if err != nil {
		return store.Secret{}, err
	}
	look := func(scope string) (store.Secret, error) {
		sec, err := v.st.SecretRecord(ctx, scope, name)
		if err == nil && personOnly && !actor.ParseLabel(sec.Owner).IsPerson() {
			return store.Secret{}, fmt.Errorf("secret %s: %w", join(scope, name), store.ErrNotFound)
		}
		return sec, err
	}
	if scope == "" && plugin != "" {
		sec, err := look(plugin)
		if err == nil || !errors.Is(err, store.ErrNotFound) {
			return sec, err
		}
	}
	return look(scope)
}

// Delete removes a secret.
func (v *Vault) Delete(ctx context.Context, scope, name string) error {
	if err := v.st.DeleteSecret(ctx, scope, name); err != nil {
		return err
	}
	v.forget(join(scope, name))
	return nil
}

// List returns secret metadata, never values.
func (v *Vault) List(ctx context.Context, scope string, all bool) ([]store.Secret, error) {
	return v.st.ListSecrets(ctx, scope, all)
}

// SecretPrefix marks a plugin env value or header that names a secret.
const SecretPrefix = "secret:"

// Env resolves a plugin's env map into KEY=VALUE pairs, replacing
// "secret:NAME" values with the secret's value. The plugin's settings
// are the destination: a person's secret goes there only if a person set
// them (policy.SinkPluginEnv).
func (v *Vault) Env(ctx context.Context, p store.Plugin) ([]string, error) {
	keys := make([]string, 0, len(p.Env))
	for k := range p.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	who := actor.From(ctx)
	use := policy.Use{Requester: who, Author: who, Sink: policy.SinkPluginEnv, Plugin: p.Name, SetBy: actor.ParseLabel(p.ConfigBy)}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		val := p.Env[k]
		if ref, ok := strings.CutPrefix(val, SecretPrefix); ok {
			var err error
			if val, err = v.Resolve(ctx, use, ref); err != nil {
				return nil, fmt.Errorf("plugin %s env %s: %w", p.Name, k, err)
			}
		}
		out = append(out, k+"="+val)
	}
	return out, nil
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
