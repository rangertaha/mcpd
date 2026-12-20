package store

import (
	"context"
	"encoding/json"
	"sort"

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

// modulesOf returns the plans spec uses as modules, sorted and without
// duplicates. A spec that does not parse uses none (it cannot expand).
func modulesOf(spec string) []string {
	var s struct {
		Modules map[string]*struct {
			Plan string `json:"plan"`
		} `json:"modules"`
	}
	if json.Unmarshal([]byte(spec), &s) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range s.Modules {
		if m != nil && m.Plan != "" && !seen[m.Plan] {
			seen[m.Plan] = true
			out = append(out, m.Plan)
		}
	}
	sort.Strings(out)
	return out
}

// syncModules replaces plan's rows with the modules spec uses (none for
// a deleted plan, spec ""), inside tx.
func syncModules(tx *gorm.DB, plan, spec string) error {
	if err := tx.Where("plan = ?", plan).Delete(&PlanModule{}).Error; err != nil {
		return err
	}
	mods := modulesOf(spec)
	if len(mods) == 0 {
		return nil
	}
	rows := make([]PlanModule, len(mods))
	for i, m := range mods {
		rows[i] = PlanModule{Plan: plan, Module: m}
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

// backfillModules fills plan_modules from the stored specs once, for a
// database made before the table existed.
func (s *Store) backfillModules(ctx context.Context) error {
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
			if err := syncModules(tx, p.Name, p.Spec); err != nil {
				return err
			}
		}
		return bump(tx, modulesBackfill)
	})
}
