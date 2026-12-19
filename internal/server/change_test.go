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
	if _, err := ch.Commit(ctx); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("stale commit: %v", err)
	}
	if b, _ := os.ReadFile(f); string(b) != "three" {
		t.Fatalf("content %q", b)
	}
}
