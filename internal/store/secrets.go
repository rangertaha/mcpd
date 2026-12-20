package store

import (
	"context"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Secret is a stored secret. Value is sealed and never leaves the store
// in JSON.
type Secret struct {
	Scope       string `json:"scope,omitempty" gorm:"primaryKey"` // "" is global, otherwise a plugin name
	Name        string `json:"name" gorm:"primaryKey"`
	Value       []byte `json:"-" gorm:"not null"`
	Description string `json:"description,omitempty"`
	// Owner labels who set the value (actor.Label). Only its owner or
	// a person may replace or delete it.
	Owner     string    `json:"owner" gorm:"not null;default:'agent:default'"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ErrNotOwner refuses an agent's change to a secret it does not own.
var ErrNotOwner = errors.New("secret is owned by someone else")

// PutSecret stores a sealed secret, owned by whoever ctx says asks. An
// agent may replace only a secret it owns; a person may replace any and
// becomes its owner.
func (s *Store) PutSecret(ctx context.Context, scope, name string, sealed []byte, description string) error {
	who := actor.From(ctx)
	cols := []string{"value", "updated_at", "owner"}
	if description != "" {
		cols = append(cols, "description")
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := mayReplace(tx, who, scope, name); err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "scope"}, {Name: "name"}},
			DoUpdates: clause.AssignmentColumns(cols),
		}).Create(&Secret{Scope: scope, Name: name, Value: sealed, Description: description, Owner: who.Label()}).Error; err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// mayReplace refuses who changing an existing secret it does not own,
// unless who is a person.
func mayReplace(tx *gorm.DB, who actor.Actor, scope, name string) error {
	if who.IsPerson() {
		return nil
	}
	var cur Secret
	err := tx.Select("owner").Where("scope = ? AND name = ?", scope, name).Take(&cur).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur.Owner != who.Label() {
		return fmt.Errorf("secret %s: %w (%s); a person can change it", qualified(scope, name), ErrNotOwner, actor.ParseLabel(cur.Owner).Kind)
	}
	return nil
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
		if err := mayReplace(tx, actor.From(ctx), scope, name); err != nil {
			return err
		}
		if err := affected(tx.Where("scope = ? AND name = ?", scope, name).Delete(&Secret{}), "secret", qualified(scope, name)); err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// SecretRecord returns a secret with its sealed value and owner.
func (s *Store) SecretRecord(ctx context.Context, scope, name string) (Secret, error) {
	var x Secret
	err := s.with(ctx).Where("scope = ? AND name = ?", scope, name).Take(&x).Error
	return x, notFound(err, "secret", qualified(scope, name))
}

// ownersBackfill names the counter recording that secrets.owner was set
// from the older by_agent column.
const ownersBackfill = "secret_owners_v1"

// backfillOwners sets each secret's owner from by_agent once, for a
// database made before owners were kept: by_agent false was set by a
// person at the CLI.
func (s *Store) backfillOwners(ctx context.Context) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&Counter{}).Where("name = ?", ownersBackfill).Count(&n).Error; err != nil || n > 0 {
			return err
		}
		if tx.Migrator().HasColumn("secrets", "by_agent") {
			if err := tx.Exec(`UPDATE secrets SET owner = CASE WHEN by_agent THEN 'agent:default' ELSE 'person:default' END`).Error; err != nil {
				return err
			}
			if err := bump(tx, SettingsCounter); err != nil {
				return err
			}
		}
		return bump(tx, ownersBackfill)
	})
}
