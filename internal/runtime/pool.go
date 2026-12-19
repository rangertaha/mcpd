package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Starter starts an unconfigured provider for a plugin.
type Starter func(ctx context.Context, plugin string) (tfplugin.Interface, store.Plugin, error)

// Pool keeps started, configured providers warm, keyed by plugin and
// configuration, and shares them between concurrent runs: Terraform
// providers handle concurrent RPCs. Starting a provider and loading its
// schema is the slowest step of most runs, so the daemon pays it once.
type Pool struct {
	start Starter
	idle  time.Duration

	mu      sync.Mutex
	entries map[string]*poolEntry
	stop    chan struct{}
	stopped sync.Once
}

type poolEntry struct {
	ready    chan struct{} // closed when started and configured
	prov     tfplugin.Interface
	plugin   store.Plugin
	err      error
	users    int
	lastUsed time.Time
	name     string // the plugin ref it runs (NAME or NAME@VERSION)
	stale    bool   // forgotten: stop when the last user releases it
}

// NewPool returns a pool. Providers unused for idle are stopped; zero
// keeps them until Close.
func NewPool(start Starter, idle time.Duration) *Pool {
	p := &Pool{start: start, idle: idle, entries: map[string]*poolEntry{}, stop: make(chan struct{})}
	if idle > 0 {
		go p.reap()
	}
	return p
}

func poolKey(plugin string, cfg cty.Value, cfgType cty.Type) string {
	h := sha256.New()
	h.Write([]byte(plugin))
	h.Write([]byte{0})
	if cfg != cty.NilVal && !cfg.IsNull() {
		b, err := json.Marshal(tfplugin.ToGo(cfg))
		if err == nil {
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Acquire returns a configured provider for plugin. config builds the
// provider configuration from its schema. Call the returned release when
// done with the provider.
func (p *Pool) Acquire(ctx context.Context, plugin string, config func(*tfplugin.ProviderSchema) (cty.Value, error)) (tfplugin.Interface, store.Plugin, func(), error) {
	// The config depends on the schema, which needs a started provider;
	// a schema-only entry under the plugin name provides it.
	schemaProv, sp, releaseSchema, err := p.get(ctx, plugin, "schema:"+plugin, func(ctx context.Context) (tfplugin.Interface, store.Plugin, error) {
		return p.start(ctx, plugin)
	})
	if err != nil {
		return nil, sp, nil, err
	}
	cfg, err := config(schemaProv.Schema())
	if err != nil {
		releaseSchema()
		return nil, sp, nil, err
	}
	if _, err := schemaProv.Validate(ctx, tfplugin.ValidateProvider, "", cfg); err != nil {
		releaseSchema()
		return nil, sp, nil, fmt.Errorf("provider %s config: %w", plugin, err)
	}
	key := poolKey(plugin, cfg, schemaProv.Schema().Provider.Block.ImpliedType())
	releaseSchema()
	prov, pl, release, err := p.get(ctx, plugin, key, func(ctx context.Context) (tfplugin.Interface, store.Plugin, error) {
		prov, pl, err := p.start(ctx, plugin)
		if err != nil {
			return nil, pl, err
		}
		if ds, err := prov.Configure(ctx, cfg); err != nil || ds.Err() != nil {
			if err == nil {
				err = ds.Err()
			}
			prov.Close()
			return nil, pl, err
		}
		return prov, pl, nil
	})
	return prov, pl, release, err
}

func (p *Pool) get(ctx context.Context, plugin, key string, create func(context.Context) (tfplugin.Interface, store.Plugin, error)) (tfplugin.Interface, store.Plugin, func(), error) {
	p.mu.Lock()
	e, ok := p.entries[key]
	if !ok {
		e = &poolEntry{ready: make(chan struct{}), name: plugin}
		p.entries[key] = e
		go func() {
			// Started outside the caller's context: the process outlives it.
			prov, pl, err := create(context.WithoutCancel(ctx))
			p.mu.Lock()
			e.prov, e.plugin, e.err = prov, pl, err
			close(e.ready)
			orphan := e.stale && e.users == 0 && prov != nil
			p.mu.Unlock()
			if orphan {
				prov.Close() // forgotten while starting, and no one waited
			}
		}()
	}
	e.users++
	p.mu.Unlock()

	select {
	case <-e.ready:
	case <-ctx.Done():
		p.release(key, e)
		return nil, store.Plugin{}, nil, ctx.Err()
	}
	if e.err != nil {
		p.mu.Lock()
		if p.entries[key] == e {
			delete(p.entries, key) // retry on next use
		}
		e.users--
		p.mu.Unlock()
		return nil, e.plugin, nil, e.err
	}
	var once sync.Once
	return e.prov, e.plugin, func() { once.Do(func() { p.release(key, e) }) }, nil
}

func (p *Pool) release(_ string, e *poolEntry) {
	p.mu.Lock()
	e.users--
	e.lastUsed = time.Now()
	var dead tfplugin.Interface
	select {
	case <-e.ready:
		if e.stale && e.users == 0 {
			dead, e.prov = e.prov, nil
		}
	default:
	}
	p.mu.Unlock()
	if dead != nil {
		dead.Close()
	}
}

func (p *Pool) reap() {
	t := time.NewTicker(max(p.idle/2, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			p.Evict(p.idle)
		}
	}
}

// Evict stops providers no one has used for at least idle.
func (p *Pool) Evict(idle time.Duration) {
	p.mu.Lock()
	var dead []tfplugin.Interface
	for k, e := range p.entries {
		select {
		case <-e.ready:
		default:
			continue
		}
		if e.users == 0 && time.Since(e.lastUsed) >= idle {
			if e.prov != nil {
				dead = append(dead, e.prov)
			}
			delete(p.entries, k)
		}
	}
	p.mu.Unlock()
	for _, d := range dead {
		d.Close()
	}
}

// Forget drops every provider of plugin (any version), for example after
// it is upgraded or reconfigured: the next use starts a new one. Idle ones
// stop now; ones in use stop when their last user releases them.
func (p *Pool) Forget(plugin string) {
	p.mu.Lock()
	var dead []tfplugin.Interface
	for k, e := range p.entries {
		if e.name != plugin && !strings.HasPrefix(e.name, plugin+"@") {
			continue
		}
		delete(p.entries, k)
		e.stale = true
		select {
		case <-e.ready:
			if e.users == 0 && e.prov != nil {
				dead = append(dead, e.prov)
				e.prov = nil
			}
		default: // still starting: stopped when it is ready, if unused
		}
	}
	p.mu.Unlock()
	for _, d := range dead {
		d.Close()
	}
}

// ForgetAll stops every idle provider.
func (p *Pool) ForgetAll() { p.Evict(0) }

// Size returns the number of pooled providers.
func (p *Pool) Size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// Close stops every provider.
func (p *Pool) Close() {
	p.stopped.Do(func() { close(p.stop) })
	p.mu.Lock()
	entries := p.entries
	p.entries = map[string]*poolEntry{}
	p.mu.Unlock()
	for _, e := range entries {
		<-e.ready
		if e.prov != nil {
			e.prov.Close()
		}
	}
}
