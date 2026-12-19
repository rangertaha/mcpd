package app

import (
	"context"
	"encoding/json"
	"errors"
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

// The refusal says how to override in the asker's own terms.
func TestSavePlanForceHint(t *testing.T) {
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
	_, errAgent := a.SavePlan(ctx, DefaultAgent, breaking)
	_, errPerson := a.SavePlan(ctx, LocalPerson(), breaking)
	if errAgent == nil || errPerson == nil {
		t.Fatalf("breaking update saved: %v / %v", errAgent, errPerson)
	}
	if want := "set force"; !contains(errAgent.Error(), want) {
		t.Errorf("agent hint: %v", errAgent)
	}
	if want := "--force"; !contains(errPerson.Error(), want) {
		t.Errorf("person hint: %v", errPerson)
	}
	breaking.Force = true
	if _, err := a.SavePlan(ctx, LocalPerson(), breaking); err != nil {
		t.Fatalf("forced: %v", err)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
