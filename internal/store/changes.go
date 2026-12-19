package store

import (
	"context"
	"slices"
	"time"
)

// Change actions.
const (
	ActionCreate  = "create"
	ActionRead    = "read"
	ActionUpdate  = "update"
	ActionReplace = "replace"
	ActionDelete  = "delete"
	ActionNoop    = "no-op"
	// ActionForget removes from state an object already deleted outside
	// mcpd: nothing is sent to the provider.
	ActionForget = "forget"
)

// Change records one operation within a run: the state before and after
// it, and the output it produced (provider diagnostics).
type Change struct {
	ID      int64     `json:"id" gorm:"primaryKey"`
	Run     int64     `json:"run" gorm:"not null;index"`
	Plan    string    `json:"plan" gorm:"not null;index:changes_addr"`
	Address string    `json:"address" gorm:"not null;index:changes_addr"`
	Action  string    `json:"action" gorm:"not null"`
	Status  string    `json:"status" gorm:"not null"` // ok, failed, planned
	Before  JSON      `json:"before" gorm:"type:text"`
	After   JSON      `json:"after" gorm:"type:text"`
	Output  string    `json:"output,omitempty"`
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at" gorm:"autoCreateTime"`
}

// AddChange records a change.
func (s *Store) AddChange(ctx context.Context, c Change) (int64, error) {

	err := s.with(ctx).Create(&c).Error
	return c.ID, err
}

// ChangeFilter selects changes. Zero fields match everything.
type ChangeFilter struct {
	Plan    string
	Run     int64
	Address string
	Limit   int
}

// Changes returns the latest matching changes (up to f.Limit, default
// 500), oldest first.
func (s *Store) Changes(ctx context.Context, f ChangeFilter) ([]Change, error) {
	out, _, err := s.History(ctx, f)
	return out, err
}

// maxHistory is the most changes History returns at once.
var maxHistory = 5000

// History is Changes, also saying whether older changes were left out.
// It returns at most 5000 changes.
func (s *Store) History(ctx context.Context, f ChangeFilter) (out []Change, more bool, err error) {
	if f.Limit <= 0 {
		f.Limit = 500
	}
	f.Limit = min(f.Limit, maxHistory)
	// Newest first, one extra to tell whether there are more; then put
	// back in time order.
	q := s.with(ctx).Order("id DESC").Limit(f.Limit + 1)
	if f.Plan != "" {
		q = q.Where("plan = ?", f.Plan)
	}
	if f.Run != 0 {
		q = q.Where("run = ?", f.Run)
	}
	if f.Address != "" {
		q = q.Where("address = ?", f.Address)
	}
	if err := q.Find(&out).Error; err != nil {
		return nil, false, err
	}
	if len(out) > f.Limit {
		out, more = out[:f.Limit], true
	}
	slices.Reverse(out)
	return out, more, nil
}

// PlanOutputs returns a plan's outputs from its last apply.
func (s *Store) PlanOutputs(ctx context.Context, name string) (map[string]any, error) {
	p, err := s.GetPlan(ctx, name)
	if p.Outputs == nil {
		p.Outputs = map[string]any{}
	}
	return p.Outputs, err
}
