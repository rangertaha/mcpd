package store

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Secret is a stored secret. Value is sealed and never leaves the store
// in JSON.
type Secret struct {
	Scope       string    `json:"scope,omitempty" gorm:"primaryKey"` // "" is global, otherwise a plugin name
	Name        string    `json:"name" gorm:"primaryKey"`
	Value       []byte    `json:"-" gorm:"not null"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PutSecret stores a sealed value. An empty description keeps the old one.
func (s *Store) PutSecret(ctx context.Context, scope, name string, sealed []byte, description string) error {
	cols := []string{"value", "updated_at"}
	if description != "" {
		cols = append(cols, "description")
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "scope"}, {Name: "name"}},
			DoUpdates: clause.AssignmentColumns(cols),
		}).Create(&Secret{Scope: scope, Name: name, Value: sealed, Description: description}).Error; err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// SealedSecret returns a secret's sealed value.
func (s *Store) SealedSecret(ctx context.Context, scope, name string) ([]byte, error) {
	var x Secret
	err := s.with(ctx).Where("scope = ? AND name = ?", scope, name).Take(&x).Error
	return x.Value, notFound(err, "secret", qualified(scope, name))
}

// ListSecrets returns secrets in scope; all scopes when all is true.
// Values are not loaded.
func (s *Store) ListSecrets(ctx context.Context, scope string, all bool) ([]Secret, error) {
	var out []Secret
	q := s.with(ctx).Omit("value")
	if !all {
		q = q.Where("scope = ?", scope)
	}
	return out, q.Order("scope, name").Find(&out).Error
}

// DeleteSecret removes a secret.
func (s *Store) DeleteSecret(ctx context.Context, scope, name string) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := affected(tx.Where("scope = ? AND name = ?", scope, name).Delete(&Secret{}), "secret", qualified(scope, name)); err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}
