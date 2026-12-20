package store

import (
	"context"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"os"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Plan statuses.
const (
	StatusDraft     = "draft"
	StatusApplied   = "applied"
	StatusFailed    = "failed"
	StatusDestroyed = "destroyed"
)

// Plan is a stored plan. Spec is the plan document as JSON; Outputs holds
// the values its outputs evaluated to on the last apply.
type Plan struct {
	Name        string         `json:"name" gorm:"primaryKey"`
	Description string         `json:"description,omitempty"`
	Spec        string         `json:"spec" gorm:"not null"`
	Status      string         `json:"status" gorm:"not null;default:draft;index"`
	Outputs     map[string]any `json:"outputs,omitempty" gorm:"serializer:json"`
	LockedBy    int64          `json:"locked_by,omitempty" gorm:"not null;default:0"`
	// Version counts saves of the spec, for writes that must not
	// overwrite another agent's edit (if_version).
	Version int64 `json:"version" gorm:"not null;default:1"`
	// Author labels who saved this version of the spec (actor.Label).
	// Plans saved before labels were kept read as an agent's.
	Author    string    `json:"author" gorm:"not null;default:'agent:default'"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Node kinds recorded in the resources table.
const (
	NodeResource = "resource" // a managed Terraform resource
	NodeData     = "data"     // the last result of a data source
)

// Resource is the recorded state of one plan node: a managed resource,
// or the last result of a data source. State is the raw
// value (JSON, as Terraform stores it); View is the same value with
// sensitive attributes redacted, safe to hand to agents without asking
// the provider again.
type Resource struct {
	Plan    string `json:"plan" gorm:"primaryKey"`
	Address string `json:"address" gorm:"primaryKey"` // resource.NAME or data.NAME
	Kind    string `json:"kind" gorm:"not null;default:resource"`
	Plugin  string `json:"plugin" gorm:"not null"` // the plan's provider key (a plugin name, alias or MODULE/KEY)
	// ProviderDecl is the provider declaration the object was made with
	// (JSON), so it can still be deleted after the plan drops that
	// provider, alias or module.
	ProviderDecl  string   `json:"-" gorm:"column:provider_decl"`
	Type          string   `json:"type" gorm:"not null;index:resources_type"` // resource or data source type
	SchemaVersion int64    `json:"schema_version"`
	State         string   `json:"-" gorm:"not null"`
	View          string   `json:"view" gorm:"not null;default:'null'"`
	Private       []byte   `json:"-"`
	DependsOn     []string `json:"depends_on,omitempty" gorm:"serializer:json"`
	// Tainted marks an object whose create failed part way: the next
	// apply replaces it.
	Tainted bool `json:"tainted,omitempty"`
	// Protected refuses deleting or replacing the object, until it is
	// unprotected.
	Protected bool `json:"protected,omitempty"`
	// Deposed records the object a create_before_destroy replaced, until
	// it is deleted (JSON: its type, provider and state), so a crash or a
	// failed delete leaves it for the next run to delete, not untracked.
	Deposed string `json:"-" gorm:"column:deposed"`
	// Author labels who last changed the object's configuration or
	// target (create, update, replace, import, adopt), never a refresh,
	// which only reads it back. A host's credentials go only where a
	// person last set its target. Unlabelled reads as an agent's.
	Author    string    `json:"author" gorm:"not null;default:'agent:default'"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Run records one execution of a plan.
type Run struct {
	ID         int64     `json:"id" gorm:"primaryKey"`
	Plan       string    `json:"plan" gorm:"not null;index"`
	Action     string    `json:"action" gorm:"not null"`
	Status     string    `json:"status" gorm:"not null"`
	Summary    string    `json:"summary,omitempty"`
	Log        string    `json:"log,omitempty"`
	Context    JSON      `json:"context,omitempty" gorm:"type:text"` // context entries the run read, with versions
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// The process running it, and when it last said it was alive: how
	// the daemon tells a crashed run from one another process is running.
	Host        string    `json:"host,omitempty"`
	PID         int       `json:"pid,omitempty" gorm:"column:pid"`
	HeartbeatAt time.Time `json:"heartbeat_at,omitzero"`
	// Identity beyond the PID (reused across boots and containers).
	Boot      string `json:"-"`
	PidNS     string `json:"-" gorm:"column:pid_ns"`
	ProcStart int64  `json:"-"`
}

// CreatePlan inserts a new plan. It fails if the name is taken.
func (s *Store) CreatePlan(ctx context.Context, p Plan) error {
	return s.SavePlanChecked(ctx, p, true, 0, nil)
}

func (s *Store) createPlan(ctx context.Context, p Plan) error {
	if p.Status == "" {
		p.Status = StatusDraft
	}
	p.Author = actor.From(ctx).Label()
	return s.with(ctx).Create(&p).Error
}

// UpdatePlan replaces a plan's description and spec.
func (s *Store) UpdatePlan(ctx context.Context, p Plan) error {
	return s.UpdatePlanIf(ctx, p, 0)
}

// UpdatePlanIf replaces a plan's description and spec if it is at
// version ifVersion (0: any version), failing with ErrConflict otherwise,
// so two agents editing one plan cannot silently lose an edit.
func (s *Store) UpdatePlanIf(ctx context.Context, p Plan, ifVersion int64) error {
	return s.SavePlanChecked(ctx, p, false, ifVersion, nil)
}

func (s *Store) updatePlanIf(ctx context.Context, p Plan, ifVersion int64) error {
	q := s.with(ctx).Model(&Plan{}).Where("name = ?", p.Name)
	if ifVersion != 0 {
		q = q.Where("version = ?", ifVersion)
	}
	tx := q.Updates(map[string]any{"description": p.Description, "spec": p.Spec, "version": gorm.Expr("version + 1"), "author": actor.From(ctx).Label(), "updated_at": time.Now()})
	if tx.Error == nil && tx.RowsAffected == 0 && ifVersion != 0 {
		if cur, err := s.GetPlan(ctx, p.Name); err == nil {
			return fmt.Errorf("plan %s is at version %d, not %d (changed since it was read; get it again): %w", p.Name, cur.Version, ifVersion, ErrConflict)
		}
	}
	return affected(tx, "plan", p.Name)
}

// SetPlanStatus records a plan's status.
func (s *Store) SetPlanStatus(ctx context.Context, name, status string) error {
	return affected(s.with(ctx).Model(&Plan{}).Where("name = ?", name).
		Updates(map[string]any{"status": status, "updated_at": time.Now()}), "plan", name)
}

// SetPlanOutputs records a plan's evaluated outputs.
func (s *Store) SetPlanOutputs(ctx context.Context, name string, outputs map[string]any) error {
	return affected(s.with(ctx).Model(&Plan{Name: name}).Where("name = ?", name).
		Select("outputs", "updated_at").Updates(&Plan{Outputs: outputs, UpdatedAt: time.Now()}), "plan", name)
}

// GetPlan returns one plan.
func (s *Store) GetPlan(ctx context.Context, name string) (Plan, error) {
	var p Plan
	err := s.with(ctx).Where("name = ?", name).Take(&p).Error
	return p, notFound(err, "plan", name)
}

// SearchPlans returns plans whose name, description or spec contains
// query, optionally only those with status.
func (s *Store) SearchPlans(ctx context.Context, query, status string) ([]Plan, error) {
	var out []Plan
	l := like(query)
	q := s.with(ctx).Where(`(name LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\' OR spec LIKE ? ESCAPE '\')`, l, l, l).
		Where(`name NOT LIKE ? ESCAPE '\'`, likePrefix(ResourcePlanPrefix))
	if status != "" {
		q = q.Where("status = ?", status)
	}
	return out, q.Order("name").Find(&out).Error
}

// DeletePlan removes a plan with its resource state, runs and changes.
// It refuses while a run holds the plan: the run would go on creating
// objects with nowhere to record them.
func (s *Store) DeletePlan(ctx context.Context, name string) error {
	_, err := s.deletePlan(ctx, name, true)
	return err
}

// DeleteUnmanagedPlan deletes a plan only if it manages no resources,
// unless force; it returns how many it managed. The count and the delete
// are one transaction, so a run cannot add resources in between.
func (s *Store) DeleteUnmanagedPlan(ctx context.Context, name string, force bool) (int, error) {
	return s.deletePlan(ctx, name, force)
}

// ErrPlanManages is returned by DeleteUnmanagedPlan for a plan that still
// manages resources.
var ErrPlanManages = errors.New("plan still manages resources")

func (s *Store) deletePlan(ctx context.Context, name string, force bool) (int, error) {
	var managed int64
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := bump(tx, PlanCounter); err != nil {
			return err
		}
		if err := tx.Model(&Resource{}).Where("plan = ? AND kind = ?", name, NodeResource).Count(&managed).Error; err != nil {
			return err
		}
		if managed > 0 && !force {
			return fmt.Errorf("plan %q: %w (%d)", name, ErrPlanManages, managed)
		}
		del := tx.Where("name = ? AND locked_by = 0", name).Delete(&Plan{})
		if del.Error != nil {
			return del.Error
		}
		if err := syncModules(tx, name, ""); err != nil {
			return err
		}
		if del.RowsAffected == 0 {
			var p Plan
			if err := tx.Where("name = ?", name).Take(&p).Error; err != nil {
				return notFound(err, "plan", name)
			}
			return lockedError{fmt.Sprintf("plan %q is being run by run %d; delete it when the run ends (mcpd plan unlock %s, if that run is dead)", name, p.LockedBy, name)}
		}
		for _, m := range []any{&Resource{}, &Change{}, &Run{}, &Edge{}, &ProviderLock{}} {
			if err := tx.Where("plan = ?", name).Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return int(managed), err
}

// DeletePlaceholder deletes a plan only while it is still an empty
// placeholder (spec {}), no run holds it and it has no resources: a
// concurrent change that took it over keeps it.
func (s *Store) DeletePlaceholder(ctx context.Context, name string) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := bump(tx, PlanCounter); err != nil {
			return err
		}
		res := tx.Where("name = ? AND spec = '{}' AND locked_by = 0 AND NOT EXISTS (SELECT 1 FROM resources WHERE resources.plan = plans.name)", name).Delete(&Plan{})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if err := syncModules(tx, name, ""); err != nil {
			return err
		}
		for _, m := range []any{&Change{}, &Run{}, &Edge{}, &ProviderLock{}} {
			if err := tx.Where("plan = ?", name).Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// PutResource records a resource's state. An empty Author keeps the
// recorded one (a refresh); see Resource.Author.
func (s *Store) PutResource(ctx context.Context, r Resource) error {
	return upsertResource(s.with(ctx), &r)
}

// upsertResource writes r, keeping the recorded author when r has none.
func upsertResource(db *gorm.DB, r *Resource) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(&Resource{}); err != nil {
		return err
	}
	var cols []string
	for _, f := range stmt.Schema.Fields {
		if f.DBName == "" || f.PrimaryKey || (f.DBName == "author" && r.Author == "") {
			continue
		}
		cols = append(cols, f.DBName)
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "plan"}, {Name: "address"}},
		DoUpdates: clause.AssignmentColumns(cols),
	}).Create(r).Error
}

