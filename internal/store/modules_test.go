package store

import (
	"context"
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
	uses := func(mods ...string) string {
		parts := make([]string, len(mods))
		for i, m := range mods {
			parts[i] = `"` + m + `":{"plan":"` + m + `"}`
		}
		return `{"modules":{` + strings.Join(parts, ",") + `}}`
	}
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

// A database made before plan_modules is filled from its specs on open.
func TestModuleUsersBackfill(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "c", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePlan(ctx, Plan{Name: "a", Spec: `{"modules":{"m":{"plan":"c"}}}`}); err != nil {
		t.Fatal(err)
	}
	// As an older database: no rows, no backfill mark.
	s.db.Exec("DELETE FROM plan_modules")
	s.db.Exec("DELETE FROM counters WHERE name = ?", modulesBackfill)
	if err := s.backfillModules(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ModuleUsers(ctx, "c"); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("after backfill: %v", got)
	}
}
