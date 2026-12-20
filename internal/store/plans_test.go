package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// A failed check writes nothing, and the check reads through the write's
// transaction.
func TestSavePlanChecked(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	no := errors.New("no")
	if err := s.SavePlanChecked(ctx, Plan{Name: "p", Spec: "{}"}, true, 0, func(*Store) error { return no }); !errors.Is(err, no) {
		t.Fatal(err)
	}
	if _, err := s.GetPlan(ctx, "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("written after a failed check: %v", err)
	}
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	err := s.SavePlanChecked(ctx, Plan{Name: "p", Spec: `{"x":1}`}, false, 1, func(ts *Store) error {
		p, err := ts.GetPlan(ctx, "p")
		if err == nil && p.Version != 1 {
			err = fmt.Errorf("version %d", p.Version)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetPlan(ctx, "p"); p.Version != 2 || p.Spec != `{"x":1}` {
		t.Fatalf("%+v", p)
	}
	if err := s.SavePlanChecked(ctx, Plan{Name: "p", Spec: "{}"}, false, 1, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
}

// Every Store method that creates or deletes a plan, or changes its spec
// (what module expansion reads), bumps PlanCounter, so saves checked in
// SavePlanChecked serialise with it. Every exported method must be
// classified here: a new one fails until it is.
func TestPlanWritesBumpCounter(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	counter := func() int64 {
		var v int64
		s.db.Raw("SELECT COALESCE(MAX(value), 0) FROM counters WHERE name = ?", PlanCounter).Scan(&v)
		return v
	}
	mk := func(name, spec string) {
		t.Helper()
		if err := s.CreatePlan(ctx, Plan{Name: name, Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	// Each writer, run against a plan it can change.
	writers := map[string]func() error{
		"CreatePlan":      func() error { return s.CreatePlan(ctx, Plan{Name: "c1", Spec: "{}"}) },
		"UpdatePlan":      func() error { mk("u1", "{}"); return s.UpdatePlan(ctx, Plan{Name: "u1", Spec: `{"a":1}`}) },
		"UpdatePlanIf":    func() error { mk("u2", "{}"); return s.UpdatePlanIf(ctx, Plan{Name: "u2", Spec: `{"a":1}`}, 1) },
		"SavePlanChecked": func() error { return s.SavePlanChecked(ctx, Plan{Name: "c2", Spec: "{}"}, true, 0, nil) },
		"DeletePlan":      func() error { mk("d1", "{}"); return s.DeletePlan(ctx, "d1") },
		"DeleteUnmanagedPlan": func() error {
			mk("d2", "{}")
			_, err := s.DeleteUnmanagedPlan(ctx, "d2", false)
			return err
		},
		"DeletePlaceholder": func() error { mk("d3", "{}"); return s.DeletePlaceholder(ctx, "d3") },
		"SwapSpec":          func() error { mk("s1", "{}"); return s.SwapSpec(ctx, "s1", "{}", `{"a":1}`) },
		"MigrateSpecs": func() error {
			mk("b1", "{}")
			s.db.Exec("DELETE FROM counters WHERE name = ?", specMigration)
			_, err := s.MigrateSpecs(ctx)
			return err
		},
		"SwapSpecLocked": func() error {
			mk("s2", "{}")
			if err := s.LockPlan(ctx, "s2", 7); err != nil {
				return err
			}
			return s.SwapSpecLocked(ctx, "s2", 7, "{}", `{"a":1}`)
		},
	}
	// Methods that do not create or delete plans or change their spec:
	// reads, other tables, and the plan columns expansion never reads
	// (status, outputs, the run lock).
	others := map[string]bool{}
	for _, n := range strings.Fields(`AddChange Changes ClearDeposed Close Commit DeleteCatalogs DeleteEntry
		DeleteForwardSet DeleteLocks DeletePlugin DeleteProfile DeleteResource DeleteSecret DropPluginRecord Edges
		EntryHistory FindRuns FinishRun ForwardSets GetCatalog GetEntry GetForwardSet GetLock GetPlan GetPlugin
		GetProfile GetResource GetRun Heartbeat History Interrupted ListEntries ListPlugins ListRuns ListSecrets
		LockedVersions LockPlan Locks PlanOutputs PlansWithPrefix Profiles ProviderDecl Prune PutCatalog PutEntry
		PutForwardSet PutLock PutPlugin PutProfile PutResource PutSecret PutSecretBy RenamePlugin Resources
		ResourcesOfType Runs SealedSecret ModuleUsers SearchPlans SetEdges SetPlanOutputs SetPlanStatus SetProtected
		SettingsEpoch StartRun Unlock UnlockPlan UnreadablePlans Views Walk`) {
		others[n] = true
	}
	typ := reflect.TypeOf(s)
	for i := range typ.NumMethod() {
		n := typ.Method(i).Name
		if _, ok := writers[n]; !ok && !others[n] {
			t.Errorf("Store.%s is not classified: add it to writers (if it creates or deletes a plan or changes its spec; it must bump PlanCounter) or to others", n)
		}
		if _, ok := writers[n]; ok && others[n] {
			t.Errorf("Store.%s is in both lists", n)
		}
	}
	for n := range writers {
		if _, ok := typ.MethodByName(n); !ok {
			t.Errorf("writers lists %s, which Store no longer has", n)
		}
	}
	for n, w := range writers {
		before := counter()
		if err := w(); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		// The setup's CreatePlan bumps once; the method itself must too.
		want := before + 1
		if n != "CreatePlan" && n != "SavePlanChecked" {
			want++
		}
		if got := counter(); got < want {
			t.Errorf("%s did not bump %s (%d -> %d)", n, PlanCounter, before, got)
		}
	}
}