// Commit records one node operation atomically: the resource state is
// written (or deleted when put is nil) together with its change record.
func (s *Store) Commit(ctx context.Context, plan, address string, put *Resource, c Change) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		// Never record state for a plan that no longer exists.
		var n int64
		if err := tx.Model(&Plan{}).Where("name = ?", plan).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("plan %q: %w", plan, ErrNotFound)
		}
		if put != nil {
			if err := upsertResource(tx, put); err != nil {
				return err
			}
		} else if err := tx.Where("plan = ? AND address = ?", plan, address).Delete(&Resource{}).Error; err != nil {
			return err
		}
		return tx.Create(&c).Error
	})
}

// ClearDeposed forgets the deposed object of a resource, once deleted.
func (s *Store) ClearDeposed(ctx context.Context, plan, address string) error {
	return s.with(ctx).Model(&Resource{}).Where("plan = ? AND address = ?", plan, address).Update("deposed", "").Error
}

// ProviderDecl returns the provider declaration recorded for a provider
// key in a plan's state, or "".
func (s *Store) ProviderDecl(ctx context.Context, plan, key string) (string, error) {
	var decls []string
	err := s.with(ctx).Model(&Resource{}).Where("plan = ? AND plugin = ? AND provider_decl <> ''", plan, key).Limit(1).Pluck("provider_decl", &decls).Error
	if err != nil || len(decls) == 0 {
		return "", err
	}
	return decls[0], nil
}

