package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// Only real breakage is ErrWouldBreak; a store or context failure is not,
// so callers never offer to skip the check because of one.
func TestCheckUsersErrWouldBreak(t *testing.T) {
	e, _, _ := setup(t)
	ctx := context.Background()
	for _, p := range []store.Plan{
		{Name: "c", Spec: `{"inputs":{"name":{"type":"string"}}}`},
		{Name: "b", Spec: `{"modules":{"c":{"plan":"c","inputs":{"name":"x"}}}}`},
	} {
		if err := e.Store.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.CheckUsers(ctx, "c", []byte(`{}`)); !errors.Is(err, ErrWouldBreak) {
		t.Fatalf("breaking change: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := e.CheckUsers(cancelled, "c", []byte(`{}`)); err == nil || errors.Is(err, ErrWouldBreak) {
		t.Fatalf("cancelled context: %v", err)
	}
}
