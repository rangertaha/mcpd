package runtime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/policy"
)

// The active set: output is scrubbed against every value the vault
// handed out. A replaced or deleted value stays until the runs in
// progress when it changed end, plus RetireAfter, then drops out.
func TestActiveSetRetirement(t *testing.T) {
	v, _ := vault(t)
	now := time.Unix(1_000_000, 0)
	v.now = func() time.Time { return now }
	ctx := actor.With(context.Background(), actor.DefaultAgent)
	use := policy.Use{Requester: actor.DefaultAgent, Author: actor.DefaultAgent, Sink: policy.SinkPluginEnv, SetBy: actor.DefaultAgent, Plugin: "db"}
	has := func(val string) bool { return slices.Contains(v.Active(), val) }

	if err := v.Set(ctx, "db", "pw", "first-value", ""); err != nil {
		t.Fatal(err)
	}
	if has("first-value") {
		t.Fatal("a value never handed out is in the active set")
	}
	if got, err := v.Resolve(ctx, use, "pw"); err != nil || got != "first-value" {
		t.Fatalf("resolve: %q %v", got, err)
	}
	if !has("first-value") {
		t.Fatal("a value handed out is not scrubbed")
	}

	// Rotated while a run is in progress: kept until it ends, plus an hour.
	release := v.Hold()
	if err := v.Set(ctx, "db", "pw", "second-value", ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * RetireAfter)
	if !has("first-value") {
		t.Fatal("rotated value dropped while a run that used it is in progress")
	}
	release()
	now = now.Add(RetireAfter - time.Second)
	if !has("first-value") {
		t.Fatal("rotated value dropped before the hour after its run ended")
	}
	now = now.Add(time.Second)
	if has("first-value") {
		t.Fatal("rotated value kept past the hour after its run ended")
	}

	// Deleted with no run in progress: kept for the hour, then dropped.
	if _, err := v.Resolve(ctx, use, "pw"); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete(ctx, "db", "pw"); err != nil {
		t.Fatal(err)
	}
	if !has("second-value") {
		t.Fatal("deleted value dropped at once")
	}
	now = now.Add(RetireAfter)
	if has("second-value") {
		t.Fatal("deleted value kept past the hour")
	}
	if n := len(v.Active()); n != 0 {
		t.Fatalf("active set not empty: %d", n)
	}
}