// GetResource returns one recorded node.
func (s *Store) GetResource(ctx context.Context, plan, address string) (Resource, error) {
	var r Resource
	err := s.with(ctx).Where("plan = ? AND address = ?", plan, address).Take(&r).Error
	return r, notFound(err, "resource", plan+"/"+address)
}

// LockPlan marks a plan as being run by run id. It fails if another run
// holds the lock, so two processes cannot apply the same plan at once.
func (s *Store) LockPlan(ctx context.Context, name string, run int64) error {
	tx := s.with(ctx).Model(&Plan{}).Where("name = ? AND locked_by = 0", name).Update("locked_by", run)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		// A lock left by a run whose process is gone (killed, crashed) is
		// taken back here, not only at daemon start.
		if _, err := s.unlock(ctx, name, false, true); err == nil {
			tx = s.with(ctx).Model(&Plan{}).Where("name = ? AND locked_by = 0", name).Update("locked_by", run)
			if tx.Error != nil {
				return tx.Error
			}
			if tx.RowsAffected == 1 {
				return nil
			}
		}
		p, err := s.GetPlan(ctx, name)
		if err != nil {
			return err
		}
		return lockedError{fmt.Sprintf("plan %q is locked by run %d (mcpd plan unlock %s, if that run is dead)", name, p.LockedBy, name)}
	}
	return nil
}

