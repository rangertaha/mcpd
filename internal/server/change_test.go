package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/catalog"
)

// A planned change is not saved until it is committed, and a commit is
// refused if the resource changed in between.
func TestChangeSavedOnlyOnCommit(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	f := filepath.Join(t.TempDir(), "f")
	req := func(content string) app.ResourceRequest {
		return app.ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_file", Name: "f", Attrs: map[string]any{"filename": f, "content": content}}
	}
	name := app.ResourcePlanName("mcpdtest", "mcpdtest_file", "f")

	// Create, cancelled: nothing is left behind.
	ch, err := a.ResourceChange(ctx, catalog.VerbCreate, req("one"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.GetPlan(ctx, name); err == nil {
		t.Fatal("a cancelled create left its plan")
	}
	ch, _ = a.ResourceChange(ctx, catalog.VerbCreate, req("one"))
	if _, err := ch.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	saved, _ := a.Store.GetPlan(ctx, name)

	// Update, planned but not committed: the stored spec is unchanged.
	ch, err = a.ResourceChange(ctx, catalog.VerbUpdate, req("two"))
	if err != nil {
		t.Fatal(err)
	}
	if cur, _ := a.Store.GetPlan(ctx, name); cur.Spec != saved.Spec {
		t.Fatal("an unconfirmed update was saved")
	}
	// Someone else changes it meanwhile: this commit is refused.
	other, _ := a.ResourceChange(ctx, catalog.VerbUpdate, req("three"))
	if _, err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Commit(ctx); err == nil || !strings.Contains(err.Error(), "since this plan was made") {
		t.Fatalf("stale commit: %v", err)
	}
	if b, _ := os.ReadFile(f); string(b) != "three" {
		t.Fatalf("content %q", b)
	}
}

// A commit is refused while a run holds the plan, and leaves the spec as
// it was.
func TestChangeRefusedWhileLocked(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	f := filepath.Join(t.TempDir(), "f")
	req := func(content string) app.ResourceRequest {
		return app.ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_file", Name: "f", Attrs: map[string]any{"filename": f, "content": content}}
	}
	name := app.ResourcePlanName("mcpdtest", "mcpdtest_file", "f")
	ch, _ := a.ResourceChange(ctx, catalog.VerbCreate, req("one"))
	if _, err := ch.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	saved, _ := a.Store.GetPlan(ctx, name)
	ch, err := a.ResourceChange(ctx, catalog.VerbUpdate, req("two"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.LockPlan(ctx, name, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Commit(ctx); err == nil {
		t.Fatal("commit while locked succeeded")
	}
	if cur, _ := a.Store.GetPlan(ctx, name); cur.Spec != saved.Spec {
		t.Fatal("spec saved although the commit was refused")
	}
}

// A create that fails part way keeps its spec and its tainted object, so
// the next attempt replaces the object instead of losing track of it.
func TestFailedCreateKeepsSpec(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	f := filepath.Join(t.TempDir(), "f")
	req := app.ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_file", Name: "f", Attrs: map[string]any{"filename": f, "content": "partial-fail"}}
	name := app.ResourcePlanName("mcpdtest", "mcpdtest_file", "f")
	ch, err := a.ResourceChange(ctx, catalog.VerbCreate, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Commit(ctx); err == nil {
		t.Fatal("failed create reported ok")
	}
	p, err := a.Store.GetPlan(ctx, name)
	if err != nil || p.Spec == "{}" {
		t.Fatalf("spec reverted after a partial create: %v %q", err, p.Spec)
	}
	if r, err := a.Store.GetResource(ctx, name, "resource.f"); err != nil || !r.Tainted {
		t.Fatalf("partial object not tracked: %v %+v", err, r)
	}
}

// A commit that loses the race to an identical change made meanwhile
// leaves that change's spec alone.
func TestLostCommitKeepsOthersSpec(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	f := filepath.Join(t.TempDir(), "f")
	req := app.ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_file", Name: "f", Attrs: map[string]any{"filename": f, "content": "hi"}}
	name := app.ResourcePlanName("mcpdtest", "mcpdtest_file", "f")
	waiting, err := a.ResourceChange(ctx, catalog.VerbCreate, req) // at the prompt
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.ResourceChange(ctx, catalog.VerbCreate, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := waiting.Commit(ctx); err == nil {
		t.Fatal("stale commit reported ok")
	}
	p, err := a.Store.GetPlan(ctx, name)
	if err != nil || p.Spec == "{}" {
		t.Fatalf("stale commit reverted the other change's spec: %v %q", err, p.Spec)
	}
	if _, err := a.Store.GetResource(ctx, name, "resource.f"); err != nil {
		t.Fatalf("resource lost: %v", err)
	}
}
