package store

import (
	"context"

	"gorm.io/gorm"
)

// Counter is a named number bumped on every change of some kind, so other
// processes sharing the database can tell that something changed.
type Counter struct {
	Name  string `gorm:"primaryKey"`
	Value int64  `gorm:"not null"`
}

// SettingsCounter is bumped whenever a secret or a plugin's settings
// change: running MCP sessions compare it before each call.
const SettingsCounter = "settings"

func bump(tx *gorm.DB, name string) error {
	return tx.Exec("INSERT INTO counters (name, value) VALUES (?, 1) ON CONFLICT (name) DO UPDATE SET value = counters.value + 1", name).Error
}

// SettingsEpoch returns the settings counter: it changes whenever a
// secret or plugin changes, in this process or any other.
func (s *Store) SettingsEpoch(ctx context.Context) (int64, error) {
	var c Counter
	err := s.with(ctx).Where("name = ?", SettingsCounter).Limit(1).Find(&c).Error
	return c.Value, err
}