// ErrPlanLocked matches the error LockPlan returns when a run holds the
// plan.
var ErrPlanLocked = errors.New("plan is locked")

type lockedError struct{ msg string }

func (e lockedError) Error() string        { return e.msg }
func (e lockedError) Is(target error) bool { return target == ErrPlanLocked }

// UnlockPlan releases a plan's lock. With run 0 it releases any lock.
func (s *Store) UnlockPlan(ctx context.Context, name string, run int64) error {
	q := s.with(ctx).Model(&Plan{}).Where("name = ?", name)
	if run != 0 {
		q = q.Where("locked_by = ?", run)
	}
	return q.Update("locked_by", 0).Error
}

// ErrRunAlive is returned by Unlock when the run holding a plan is still
// running.
var ErrRunAlive = errors.New("the run holding the plan is still running")

// Unlock releases a plan's lock if the run holding it is gone, marking
// that run interrupted. A live run's lock is released only with force:
// its run is then marked interrupted first, so its own heartbeat stops
// it instead of two runs applying at once. It returns the run released.
func (s *Store) Unlock(ctx context.Context, name string, force bool) (int64, error) {
	return s.unlock(ctx, name, force, false)
}

// unlock is Unlock; with known, only a holder with a run record counts
// (as when LockPlan reclaims a lock on its own).
func (s *Store) unlock(ctx context.Context, name string, force, known bool) (int64, error) {
	var holder int64
	host, cutoff := hostname(), time.Now().UTC().Add(-StaleAfter)
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var p Plan
		if err := tx.Select("name", "locked_by").Where("name = ?", name).First(&p).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("plan %q: %w", name, ErrNotFound)
			}
			return err
		}
		if p.LockedBy == 0 {
			return nil
		}
		holder = p.LockedBy
		var r Run
		err := tx.Omit("log").Where("id = ?", holder).First(&r).Error
		if err == nil && r.Status == "running" {
			alive := !r.HeartbeatAt.Before(cutoff)
			if ok, known := liveness(r, host); known {
				alive = ok
			}
			if alive && !force {
				return fmt.Errorf("run %d is still running: %w (stop it, or unlock with --force to have it stop)", holder, ErrRunAlive)
			}
			if err := tx.Model(&Run{}).Where("id = ? AND status = ?", holder, "running").
				Updates(map[string]any{"status": "interrupted", "finished_at": time.Now().UTC()}).Error; err != nil {
				return err
			}
		} else if errors.Is(err, gorm.ErrRecordNotFound) && known {
			return fmt.Errorf("run %d has no record: %w", holder, ErrRunAlive)
		} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Model(&Plan{}).Where("name = ? AND locked_by = ?", name, holder).Update("locked_by", 0).Error
	})
	return holder, err
}

