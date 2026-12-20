package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/runs"
)

// RunPlanRequest runs a plan, optionally saving a spec for it first.
type RunPlanRequest struct {
	Name   string `json:"name"`
	Action string `json:"action"` // plan, apply, destroy or refresh
	// Spec, if set, is saved first (created or updated, as SaveUpsert),
	// with Description, IfVersion and Force as in SavePlanRequest. The
	// run then uses exactly the version that save wrote.
	Spec        json.RawMessage `json:"spec,omitempty"`
	Description string          `json:"description,omitempty"`
	IfVersion   int64           `json:"if_version,omitempty"`
	Force       bool            `json:"force,omitempty"`
	Inputs      map[string]any  `json:"inputs,omitempty"`
	NoRefresh   bool            `json:"no_refresh,omitempty"`
	Parallelism int             `json:"parallelism,omitempty"`
	// Queue waits for the plan if another run holds it; otherwise the
	// run is refused.
	Queue bool `json:"queue"`
	// Background returns a job at once instead of waiting for the report.
	Background bool `json:"background,omitempty"`
}

// RunPlanResult is a saved spec (if any) and the run's report, or its
// job when run in the background.
type RunPlanResult struct {
	Saved  *SavePlanResult `json:"saved,omitempty"`
	Report *engine.Report  `json:"report,omitempty"`
	Job    *runs.Job       `json:"job,omitempty"`
}

// RunPlan saves req.Spec (if given) and runs the plan in one operation:
// the run uses the version the save wrote, so a change saved in between
// is refused rather than run. Agents in read-only mode may only preview
// stored plans.
func (a *App) RunPlan(ctx context.Context, who Actor, req RunPlanRequest) (RunPlanResult, error) {
	var res RunPlanResult
	if req.Action == "" {
		return res, errors.New("action is required: plan, apply, destroy or refresh")
	}
	if req.Action != engine.ActionPlan || req.Spec != nil {
		if err := a.mayChange(who); err != nil {
			return res, err
		}
	}
	o := engine.Options{Action: req.Action, Variables: req.Inputs, NoRefresh: req.NoRefresh, Parallelism: req.Parallelism,
		ReadOnly: a.Config.ReadOnly && !who.IsPerson(), Actor: who}
	if req.Spec != nil {
		saved, err := a.SavePlan(ctx, who, SavePlanRequest{Name: req.Name, Spec: req.Spec, Description: req.Description,
			Mode: SaveUpsert, IfVersion: req.IfVersion, Force: req.Force})
		if err != nil {
			return res, err
		}
		res.Saved, o.Version = &saved, saved.Version
		if afterRunSave != nil {
			afterRunSave()
		}
	}
	if req.Background {
		j, err := a.Runs.Submit(req.Name, o, req.Queue)
		if err != nil {
			return res, err
		}
		res.Job = &j
		return res, nil
	}
	rep, err := a.Runs.Run(ctx, req.Name, o, req.Queue)
	res.Report = rep
	return res, err
}

// afterRunSave, if set (by tests), runs between RunPlan's save and its run.
var afterRunSave func()
