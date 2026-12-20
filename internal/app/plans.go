package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/policy"
	"strings"

	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/store"
)

// SaveMode says whether SavePlan may create the plan, update it, or both.
type SaveMode string

const (
	// SaveCreate fails if the plan exists.
	SaveCreate SaveMode = "create"
	// SaveUpdate fails if it does not.
	SaveUpdate SaveMode = "update"
	// SaveUpsert creates or updates.
	SaveUpsert SaveMode = "upsert"
)

// ErrBreaksUsers refuses a save that would stop plans using this one as
// a module from expanding; SavePlanRequest.Force overrides it. Front
// ends add how to override in their own terms.
var ErrBreaksUsers = errors.New("plans using it would break")

// breaksUsers keeps the engine's message and matches ErrBreaksUsers.
type breaksUsers struct{ err error }

func (e breaksUsers) Error() string        { return e.err.Error() }
func (e breaksUsers) Unwrap() error        { return e.err }
func (e breaksUsers) Is(target error) bool { return target == ErrBreaksUsers }

// SavePlanRequest saves a plan document.
type SavePlanRequest struct {
	Name string          `json:"name"`
	Spec json.RawMessage `json:"spec"`
	// Description replaces the plan's. Empty: the spec's description if
	// it has one, else the plan's current one.
	Description string   `json:"description,omitempty"`
	Mode        SaveMode `json:"mode"`
	// IfVersion saves only if the plan is at this version; 0: no check.
	// With SaveUpsert, a plan that does not exist is then refused too.
	IfVersion int64 `json:"if_version,omitempty"`
	// Force saves even if plans using this one as a module would no
	// longer expand. Cycles and self-use are refused regardless.
	Force bool `json:"force,omitempty"`
}

// PlanCheck is a plan document's execution order once checked.
type PlanCheck struct {
	Valid  bool       `json:"valid"`
	Levels [][]string `json:"levels"`
	Nodes  int        `json:"nodes"`
}

// SavePlanResult is a saved plan.
type SavePlanResult struct {
	PlanCheck
	Name    string `json:"name"`
	Version int64  `json:"version"`
	Created bool   `json:"created"`
}

// ValidatePlan checks a plan document as a save would, without saving:
// modules expanded, sensitive values held only as secrets, a DAG.
func (a *App) ValidatePlan(ctx context.Context, actor Actor, spec json.RawMessage) (PlanCheck, error) {
	check, _, err := a.checkPlan(ctx, actor, "", spec, nil)
	return check, err
}

// SavePlan validates a plan document and saves it, in one place for
// every front end: cycles back to the plan are refused, and so (unless
// Force) is an update that would break a plan using it as a module.
func (a *App) SavePlan(ctx context.Context, actor Actor, req SavePlanRequest) (SavePlanResult, error) {
	if err := a.mayChange(actor); err != nil {
		return SavePlanResult{}, err
	}
	res := SavePlanResult{Name: req.Name}
	switch req.Mode {
	case SaveCreate, SaveUpdate, SaveUpsert:
	default:
		return res, fmt.Errorf("save mode %q: want create, update or upsert", req.Mode)
	}
	// Each attempt records what its checks read (the plan's version, the
	// modules it uses, the plans using it) and writes only if all of it
	// is unchanged. If a plan it read as a module or a user changed in
	// between, it checks once more; so it does if the plan itself did and
	// the caller gave no version to hold it to.
	for try := 1; ; try++ {
		err := a.savePlanOnce(ctx, actor, req, &res)
		retry := errors.Is(err, engine.ErrStaleRead) || (errors.Is(err, store.ErrConflict) && req.IfVersion == 0)
		if err == nil || !retry || try == 2 {
			return res, err
		}
	}
}

// beforePlanWrite, if set (by tests), runs between a save's checks and
// its write.
var beforePlanWrite func()

