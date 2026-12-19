package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// Large integers in a resource's attributes come back exact.
func TestResourceGetExactNumbers(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	r := ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_file", Name: "n"}
	plan := ResourcePlanName(r.Provider, r.Type, r.Name)
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: plan, Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutResource(ctx, store.Resource{Plan: plan, Address: "resource.n", Plugin: "mcpdtest", Type: r.Type, State: "{}", View: `{"big":9007199254740993}`}); err != nil {
		t.Fatal(err)
	}
	m, err := a.ResourceGet(ctx, r, false)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(m["big"]); string(b) != "9007199254740993" {
		t.Fatalf("number changed: %s", b)
	}
}
