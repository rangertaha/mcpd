package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// RunPlan runs the version its save wrote: a change saved in between is
// refused, not applied in its place.
func TestRunPlanRunsWhatItSaved(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	spec := func(v string) json.RawMessage { return json.RawMessage(`{"outputs":{"o":{"value":"` + v + `"}}}`) }
	afterRunSave = func() { // someone else's update lands now
		if err := a.Store.UpdatePlan(ctx, store.Plan{Name: "p", Spec: string(spec("theirs"))}); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterRunSave = nil }()
	res, err := a.RunPlan(ctx, DefaultAgent, RunPlanRequest{Name: "p", Action: "apply", Spec: spec("ours"), Queue: true})
	if !errors.Is(err, store.ErrPlanChanged) {
		var outs any
		if res.Report != nil {
			outs = res.Report.Outputs
		}
		t.Fatalf("run after a concurrent update: %v (outputs %v)", err, outs)
	}
	// Without a change in between, it runs what it saved.
	afterRunSave = nil
	res, err = a.RunPlan(ctx, DefaultAgent, RunPlanRequest{Name: "p", Action: "apply", Spec: spec("ours"), Queue: true})
	if err != nil || res.Saved == nil || res.Report == nil || res.Report.Outputs["o"] != "ours" {
		t.Fatalf("plain run: %+v %v", res, err)
	}
}
