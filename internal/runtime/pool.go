package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// ErrPoolClosed is returned for providers asked of a closed pool.
var ErrPoolClosed = errors.New("provider pool is closed (mcpd is shutting down)")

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
	retired map[*poolEntry]bool // out of entries but still running: in use or starting
	closed  bool                // Close was called: no new providers
	stop    chan struct{}
	stopped sync.Once

	// Epoch and Fingerprint, if both set, retire providers whose settings
	// changed in any process sharing the database: Epoch changes whenever
	// a secret or plugin does, and Fingerprint hashes what a plugin would
	// be started with now (env secrets included). A provider holding a
	// rotated or revoked secret, or a disabled or reconfigured plugin's
	// provider, is not handed out again.
	Epoch       func(context.Context) (int64, error)
	Fingerprint func(ctx context.Context, plugin string) (string, error)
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
	epoch    int64  // Epoch when its settings were read
	fp       string // Fingerprint of those settings
}

// NewPool returns a pool. Providers unused for idle are stopped; zero
// keeps them until Close.
func NewPool(start Starter, idle time.Duration) *Pool {
	p := &Pool{start: start, idle: idle, entries: map[string]*poolEntry{}, retired: map[*poolEntry]bool{}, stop: make(chan struct{})}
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

func (p *Pool) watching() bool { return p.Epoch != nil && p.Fingerprint != nil }

// current reports whether ready entry e (read at epoch had) may still be
// handed out; if its plugin's settings changed it is retired.
func (p *Pool) current(ctx context.Context, key string, e *poolEntry, had int64) bool {
	now, err := p.Epoch(ctx)
	if err != nil || now == had {
		return true
	}
	fp, err := p.Fingerprint(ctx, e.name)
	p.mu.Lock()
	if p.entries[key] != e {
		p.mu.Unlock()
		return false
	}
	yes, sure := changed(fp, e.fp, err)
	if !sure {
		p.mu.Unlock()
		return true // could not tell: keep it, check again next time
	}
	if !yes {
		if e.epoch < now {
			e.epoch = now
		}
		p.mu.Unlock()
		return true
	}
	delete(p.entries, key)
	e.stale = true
	var dead tfplugin.Interface
	if e.users == 0 {
		dead, e.prov = e.prov, nil
	} else {
		p.retired[e] = true
	}
	p.mu.Unlock()
	if dead != nil {
		dead.Close()
	}
	return false
}

func (p *Pool) get(ctx context.Context, plugin, key string, create func(context.Context) (tfplugin.Interface, store.Plugin, error)) (tfplugin.Interface, store.Plugin, func(), error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, store.Plugin{}, nil, ErrPoolClosed
	}
	e, ok := p.entries[key]
	for ok && p.watching() && e.isReady() && e.err == nil {
		had := e.epoch
		p.mu.Unlock()
		fresh := p.current(ctx, key, e, had)
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, store.Plugin{}, nil, ErrPoolClosed
		}
		if fresh && p.entries[key] == e {
			break
		}
		e, ok = p.entries[key]
	}
	if !ok {
		e = &poolEntry{ready: make(chan struct{}), name: plugin}
		p.entries[key] = e
		go func() {
			bg := context.WithoutCancel(ctx)
			// Read before starting: a change made while it starts leaves
			// an old epoch, so the next use checks it again.
			var epoch int64
			var fp string
			if p.watching() {
				epoch, _ = p.Epoch(bg)
				fp, _ = p.Fingerprint(bg, plugin)
			}
			// Started outside the caller's context: the process outlives it.
			prov, pl, err := create(bg)
			p.mu.Lock()
			// Forgotten while starting with no one waiting, or started
			// after Close: no one else will stop it, and no one gets it.
			orphan := (e.stale && e.users == 0 || p.closed) && prov != nil
			e.plugin, e.err = pl, err
			e.epoch, e.fp = epoch, fp
			if orphan {
				delete(p.retired, e)
				if p.closed {
					e.err = ErrPoolClosed
				}
			} else {
				e.prov = prov
			}
			close(e.ready)
			p.mu.Unlock()
			if orphan {
				prov.Close()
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
	p.mu.Lock()
	prov, pl, err := e.prov, e.plugin, e.err
	if err == nil && prov == nil { // stopped by Close since it was ready
		err = ErrPoolClosed
	}
	if err != nil {
		if p.entries[key] == e {
			delete(p.entries, key) // retry on next use
		}
		e.users--
		if e.users == 0 {
			delete(p.retired, e) // forgotten while starting, and it failed
		}
		p.mu.Unlock()
		return nil, pl, nil, err
	}
	p.mu.Unlock()
	var once sync.Once
	return prov, pl, func() { once.Do(func() { p.release(key, e) }) }, nil
}

func (e *poolEntry) isReady() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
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
			delete(p.retired, e)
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
			} else if e.prov != nil {
				p.retired[e] = true
			}
		default: // still starting: stopped when it is ready, if unused
			p.retired[e] = true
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

// Close stops every provider, pooled or retired but still in use, and
// refuses new ones: a run still going gets ErrPoolClosed at its next
// provider instead of starting one nothing would stop.
func (p *Pool) Close() {
	p.stopped.Do(func() { close(p.stop) })
	p.mu.Lock()
	p.closed = true
	all := make([]*poolEntry, 0, len(p.entries)+len(p.retired))
	for _, e := range p.entries {
		all = append(all, e)
	}
	for e := range p.retired {
		all = append(all, e)
	}
	p.entries = map[string]*poolEntry{}
	p.retired = map[*poolEntry]bool{}
	p.mu.Unlock()
	for _, e := range all {
		<-e.ready
		p.mu.Lock()
		dead := e.prov
		e.prov = nil
		p.mu.Unlock()
		if dead != nil {
			dead.Close()
		}
	}
}
