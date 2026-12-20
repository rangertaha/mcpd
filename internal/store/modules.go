package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlanModule records that plan Plan uses plan Module as a module, so the
// plans using one are an indexed lookup rather than a parse of every
// plan. Rows are kept in step with each plan's spec, in the transaction
// that writes it.
type PlanModule struct {
	Plan   string `gorm:"primaryKey"`
	Module string `gorm:"primaryKey;index:plan_modules_module"`
}

// specMigration names the counter recording that the stored specs were
// migrated (MigrateSpecs). It replaces plan_modules_v1, whose backfill
// skipped specs the strict parser refused.
const specMigration = "plan_specs_v1"

// ErrNoParser refuses a spec write when the store was opened without
// ModulesOf: the plans it uses could not be recorded.
var ErrNoParser = errors.New("store: no plan spec parser set (Store.ModulesOf)")

// syncModules replaces plan's rows with the modules spec uses (none for
// a deleted plan, spec ""), inside tx. A spec whose modules cannot be
// read fails the write: it never records "no users".
func (s *Store) syncModules(tx *gorm.DB, plan, spec string) error {
	if err := tx.Where("plan = ?", plan).Delete(&PlanModule{}).Error; err != nil {
		return err
	}
	if spec == "" {
		return nil
	}
	if s.ModulesOf == nil {
		return ErrNoParser
	}
	mods, err := s.ModulesOf(spec)
	if err != nil {
		return fmt.Errorf("plan %s: %w", plan, err)
	}
	if err := tx.Model(&Plan{}).Where("name = ? AND unreadable", plan).Update("unreadable", false).Error; err != nil {
		return err
	}
	return putModules(tx, plan, mods)
}

func putModules(tx *gorm.DB, plan string, mods []string) error {
	seen := map[string]bool{}
	rows := make([]PlanModule, 0, len(mods))
	for _, m := range mods {
		if m != "" && !seen[m] {
			seen[m] = true
			rows = append(rows, PlanModule{Plan: plan, Module: m})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

// ModuleUsers returns the plans that use plan name as a module directly,
// sorted.
func (s *Store) ModuleUsers(ctx context.Context, name string) ([]string, error) {
	var out []string
	err := s.with(ctx).Model(&PlanModule{}).Where("module = ? AND plan <> ?", name, name).Order("plan").Pluck("plan", &out).Error
	return out, err
}

// SpecMigration is what MigrateSpecs did: the plans it rewrote (this
// time), and every plan whose stored spec stays unreadable.
type SpecMigration struct {
	Rewritten  []string
	Unreadable []string
}

// MigrateSpecs brings the stored specs to what the current parser reads,
// once, using MigrateSpec, and rebuilds plan_modules from them. A spec
// whose meaning can be kept is rewritten as a new plan version (its
// author unchanged: a migration is nobody's save), with a "migrate"
// change row holding the original text. A spec that can't be is marked
// Unreadable and records no module uses; plan updates and deletes are
// refused while any exists (UnreadablePlans). It reports every
// unreadable plan on each call, not only the first.
func (s *Store) MigrateSpecs(ctx context.Context) (SpecMigration, error) {
	var res SpecMigration
	if s.ModulesOf == nil || s.MigrateSpec == nil {
		return res, ErrNoParser
	}
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&Counter{}).Where("name = ?", specMigration).Count(&n).Error; err != nil || n > 0 {
			return err
		}
		if err := bump(tx, PlanCounter); err != nil {
			return err
		}
		var plans []Plan
		if err := tx.Select("name", "spec", "version").Order("name").Find(&plans).Error; err != nil {
			return err
		}
		for _, p := range plans {
			canon, changed, err := s.MigrateSpec(p.Spec)
			if err != nil {
				if err := tx.Where("plan = ?", p.Name).Delete(&PlanModule{}).Error; err != nil {
					return err
				}
				if err := tx.Model(&Plan{}).Where("name = ?", p.Name).Update("unreadable", true).Error; err != nil {
					return err
				}
				continue
			}
			if changed {
				up := tx.Model(&Plan{}).Where("name = ? AND version = ?", p.Name, p.Version).
					Updates(map[string]any{"spec": canon, "version": p.Version + 1, "updated_at": time.Now()})
				if up.Error != nil {
					return up.Error
				}
				orig, err := json.Marshal(p.Spec)
				if err != nil {
					return err
				}
				if err := tx.Create(&Change{Plan: p.Name, Address: "plan", Action: "migrate", Status: "ok", Before: JSON(orig),
					Output: fmt.Sprintf("stored spec rewritten as version %d, the form the strict parser reads; it means what version %d meant", p.Version+1, p.Version)}).Error; err != nil {
					return err
				}
				res.Rewritten = append(res.Rewritten, p.Name)
			}
			if err := s.syncModules(tx, p.Name, canon); err != nil {
				return err
			}
		}
		return bump(tx, specMigration)
	})
	if err != nil {
		return res, err
	}
	res.Unreadable, err = s.UnreadablePlans(ctx)
	return res, err
}

// ErrUnreadableSpecs refuses a plan update or delete while a stored spec
// is unreadable: the modules that plan uses are unknown, so the users
// check can't be trusted. A person can force it.
var ErrUnreadableSpecs = errors.New("stored plans can't be read, so the plans they use as modules are unknown")

// UnreadablePlans returns the plans whose stored spec is unreadable,
// sorted.
func (s *Store) UnreadablePlans(ctx context.Context) ([]string, error) {
	var out []string
	err := s.with(ctx).Model(&Plan{}).Where("unreadable").Order("name").Pluck("name", &out).Error
	return out, err
}