func (a *App) savePlanOnce(ctx context.Context, who Actor, req SavePlanRequest, res *SavePlanResult) error {
	rs := engine.NewReadSet()
	check, spec, err := a.checkPlan(ctx, who, req.Name, req.Spec, rs)
	if err != nil {
		return err
	}
	res.PlanCheck = check
	cur, err := a.Store.GetPlan(ctx, req.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	desc := req.Description
	if desc == "" {
		desc = spec.Description
	}
	create := req.Mode == SaveCreate || (req.Mode == SaveUpsert && !exists)
	var version int64
	switch {
	case create && req.Mode == SaveUpsert && req.IfVersion > 0: // expected to exist: not ours to create
		return fmt.Errorf("plan %q does not exist (expected version %d); re-read it (%w)", req.Name, req.IfVersion, store.ErrConflict)
	case create:
	case !exists:
		return fmt.Errorf("plan %q: %w", req.Name, store.ErrNotFound)
	default:
		version = req.IfVersion
		if version == 0 {
			version = cur.Version
		} else if version != cur.Version {
			return fmt.Errorf("plan %s is at version %d, not %d (changed since it was read; get it again): %w", req.Name, cur.Version, version, store.ErrConflict)
		}
		if !req.Force {
			if err := a.Engine.CheckUsersRead(ctx, req.Name, req.Spec, rs); errors.Is(err, engine.ErrWouldBreak) {
				return breaksUsers{err}
			} else if err != nil {
				return err
			}
		}
		if desc == "" {
			desc = cur.Description
		}
	}
	if beforePlanWrite != nil {
		beforePlanWrite()
	}
	p := store.Plan{Name: req.Name, Description: desc, Spec: string(req.Spec)}
	if err := a.Store.SavePlanChecked(ctx, p, create, version, func(st *store.Store) error {
		return a.Engine.Unchanged(ctx, st, rs)
	}); err != nil {
		return err
	}
	res.Created, res.Version = create, version+1
	return nil
}

// checkPlan checks spec as plan name (none: only checked) for who,
// recording the plans it reads in rs (nil: not recorded).
func (a *App) checkPlan(ctx context.Context, who Actor, name string, raw json.RawMessage, rs *engine.ReadSet) (PlanCheck, *engine.Spec, error) {
	spec, err := a.Engine.PrepareAsRead(ctx, name, raw, rs)
	if err != nil {
		return PlanCheck{}, nil, err
	}
	if err := a.CheckSpecSecrets(ctx, spec); err != nil {
		return PlanCheck{}, nil, err
	}
	if err := a.checkSecretUse(ctx, who, spec); err != nil {
		return PlanCheck{}, nil, err
	}
	g, err := spec.Graph()
	if err != nil {
		return PlanCheck{}, nil, err
	}
	levels, err := g.Order()
	if err != nil {
		return PlanCheck{}, nil, err
	}
	if levels == nil {
		levels = [][]string{}
	}
	return PlanCheck{Valid: true, Levels: levels, Nodes: len(g.Deps)}, spec, nil
}

// checkSecretUse refuses, before a plan is saved, secret references that
// every run would refuse (policy.MaySecret), so the mistake shows at
// save rather than at apply: a secret in an output, whoever saves it,
// and, in a plan an agent saves, any secret a person owns (a plan can put
// one only into its own provider config or attributes, which an agent's
// plan never may). Run time still checks every use. A secret that does
// not exist yet is left to run time.
func (a *App) checkSecretUse(ctx context.Context, who Actor, spec *engine.Spec) error {
	for _, u := range spec.SecretUses() {
		if strings.HasPrefix(u.Where, "output.") {
			return fmt.Errorf("%s: ${secret.%s}: %w: a secret never goes into an output", u.Where, u.Ref, policy.ErrSecretNotAllowed)
		}
		if who.IsPerson() {
			continue
		}
		owner, err := a.Vault.Owner(ctx, u.Plugin, u.Ref)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if owner.IsPerson() {
			return fmt.Errorf("%s: ${secret.%s} is a person's secret: %w: an agent's plan may not use it; a person can store it as the provider's config", u.Where, u.Ref, policy.ErrSecretNotAllowed)
		}
	}
	return nil
}
