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

// BackfillModules fills plan_modules for a database made before it,
// through ModulesOf; a spec it cannot read records nothing and does not
// stop the others.
func TestModuleUsersBackfill(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, p := range []Plan{{Name: "c", Spec: "{}"}, {Name: "a", Spec: usesSpec("c")}} {
		if err := s.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// As an older database: no rows, no backfill mark, one bad spec.
	s.db.Exec("DELETE FROM plan_modules")
	s.db.Exec("DELETE FROM counters WHERE name = ?", modulesBackfill)
	s.db.Exec("INSERT INTO plans (name, spec) VALUES ('bad', 'unreadable')")
	if err := s.BackfillModules(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ModuleUsers(ctx, "c"); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("after backfill: %v", got)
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
	if err := s.BackfillModules(ctx); !errors.Is(err, ErrNoParser) {
		t.Fatalf("backfill without parser: %v", err)
	}
}
