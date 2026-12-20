package app

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/rangertaha/mcpd/internal/store"
)

// A database made before plan_modules has its users filled in when it
// is opened, from the specs as the engine reads them.
func TestOpenBackfillsOldDatabase(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	a := openAt(t, base)
	for name, spec := range map[string]string{
		"c": `{"inputs":{"name":{"type":"string"}}}`,
	} {
		if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: name, Spec: json.RawMessage(spec), Mode: SaveCreate}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: "a", Mode: SaveCreate,
		Spec: json.RawMessage(`{"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`)}); err != nil {
		t.Fatal(err)
	}
	a.Close()

	// Make it an older database: no plan_modules table, no backfill mark.
	db, err := gorm.Open(sqlite.Open(filepath.Join(base, "s", "mcpd.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TABLE plan_modules", "DELETE FROM counters WHERE name = 'plan_modules_v1'"} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if d, err := db.DB(); err == nil {
		d.Close()
	}

	a = openAt(t, base)
	if got, err := a.Store.ModuleUsers(ctx, "c"); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("users after open: %v %v", got, err)
	}
	_, err = a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Spec: json.RawMessage(`{}`), Mode: SaveUpdate})
	if !errors.Is(err, ErrBreaksUsers) {
		t.Fatalf("breaking update after upgrade: %v", err)
	}
}

// A background run uses the version its save wrote even though it starts
// later: a change saved before it starts is refused, not run.
func TestRunPlanBackgroundRefusesLaterVersion(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	spec := func(v string) json.RawMessage { return json.RawMessage(`{"outputs":{"o":{"value":"` + v + `"}}}`) }
	afterRunSave = func() {
		if err := a.Store.UpdatePlan(ctx, store.Plan{Name: "p", Spec: string(spec("theirs"))}); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterRunSave = nil }()
	res, err := a.RunPlan(ctx, DefaultAgent, RunPlanRequest{Name: "p", Action: "apply", Spec: spec("ours"), Queue: true, Background: true})
	if err != nil || res.Job == nil {
		t.Fatalf("submit: %+v %v", res, err)
	}
	rep, err := a.Runs.Wait(ctx, res.Job.ID)
	if !errors.Is(err, store.ErrPlanChanged) {
		var outs any
		if rep != nil {
			outs = rep.Outputs
		}
		t.Fatalf("background run after a concurrent update: %v (outputs %v)", err, outs)
	}
}
