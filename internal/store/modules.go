package store

import (
	"context"
	"errors"
	"fmt"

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

// modulesBackfill names the counter recording that plan_modules was
// filled from the specs already stored.
const modulesBackfill = "plan_modules_v1"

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

// BackfillModules fills plan_modules from the stored specs once, for a
// database made before the table existed, using ModulesOf. A stored spec
// it cannot read cannot run either (the engine reads it the same way):
// it records no uses.
func (s *Store) BackfillModules(ctx context.Context) error {
	if s.ModulesOf == nil {
		return ErrNoParser
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&Counter{}).Where("name = ?", modulesBackfill).Count(&n).Error; err != nil || n > 0 {
			return err
		}
		if err := bump(tx, PlanCounter); err != nil {
			return err
		}
		var plans []Plan
		if err := tx.Select("name", "spec").Find(&plans).Error; err != nil {
			return err
		}
		for _, p := range plans {
			mods, err := s.ModulesOf(p.Spec)
			if err != nil {
				continue
			}
			if err := tx.Where("plan = ?", p.Name).Delete(&PlanModule{}).Error; err != nil {
				return err
			}
			if err := putModules(tx, p.Name, mods); err != nil {
				return err
			}
		}
		return bump(tx, modulesBackfill)
	})
}
