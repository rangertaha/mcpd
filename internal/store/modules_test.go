package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// plan_modules follows every write that changes a spec, and the users of
// a plan are an indexed lookup, not a parse of every plan.
func TestModuleUsers(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	users := func(name string) []string {
		t.Helper()
		u, err := s.ModuleUsers(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	uses := usesSpec
	for _, p := range []Plan{{Name: "c", Spec: "{}"}, {Name: "d", Spec: "{}"}, {Name: "a", Spec: uses("c")}, {Name: "b", Spec: uses("c", "d")}} {
		if err := s.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := users("c"); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("users of c: %v", got)
	}
	if err := s.UpdatePlan(ctx, Plan{Name: "a", Spec: uses("d")}); err != nil {
		t.Fatal(err)
	}
	if got := users("c"); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("after update: %v", got)
	}
	if err := s.SwapSpec(ctx, "b", uses("c", "d"), "{}"); err != nil {
		t.Fatal(err)
	}
	if got := users("d"); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("after swap: %v", got)
	}
	if err := s.DeletePlan(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := users("d"); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}
	// The lookup searches the index.
	var plan []struct{ Detail string }
	s.db.Raw("EXPLAIN QUERY PLAN SELECT plan FROM plan_modules WHERE module = ? AND plan <> ?", "c", "c").Scan(&plan)
	if len(plan) == 0 || !strings.Contains(plan[0].Detail, "USING") {
		t.Fatalf("plan_modules lookup is not indexed: %+v", plan)
	}
}

// MigrateSpecs, once, rewrites specs an older parser saved (a new
// version, a "migrate" change row with the original text), rebuilds
// plan_modules for every readable spec, marks the rest unreadable and
// lists them on every call.
func TestMigrateSpecs(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, p := range []Plan{{Name: "c", Spec: "{}"}, {Name: "a", Spec: usesSpec("c")}} {
		if err := s.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	uses := usesSpec("c")
	// As an older database: no rows, no migration mark, an old-form spec
	// and one that can't be read.
	s.db.Exec("DELETE FROM plan_modules")
	s.db.Exec("DELETE FROM counters WHERE name = ?", specMigration)
	s.db.Exec("INSERT INTO plans (name, spec, version) VALUES ('old', ?, 3)", "old:"+uses)
	s.db.Exec("INSERT INTO plans (name, spec) VALUES ('bad', 'unreadable')")
	res, err := s.MigrateSpecs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Rewritten, []string{"old"}) || !slices.Equal(res.Unreadable, []string{"bad"}) {
		t.Fatalf("migration: %+v", res)
	}
	if got, _ := s.ModuleUsers(ctx, "c"); !slices.Equal(got, []string{"a", "old"}) {
		t.Fatalf("users after migration: %v", got)
	}
	p, err := s.GetPlan(ctx, "old")
	if err != nil || p.Spec != uses || p.Version != 4 || p.Unreadable {
		t.Fatalf("rewritten plan: %+v %v", p, err)
	}
	hist, _, err := s.History(ctx, ChangeFilter{Plan: "old", Address: "plan", Limit: 10})
	if err != nil || len(hist) != 1 || hist[0].Action != "migrate" || !strings.Contains(string(hist[0].Before), "old:uses:c") {
		t.Fatalf("migration history: %+v %v", hist, err)
	}
	// Once only, but unreadable plans are reported every time.
	res, err = s.MigrateSpecs(ctx)
	if err != nil || len(res.Rewritten) != 0 || !slices.Equal(res.Unreadable, []string{"bad"}) {
		t.Fatalf("second run: %+v %v", res, err)
	}
	// A valid save of the unreadable plan clears the mark.
	if err := s.UpdatePlan(ctx, Plan{Name: "bad", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	if bad, _ := s.UnreadablePlans(ctx); len(bad) != 0 {
		t.Fatalf("still unreadable after a fix: %v", bad)
	}
}

// Writes fail closed: a spec whose modules cannot be read is refused, and
// so is any spec when no parser is set, instead of recording no users.
func TestSpecWritesFailClosed(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "a", Spec: "unreadable"}); err == nil {
		t.Fatal("unreadable spec saved")
	}
	if _, err := s.GetPlan(ctx, "a"); err == nil {
		t.Fatal("unreadable spec stored")
	}
	s.ModulesOf = nil
	if err := s.CreatePlan(ctx, Plan{Name: "b", Spec: "{}"}); !errors.Is(err, ErrNoParser) {
		t.Fatalf("no parser: %v", err)
	}
	if _, err := s.MigrateSpecs(ctx); !errors.Is(err, ErrNoParser) {
		t.Fatalf("migration without parser: %v", err)
	}
}
