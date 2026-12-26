package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// In read-only mode SavePlan refuses agents itself, whichever front end
// calls it; people may still save.
func TestSavePlanReadOnlyRefusesAgents(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	a.Config.ReadOnly = true
	req := SavePlanRequest{Name: "p", Spec: json.RawMessage(`{}`), Mode: SaveCreate}
	if _, err := a.SavePlan(ctx, DefaultAgent, req); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("agent in read-only mode: %v", err)
	}
	if _, err := a.Store.GetPlan(ctx, "p"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused save wrote the plan: %v", err)
	}
	if _, err := a.SavePlan(ctx, LocalPerson(), req); err != nil {
		t.Fatalf("person in read-only mode: %v", err)
	}
	if _, err := a.ValidatePlan(ctx, DefaultAgent, req.Spec); err != nil {
		t.Fatalf("validating changes nothing: %v", err)
	}
}

func TestSavePlanModes(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	save := func(r SavePlanRequest) (SavePlanResult, error) { return a.SavePlan(ctx, DefaultAgent, r) }
	spec := func(s string) json.RawMessage { return json.RawMessage(s) }

	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: SaveUpdate}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update of a missing plan: %v", err)
	}
	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: SaveUpsert, IfVersion: 3}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("upsert expecting a version of a missing plan: %v", err)
	}
	r, err := save(SavePlanRequest{Name: "p", Spec: spec(`{"description":"from spec"}`), Mode: SaveUpsert})
	if err != nil || !r.Created || r.Version == 0 || !r.Valid {
		t.Fatalf("upsert creates: %+v %v", r, err)
	}
	if p, _ := a.Store.GetPlan(ctx, "p"); p.Description != "from spec" {
		t.Fatalf("description %q, want the spec's", p.Description)
	}
	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: SaveCreate}); err == nil {
		t.Fatal("create over an existing plan")
	}
	// No description given and none in the spec: the plan keeps its own.
	r2, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: SaveUpdate, IfVersion: r.Version})
	if err != nil || r2.Created || r2.Version != r.Version+1 {
		t.Fatalf("update: %+v %v", r2, err)
	}
	if p, _ := a.Store.GetPlan(ctx, "p"); p.Description != "from spec" {
		t.Fatalf("description %q after an update without one", p.Description)
	}
	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: SaveUpdate, IfVersion: r.Version}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{}`), Mode: "replace"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
	// A module leading back to the plan is a cycle, whatever the mode.
	if _, err := save(SavePlanRequest{Name: "p", Spec: spec(`{"modules":{"m":{"plan":"p"}}}`), Mode: SaveUpdate}); err == nil {
		t.Fatal("self-use saved")
	}
}

// A refused save is ErrBreaksUsers with the engine's reason; how to
// override is for each front end to say.
func TestSavePlanBreaksUsersTyped(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	in := json.RawMessage(`{"inputs":{"name":{"type":"string"}}}`)
	for _, r := range []SavePlanRequest{
		{Name: "c", Spec: in, Mode: SaveCreate},
		{Name: "b", Spec: json.RawMessage(`{"modules":{"c":{"plan":"c","inputs":{"name":"x"}}}}`), Mode: SaveCreate},
	} {
		if _, err := a.SavePlan(ctx, DefaultAgent, r); err != nil {
			t.Fatal(err)
		}
	}
	breaking := SavePlanRequest{Name: "c", Spec: json.RawMessage(`{}`), Mode: SaveUpdate}
	_, err := a.SavePlan(ctx, DefaultAgent, breaking)
	if !errors.Is(err, ErrBreaksUsers) || !strings.Contains(err.Error(), "would break plan b") {
		t.Fatalf("breaking update: %v", err)
	}
	if strings.Contains(err.Error(), "force") {
		t.Fatalf("the core names a front end's override: %v", err)
	}
	breaking.Force = true
	if _, err := a.SavePlan(ctx, LocalPerson(), breaking); err != nil {
		t.Fatalf("forced: %v", err)
	}
}

// A save that lands between another save's checks and its write is not
// overwritten unchecked: with no version given, the second save checks
// again against what it now replaces; with a version given, it fails.
func TestSavePlanChecksWhatItReplaces(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "p", Spec: json.RawMessage(`{}`), Mode: SaveCreate}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	beforePlanWrite = func() {
		writes++
		if writes == 1 { // another save gets in first
			if err := a.Store.UpdatePlanIf(ctx, store.Plan{Name: "p", Spec: `{"description":"theirs"}`}, 0); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { beforePlanWrite = nil }()
	r, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "p", Spec: json.RawMessage(`{"description":"ours"}`), Mode: SaveUpdate})
	if err != nil {
		t.Fatal(err)
	}
	if writes != 2 {
		t.Fatalf("checked %d times; the save in between was overwritten unchecked", writes)
	}
	p, _ := a.Store.GetPlan(ctx, "p")
	if p.Spec != `{"description":"ours"}` || p.Version != 3 || r.Version != p.Version {
		t.Fatalf("plan %+v, result version %d", p, r.Version)
	}
	// With a version from the caller, a save in between is a conflict.
	writes = 0
	_, err = a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "p", Spec: json.RawMessage(`{}`), Mode: SaveUpdate, IfVersion: 3})
	if !errors.Is(err, store.ErrConflict) || writes != 1 {
		t.Fatalf("given version, save in between: %v (%d writes)", err, writes)
	}
}

// Concurrent saves each end saved or as a conflict, and every success
// is one version.
func TestSavePlanConcurrent(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "p", Spec: json.RawMessage(`{}`), Mode: SaveCreate}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make(chan error, n)
	for i := range n {
		go func() {
			_, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "p", Mode: SaveUpdate,
				Spec: json.RawMessage(fmt.Sprintf(`{"description":"%d"}`, i))})
			errs <- err
		}()
	}
	ok := 0
	for range n {
		switch err := <-errs; {
		case err == nil:
			ok++
		case !errors.Is(err, store.ErrConflict):
			t.Fatal(err)
		}
	}
	if p, _ := a.Store.GetPlan(ctx, "p"); ok == 0 || p.Version != int64(1+ok) {
		t.Fatalf("%d saved, version %d", ok, p.Version)
	}
}

// A module that changes between a save's checks and its write is checked
// again: the save never lands against a module it was not checked with.
func TestSavePlanModuleChangedUnderneath(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Mode: SaveCreate,
		Spec: json.RawMessage(`{"inputs":{"name":{"type":"string"}}}`)}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	beforePlanWrite = func() {
		writes++
		if writes == 1 { // c drops the input b is about to pass it
			if err := a.Store.UpdatePlan(ctx, store.Plan{Name: "c", Spec: `{}`}); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { beforePlanWrite = nil }()
	_, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "b", Mode: SaveCreate,
		Spec: json.RawMessage(`{"modules":{"c":{"plan":"c","inputs":{"name":"x"}}}}`)})
	if err == nil {
		t.Fatal("b saved against a module it was not checked with")
	}
	if _, err := a.Store.GetPlan(ctx, "b"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("b was written: %v", err)
	}
}

// A plan that starts using this one between an update's checks and its
// write is checked too: the update cannot break a user it never saw.
func TestSavePlanNewUserUnderneath(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	in := `{"inputs":{"name":{"type":"string"}}}`
	if _, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Mode: SaveCreate, Spec: json.RawMessage(in)}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	beforePlanWrite = func() {
		writes++
		if writes == 1 { // b starts using c's input
			if err := a.Store.CreatePlan(ctx, store.Plan{Name: "b", Spec: `{"modules":{"c":{"plan":"c","inputs":{"name":"x"}}}}`}); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { beforePlanWrite = nil }()
	_, err := a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Mode: SaveUpdate, Spec: json.RawMessage(`{}`)})
	if !errors.Is(err, ErrBreaksUsers) || !strings.Contains(err.Error(), "plan b") {
		t.Fatalf("update breaking a user added in between: %v", err)
	}
	if p, _ := a.Store.GetPlan(ctx, "c"); p.Spec != in {
		t.Fatalf("c was written: %s", p.Spec)
	}
}
