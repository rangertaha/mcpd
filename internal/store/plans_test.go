package store

import (
	"context"
	"errors"
	"fmt"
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