// DeleteResource forgets a resource.
func (s *Store) DeleteResource(ctx context.Context, plan, address string) error {
	return affected(s.with(ctx).Where("plan = ? AND address = ?", plan, address).Delete(&Resource{}), "resource", plan+"/"+address)
}

// Views returns a plan's nodes without their raw state or private data,
// which can be large: what agents read.
func (s *Store) Views(ctx context.Context, plan string) ([]Resource, error) {
	var out []Resource
	return out, s.with(ctx).Omit("state", "private").Where("plan = ?", plan).Order("address").Find(&out).Error
}

// AuditPerRun is how many changes outside runs are kept per object for
// each run kept: host operations are many and small.
const AuditPerRun = 10

// Prune keeps the newest keep runs of every plan, with their changes, the
// newest keep*AuditPerRun changes outside runs of every object, and the
// newest keep revisions of every context entry.
func (s *Store) Prune(ctx context.Context, keep int) error {
	if keep <= 0 {
		return nil
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		// Only finished runs are counted and pruned: a run in progress, or
		// one holding its plan's lock, keeps its record however many
		// newer runs (attempts the lock turned away) there are.
		old := tx.Raw(`SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY plan ORDER BY id DESC) AS n FROM runs
			WHERE status <> 'running' AND id NOT IN (SELECT locked_by FROM plans WHERE locked_by <> 0)) r WHERE r.n > ?`, keep)
		if err := tx.Where("run IN (?)", old).Delete(&Change{}).Error; err != nil {
			return err
		}
		if err := tx.Where("id IN (?)", old).Delete(&Run{}).Error; err != nil {
			return err
		}
		// Changes outside runs (host commands, file copies, sessions) are
		// kept per object: the newest keep*AuditPerRun of each.
		oldAudit := tx.Raw(`SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY plan, address ORDER BY id DESC) AS n FROM changes WHERE run = 0) c WHERE c.n > ?`, keep*AuditPerRun)
		if err := tx.Where("id IN (?)", oldAudit).Delete(&Change{}).Error; err != nil {
			return err
		}
		oldRev := tx.Raw(`SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY scope, key ORDER BY id DESC) AS n FROM entry_revisions) r WHERE r.n > ?`, keep)
		return tx.Where("id IN (?)", oldRev).Delete(&EntryRevision{}).Error
	})
}

// Resources returns a plan's resources ordered by address.
func (s *Store) Resources(ctx context.Context, plan string) ([]Resource, error) {
	var out []Resource
	return out, s.with(ctx).Where("plan = ?", plan).Order("address").Find(&out).Error
}

// StartRun records the start of a run and returns its id.
func (s *Store) StartRun(ctx context.Context, plan, action string) (int64, error) {
	now := time.Now().UTC()
	r := Run{Plan: plan, Action: action, Status: "running", StartedAt: now, Host: hostname(), PID: os.Getpid(), HeartbeatAt: now,
		Boot: self.Boot, PidNS: self.PidNS, ProcStart: self.Start}
	err := s.with(ctx).Create(&r).Error
	return r.ID, err
}

