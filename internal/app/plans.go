package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	check, _, err := a.checkPlan(ctx, "", spec, nil)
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

func (a *App) savePlanOnce(ctx context.Context, actor Actor, req SavePlanRequest, res *SavePlanResult) error {
	rs := engine.NewReadSet()
	check, spec, err := a.checkPlan(ctx, req.Name, req.Spec, rs)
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
		if err := a.unreadableBlock(ctx, actor, req.Name, req.Force); err != nil {
			return err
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

// checkPlan checks spec as plan name (none: only checked), recording the
// plans it reads in rs (nil: not recorded).
func (a *App) checkPlan(ctx context.Context, name string, raw json.RawMessage, rs *engine.ReadSet) (PlanCheck, *engine.Spec, error) {
	spec, err := a.Engine.PrepareAsRead(ctx, name, raw, rs)
	if err != nil {
		return PlanCheck{}, nil, err
	}
	if err := a.CheckSpecSecrets(ctx, spec); err != nil {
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

// unreadableBlock refuses an update or delete of plan name while another
// stored spec is unreadable: the modules that spec uses are unknown, so
// the users check could pass a change that breaks it. Fails closed; only
// a person can force past it. The unreadable plan itself may be fixed
// or deleted.
func (a *App) unreadableBlock(ctx context.Context, actor Actor, name string, force bool) error {
	bad, err := a.Store.UnreadablePlans(ctx)
	if err != nil {
		return err
	}
	others := bad[:0:0]
	for _, b := range bad {
		if b != name {
			others = append(others, b)
		}
	}
	if len(others) == 0 || (force && !actor.IsAgent()) {
		return nil
	}
	return fmt.Errorf("%w: %s (mcpd plan check); fix or delete them first, or a person can force this change: %w",
		store.ErrUnreadableSpecs, strings.Join(others, ", "), ErrBlocked)
}

// ErrBlocked marks an operation refused until stored data is fixed.
var ErrBlocked = errors.New("blocked")

// ErrUsedAsModule refuses deleting a plan other plans use as a module.
var ErrUsedAsModule = errors.New("used as a module")

// DeletePlanResult is what DeletePlan did.
type DeletePlanResult struct {
	Name string `json:"deleted"`
	// Forgotten counts managed resources dropped from state (force), not
	// destroyed.
	Forgotten int `json:"forgotten_resources"`
	// Managed counts the resources that stopped a delete without force.
	Managed int `json:"-"`
	// Users are the plans that stopped a delete without force.
	Users []string `json:"-"`
}

// DeletePlan deletes plan name, the one path for people and agents.
// Without force it refuses a plan other plans use as a module
// (ErrUsedAsModule, with Users) or one that still manages resources
// (store.ErrPlanManages, with Managed). While a stored spec is
// unreadable it refuses unless a person forces it.
func (a *App) DeletePlan(ctx context.Context, actor Actor, name string, force bool) (DeletePlanResult, error) {
	res := DeletePlanResult{Name: name}
	if err := a.mayChange(actor); err != nil {
		return res, err
	}
	if err := a.unreadableBlock(ctx, actor, name, force); err != nil {
		return res, err
	}
	if !force {
		users, err := a.Engine.ModuleUsers(ctx, name)
		if err != nil {
			return res, err
		}
		if len(users) > 0 {
			res.Users = users
			return res, fmt.Errorf("plan %s is used as a module by %s: %w", name, strings.Join(users, ", "), ErrUsedAsModule)
		}
	}
	n, err := a.Store.DeleteUnmanagedPlan(ctx, name, force)
	if errors.Is(err, store.ErrPlanManages) {
		res.Managed = n
		return res, err
	}
	if err != nil {
		return res, err
	}
	res.Forgotten = n
	return res, nil
}

// UnreadablePlans lists stored plans that can't be read, for
// mcpd plan check.
func (a *App) UnreadablePlans(ctx context.Context) ([]string, error) {
	return a.Store.UnreadablePlans(ctx)
}
