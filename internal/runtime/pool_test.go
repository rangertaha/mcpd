package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

type fakeProv struct {
	tfplugin.Interface
	closed atomic.Bool
}

func (f *fakeProv) Close() { f.closed.Store(true) }

// Forget drops only the named plugin's providers: idle ones stop now,
// busy ones when released, and the next use starts a new one.
func TestPoolForget(t *testing.T) {
	ctx := context.Background()
	p := NewPool(nil, 0)
	defer p.Close()
	starts := map[string]int{}
	get := func(plugin, key string) (*fakeProv, func()) {
		prov, _, release, err := p.get(ctx, plugin, key, func(context.Context) (tfplugin.Interface, store.Plugin, error) {
			starts[key]++
			return &fakeProv{}, store.Plugin{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return prov.(*fakeProv), release
	}
	idleA, rel := get("a@1.0.0", "a1")
	rel()
	busyA, relBusy := get("a", "a2")
	other, relOther := get("b", "b1")
	relOther()

	p.Forget("a")
	if !idleA.closed.Load() {
		t.Error("idle provider of a not stopped")
	}
	if busyA.closed.Load() {
		t.Error("busy provider stopped while in use")
	}
	if other.closed.Load() {
		t.Error("provider of another plugin stopped")
	}
	if again, r := get("a", "a2"); again == busyA || starts["a2"] != 2 {
		t.Error("forgotten provider reused")
	} else {
		r()
	}
	relBusy()
	if !busyA.closed.Load() {
		t.Error("forgotten provider not stopped on release")
	}
}

// Only a definite settings change retires a pooled provider: a failed or
// cancelled fingerprint read keeps it, a gone plugin or a different
// fingerprint stops it (once its users release it).
func TestPoolEpoch(t *testing.T) {
	ctx := context.Background()
	p := NewPool(nil, 0)
	defer p.Close()
	var epoch atomic.Int64
	var fp atomic.Value
	var fpErr atomic.Value
	fp.Store("a")
	type box struct{ err error }
	fpErr.Store(box{})
	p.Epoch = func(context.Context) (int64, error) { return epoch.Load(), nil }
	p.Fingerprint = func(context.Context, string) (string, error) {
		if e := fpErr.Load().(box).err; e != nil {
			return "", e
		}
		return fp.Load().(string), nil
	}
	starts := 0
	get := func() (*fakeProv, func()) {
		prov, _, release, err := p.get(ctx, "x", "k", func(context.Context) (tfplugin.Interface, store.Plugin, error) {
			starts++
			return &fakeProv{}, store.Plugin{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return prov.(*fakeProv), release
	}
	first, rel := get()
	rel()
	// The epoch moves, the settings do not: same provider.
	epoch.Add(1)
	if again, r := get(); again != first || starts != 1 {
		t.Fatal("unchanged settings restarted the provider")
	} else {
		r()
	}
	// A read that fails is no answer: keep it.
	epoch.Add(1)
	fpErr.Store(box{context.Canceled})
	if again, r := get(); again != first || first.closed.Load() {
		t.Fatal("a failed fingerprint read dropped the provider")
	} else {
		r()
	}
	// Changed settings: a new provider; the old one stops when released.
	fpErr.Store(box{})
	fp.Store("b")
	busy, relBusy := get() // still checked against the old epoch: changed
	if busy == first || !first.closed.Load() || starts != 2 {
		t.Fatalf("changed settings kept the provider (starts %d)", starts)
	}
	epoch.Add(1)
	fpErr.Store(box{fmtErr(store.ErrNotFound)})
	if again, r := get(); again == busy {
		t.Fatal("a removed plugin's provider reused")
	} else {
		r()
	}
	if busy.closed.Load() {
		t.Fatal("stopped while in use")
	}
	relBusy()
	if !busy.closed.Load() {
		t.Fatal("retired provider not stopped on release")
	}
}

func fmtErr(err error) error { return fmt.Errorf("plugin %q: %w", "x", err) }

func TestChanged(t *testing.T) {
	for _, c := range []struct {
		fp, old   string
		err       error
		yes, sure bool
	}{
		{"a", "a", nil, false, true},
		{"b", "a", nil, true, true},
		{"", "a", fmtErr(store.ErrNotFound), true, true},
		{"", "a", context.Canceled, false, false},
		{"", "a", errors.New("database is locked"), false, false},
	} {
		if yes, sure := changed(c.fp, c.old, c.err); yes != c.yes || sure != c.sure {
			t.Errorf("changed(%q, %q, %v) = %v, %v", c.fp, c.old, c.err, yes, sure)
		}
	}
}

// Close stops every provider, including one retired while in use and one
// still starting, and refuses new ones: nothing started after Close is
// left running.
func TestPoolCloseStopsEverything(t *testing.T) {
	ctx := context.Background()
	p := NewPool(nil, 0)
	mk := func(gate chan struct{}) func(context.Context) (tfplugin.Interface, store.Plugin, error) {
		return func(context.Context) (tfplugin.Interface, store.Plugin, error) {
			if gate != nil {
				<-gate
			}
			return &fakeProv{}, store.Plugin{}, nil
		}
	}
	pooled, _, relPooled, err := p.get(ctx, "a", "a1", mk(nil))
	if err != nil {
		t.Fatal(err)
	}
	busy, _, relBusy, err := p.get(ctx, "b", "b1", mk(nil))
	if err != nil {
		t.Fatal(err)
	}
	p.Forget("b") // retired, still in use

	gate := make(chan struct{})
	started := make(chan tfplugin.Interface, 1)
	go func() { // starting when Close begins
		prov, _, rel, err := p.get(ctx, "c", "c1", mk(gate))
		if err == nil {
			rel()
		}
		started <- prov
	}()
	for p.Size() < 2 { // a1 and c1 pooled (b1 retired)
		time.Sleep(time.Millisecond)
	}
	closed := make(chan struct{})
	go func() { p.Close(); close(closed) }()
	close(gate)
	<-closed
	if prov := <-started; prov != nil && !prov.(*fakeProv).closed.Load() {
		t.Error("provider that was starting at Close left running")
	}
	if !pooled.(*fakeProv).closed.Load() || !busy.(*fakeProv).closed.Load() {
		t.Errorf("Close left providers running: pooled %v, retired in use %v", pooled.(*fakeProv).closed.Load(), busy.(*fakeProv).closed.Load())
	}
	relPooled()
	relBusy()
	if _, _, _, err := p.get(ctx, "d", "d1", mk(nil)); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("get after Close: %v", err)
	}
}

// A provider forgotten while starting whose start then fails leaves
// nothing behind in the pool.
func TestPoolForgetFailedStart(t *testing.T) {
	ctx := context.Background()
	p := NewPool(nil, 0)
	defer p.Close()
	gate := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, _, err := p.get(ctx, "a", "a1", func(context.Context) (tfplugin.Interface, store.Plugin, error) {
			<-gate
			return nil, store.Plugin{}, errors.New("start failed")
		})
		done <- err
	}()
	for p.Size() == 0 {
		time.Sleep(time.Millisecond)
	}
	p.Forget("a")
	close(gate)
	if err := <-done; err == nil {
		t.Fatal("failed start reported success")
	}
	p.mu.Lock()
	n := len(p.retired)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d retired entries left after a failed start", n)
	}
}
