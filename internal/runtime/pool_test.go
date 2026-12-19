package runtime

import (
	"context"
	"sync/atomic"
	"testing"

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
