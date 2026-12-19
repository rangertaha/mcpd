package store

import (
	"context"
	"time"

	"gorm.io/gorm/clause"
)

// ProviderLock pins the exact provider version a plan uses, like
// Terraform's dependency lock file: later runs launch the same binary
// and refuse one whose hash changed.
type ProviderLock struct {
	Plan    string `json:"plan" gorm:"primaryKey"`
	Name    string `json:"name" gorm:"primaryKey"` // local plugin name
	Source  string `json:"source" gorm:"not null"` // registry.terraform.io/hashicorp/aws
	Version string `json:"version" gorm:"not null;index:locks_version,priority:2"`
	// Hashes maps a platform (linux_amd64) to the SHA-256 of the provider
	// binary for it, so a lock made on one platform works on another.
	Hashes    map[string]string `json:"hashes" gorm:"serializer:json;not null"`
	Plugin    string            `json:"-" gorm:"column:plugin;not null;index:locks_version,priority:1"`
	UpdatedAt time.Time         `json:"updated_at" gorm:"autoUpdateTime"`
}

// PutLock records or replaces a plan's lock for one provider.
func (s *Store) PutLock(ctx context.Context, l ProviderLock) error {
	l.Plugin = l.Name
	return s.with(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&l).Error
}

// Locks returns a plan's provider locks.
func (s *Store) Locks(ctx context.Context, plan string) ([]ProviderLock, error) {
	var out []ProviderLock
	err := s.with(ctx).Where("plan = ?", plan).Order("name").Find(&out).Error
	return out, err
}

// GetLock returns one lock.
func (s *Store) GetLock(ctx context.Context, plan, name string) (ProviderLock, error) {
	var l ProviderLock
	err := s.with(ctx).Where("plan = ? AND name = ?", plan, name).Take(&l).Error
	return l, notFound(err, "provider lock", plan+"/"+name)
}

// DeleteLocks removes a plan's locks (all of them when name is empty),
// so the next run resolves versions again, like terraform init -upgrade.
func (s *Store) DeleteLocks(ctx context.Context, plan, name string) error {
	q := s.with(ctx).Where("plan = ?", plan)
	if name != "" {
		q = q.Where("name = ?", name)
	}
	return q.Delete(&ProviderLock{}).Error
}

// LockedVersions lists the versions of a plugin that any plan has locked.
func (s *Store) LockedVersions(ctx context.Context, plugin string) ([]string, error) {
	var out []string
	err := s.with(ctx).Model(&ProviderLock{}).Where("plugin = ?", plugin).Distinct().Pluck("version", &out).Error
	return out, err
}