// FinishRun records a run's outcome and the context it used.
// A run already marked interrupted keeps that status, so the record shows
// it lost its lock part way.
func (s *Store) FinishRun(ctx context.Context, id int64, status, summary, log string, used JSON) error {
	tx := s.with(ctx).Model(&Run{}).Where("id = ? AND status = ?", id, "running").Updates(map[string]any{
		"status": status, "summary": summary, "log": log, "context": used, "finished_at": time.Now().UTC(),
	})
	if tx.Error != nil || tx.RowsAffected > 0 {
		return tx.Error
	}
	return affected(s.with(ctx).Model(&Run{}).Where("id = ?", id).Updates(map[string]any{
		"summary": summary, "log": log, "context": used, "finished_at": time.Now().UTC(),
	}), "run", "")
}

// HeartbeatEvery is how often a running run records that it is alive;
// StaleAfter is how long without one before it counts as dead.
var (
	HeartbeatEvery = 20 * time.Second
	StaleAfter     = 2 * time.Minute
)

// ErrRunLost reports that a run was marked interrupted (its lock given
// up) while it was still going.
var ErrRunLost = errors.New("run was marked interrupted and lost its plan lock")

// Heartbeat records that a run is still going. ErrRunLost means it no
// longer owns its plan and must stop.
func (s *Store) Heartbeat(ctx context.Context, run int64) error {
	tx := s.with(ctx).Model(&Run{}).Where("id = ? AND status = ?", run, "running").Update("heartbeat_at", time.Now().UTC())
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return ErrRunLost
	}
	return nil
}

// Interrupted marks runs whose process is gone as interrupted and
// releases their plan locks. A run counts as gone when its process no
// longer exists on this host, or when it has not sent a heartbeat for
// StaleAfter. Runs other live processes (the CLI, stdio servers) own are
// left alone. The daemon calls it at startup.
func (s *Store) Interrupted(ctx context.Context) (int64, error) {
	var n int64
	host, cutoff := hostname(), time.Now().UTC().Add(-StaleAfter)
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var running []Run
		if err := tx.Omit("log").Where("status = ?", "running").Find(&running).Error; err != nil {
			return err
		}
		var dead []int64
		for _, r := range running {
			// When this host can identify the process for sure, that
			// decides (a suspended run is alive; a reused PID is not the
			// run). Otherwise, as on other hosts, the heartbeat does.
			gone := r.HeartbeatAt.Before(cutoff)
			if ok, known := liveness(r, host); known {
				gone = !ok
			}
			if gone {
				dead = append(dead, r.ID)
			}
		}
		if len(dead) > 0 {
			res := tx.Model(&Run{}).Where("id IN ?", dead).Updates(map[string]any{"status": "interrupted", "finished_at": time.Now().UTC()})
			if res.Error != nil {
				return res.Error
			}
			n = res.RowsAffected
		}
		// Release locks held by runs that are no longer running.
		return tx.Model(&Plan{}).Where("locked_by <> 0 AND locked_by NOT IN (?)",
			tx.Model(&Run{}).Select("id").Where("status = ?", "running")).Update("locked_by", 0).Error
	})
	return n, err
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

// ListRuns returns recent runs across plans, newest first, optionally
// only those with status.
func (s *Store) ListRuns(ctx context.Context, status string, limit int) ([]Run, error) {
	return s.FindRuns(ctx, "", status, limit)
}

// maxRuns is the most runs FindRuns and Runs return at once.
var maxRuns = 1000

// FindRuns lists runs, newest first, of one plan and/or with one status
// (empty: any), without their logs.
func (s *Store) FindRuns(ctx context.Context, plan, status string, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, maxRuns)
	q := s.with(ctx).Omit("log").Order("id DESC").Limit(limit)
	if plan != "" {
		q = q.Where("plan = ?", plan)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var out []Run
	return out, q.Find(&out).Error
}

// GetRun returns one run.
func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	var r Run
	err := s.with(ctx).Where("id = ?", id).Take(&r).Error
	return r, notFound(err, "run", strconv.FormatInt(id, 10))
}

