package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/paths"
	"github.com/rangertaha/mcpd/internal/store"
	"gorm.io/gorm"
)

// An older binary stored specs byte for byte, trailing data and
// duplicate keys included, and ran the first JSON value. Opening that
// database rewrites each such spec to what it ran (a new version, its
// module uses recorded); a spec that can't be kept that way is listed,
// and plan updates and deletes fail closed until it is fixed, unless a
// person forces them.
func TestOpenMigratesOldSpecs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	a := openAt(t, base)
	if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: "c", Mode: SaveCreate,
		Spec: json.RawMessage(`{"inputs":{"name":{"type":"string"}}}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: "other", Mode: SaveCreate, Spec: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a.Close()

	old := map[string]string{
		// Trailing data: the old binary ran the first value.
		"trail": `{"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}} {"modules":{}}`,
		// Case-different duplicates: encoding/json merged both maps.
		"dup": `{"modules":{"z":{"plan":"c","inputs":{"name":"y"}}},"Modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`,
		// The old binary could not read this either.
		"bad": `{"modulez":{}} x`,
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(base, "s", "mcpd.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for name, spec := range old {
		if err := db.Exec("INSERT INTO plans (name, spec, version) VALUES (?, ?, 2)", name, spec).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("DELETE FROM counters WHERE name = 'plan_specs_v1'").Error; err != nil {
		t.Fatal(err)
	}
	if d, err := db.DB(); err == nil {
		d.Close()
	}

	var logs bytes.Buffer
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	a, err = Open(ctx, paths.Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s"),
		Cache: filepath.Join(base, "k"), Runtime: filepath.Join(base, "r")}, Options{Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !strings.Contains(logs.String(), "count=2") || !strings.Contains(logs.String(), "plans=bad") {
		t.Fatalf("open did not report the migration:\n%s", logs.String())
	}

	for _, name := range []string{"trail", "dup"} {
		p, err := a.Store.GetPlan(ctx, name)
		if err != nil || p.Version != 3 || p.Unreadable {
			t.Fatalf("%s: %+v %v", name, p, err)
		}
		if _, err := engine.Parse([]byte(p.Spec)); err != nil {
			t.Fatalf("%s does not parse strictly after migration: %v\n%s", name, err, p.Spec)
		}
		hist, _, err := a.Store.History(ctx, store.ChangeFilter{Plan: name, Address: "plan"})
		if err != nil || len(hist) != 1 || hist[0].Action != "migrate" {
			t.Fatalf("%s history: %+v %v", name, hist, err)
		}
	}
	// What the old decoder merged is kept: dup uses both modules.
	if p, _ := a.Store.GetPlan(ctx, "dup"); !strings.Contains(p.Spec, `"z"`) || !strings.Contains(p.Spec, `"m"`) {
		t.Fatalf("dup lost a module: %s", p.Spec)
	}
	if got, err := a.Store.ModuleUsers(ctx, "c"); err != nil || !slices.Equal(got, []string{"dup", "trail"}) {
		t.Fatalf("module uses after migration: %v %v", got, err)
	}
	if bad, err := a.UnreadablePlans(ctx); err != nil || !slices.Equal(bad, []string{"bad"}) {
		t.Fatalf("unreadable: %v %v", bad, err)
	}

	// Fail closed while "bad" stays unreadable.
	upd := SavePlanRequest{Name: "other", Spec: json.RawMessage(`{"description":"x"}`), Mode: SaveUpdate}
	if _, err := a.SavePlan(ctx, DefaultAgent, upd); !errors.Is(err, store.ErrUnreadableSpecs) {
		t.Fatalf("agent update: %v", err)
	}
	upd.Force = true
	if _, err := a.SavePlan(ctx, DefaultAgent, upd); !errors.Is(err, store.ErrUnreadableSpecs) {
		t.Fatalf("agent forced update: %v", err)
	}
	if _, err := a.DeletePlan(ctx, DefaultAgent, "other", true); !errors.Is(err, store.ErrUnreadableSpecs) {
		t.Fatalf("agent forced delete: %v", err)
	}
	upd.Force = false
	if _, err := a.SavePlan(ctx, LocalPerson(), upd); !errors.Is(err, store.ErrUnreadableSpecs) {
		t.Fatalf("person update without force: %v", err)
	}
	upd.Force = true
	if _, err := a.SavePlan(ctx, LocalPerson(), upd); err != nil {
		t.Fatalf("person forced update: %v", err)
	}
	// The unreadable plan itself may be fixed, which lifts the block.
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "bad", Spec: json.RawMessage(`{}`), Mode: SaveUpdate}); err != nil {
		t.Fatalf("fixing the unreadable plan: %v", err)
	}
	if bad, _ := a.UnreadablePlans(ctx); len(bad) != 0 {
		t.Fatalf("still unreadable: %v", bad)
	}
	// Migrated plans count as users: a breaking module update is refused.
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Spec: json.RawMessage(`{}`), Mode: SaveUpdate}); !errors.Is(err, ErrBreaksUsers) {
		t.Fatalf("breaking update of a module migrated plans use: %v", err)
	}
	if _, err := a.DeletePlan(ctx, DefaultAgent, "c", false); !errors.Is(err, ErrUsedAsModule) {
		t.Fatalf("deleting a module migrated plans use: %v", err)
	}
}