// Runs returns a plan's most recent runs, newest first.
func (s *Store) Runs(ctx context.Context, plan string, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, maxRuns)
	var out []Run
	return out, s.with(ctx).Where("plan = ?", plan).Order("id DESC").Limit(limit).Find(&out).Error
}

// ResourcesOfType returns every plan's resources of a type, with state.
func (s *Store) ResourcesOfType(ctx context.Context, typ string) ([]Resource, error) {
	var out []Resource
	return out, s.with(ctx).Omit("private").Where("type = ? AND kind = ?", typ, NodeResource).Order("plan, address").Find(&out).Error
}

// SetProtected protects a resource from deletion and replacement, or
// lifts the protection.
func (s *Store) SetProtected(ctx context.Context, plan, address string, on bool) error {
	return affected(s.with(ctx).Model(&Resource{}).Where("plan = ? AND address = ?", plan, address).Update("protected", on), "resource", plan+"/"+address)
}

// ErrPlanChanged reports that a plan's spec changed, or that a run holds
// it, since a caller read it.
var ErrPlanChanged = errors.New("the plan changed or is running")

// SwapSpec replaces a plan's spec with spec only if it is still old and
// no run holds the plan: compare-and-swap, so two confirmed changes
// cannot both pass.
func (s *Store) SwapSpec(ctx context.Context, name, old, spec string) error {
	return s.with(ctx).Transaction(func(db *gorm.DB) error {
		if err := bump(db, PlanCounter); err != nil {
			return err
		}
		tx := db.Model(&Plan{}).Where("name = ? AND spec = ? AND locked_by = 0", name, old).
			Updates(map[string]any{"spec": spec, "version": gorm.Expr("version + 1"), "author": actor.From(ctx).Label(), "updated_at": time.Now()})
		if tx.Error != nil {
			return tx.Error
		}
		if tx.RowsAffected == 0 {
			return ErrPlanChanged
		}
		return syncModules(db, name, spec)
	})
}

// SwapSpecLocked replaces a plan's spec with spec only if it is still old
// and run holds the plan's lock: the run then applies exactly what is
// saved.
func (s *Store) SwapSpecLocked(ctx context.Context, name string, run int64, old, spec string) error {
	return s.with(ctx).Transaction(func(db *gorm.DB) error {
		if err := bump(db, PlanCounter); err != nil {
			return err
		}
		tx := db.Model(&Plan{}).Where("name = ? AND spec = ? AND locked_by = ?", name, old, run).
			Updates(map[string]any{"spec": spec, "version": gorm.Expr("version + 1"), "author": actor.From(ctx).Label(), "updated_at": time.Now()})
		if tx.Error != nil {
			return tx.Error
		}
		if tx.RowsAffected == 0 {
			return ErrPlanChanged
		}
		return syncModules(db, name, spec)
	})
}

// PlanCounter is bumped first in every transaction that creates, deletes
// or changes the spec of a plan (what module expansion reads), so those
// writes run one at a time (a row lock on Postgres, the write lock on
// SQLite) and a check inside one sees no other write half done.
// Status, outputs and the run lock are not read by expansion and do not
// bump it. TestPlanWritesBumpCounter holds every such method to this.
const PlanCounter = "plans"

// SavePlanChecked creates the plan (create) or updates it if it is at
// ifVersion (0: any version), in one transaction after check passes. check
// reads through the Store it is given, which is that transaction: what it
// sees cannot change before the write.
func (s *Store) SavePlanChecked(ctx context.Context, p Plan, create bool, ifVersion int64, check func(*Store) error) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := bump(tx, PlanCounter); err != nil {
			return err
		}
		ts := &Store{db: tx, Reserved: s.Reserved}
		if check != nil {
			if err := check(ts); err != nil {
				return err
			}
		}
		if create {
			if err := ts.createPlan(ctx, p); err != nil {
				return err
			}
		} else if err := ts.updatePlanIf(ctx, p, ifVersion); err != nil {
			return err
		}
		return syncModules(tx, p.Name, p.Spec)
	})
}
