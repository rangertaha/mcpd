package store

import (
	"context"
	"errors"
	"github.com/rangertaha/mcpd/internal/actor"
	"gorm.io/gorm"
	"strings"
	"time"

	"gorm.io/gorm/clause"
)

// ResourcePlanPrefix starts the names of the one-resource plans that the
// provider commands (mcpd p ...) manage. Plan listings hide them.
const ResourcePlanPrefix = "p."

// CatalogEntry caches a provider's catalog (derived from its schema) so
// commands and help never start the provider.
type CatalogEntry struct {
	Plugin    string    `gorm:"primaryKey"`
	Version   string    `gorm:"primaryKey"`
	Data      string    `gorm:"not null"`
	UpdatedAt time.Time `gorm:"autoUpdateTime"`
}

// Profile is a named provider configuration.
type Profile struct {
	Plugin string         `json:"plugin" gorm:"primaryKey"`
	Name   string         `json:"name" gorm:"primaryKey"`
	Config map[string]any `json:"config" gorm:"serializer:json"`
	// Defaults are attribute values used by every type that has the
	// attribute, unless given (such as location or resource_group_name).
	Defaults map[string]string `json:"defaults,omitempty" gorm:"serializer:json"`
	// ConfigBy labels who last changed Config (actor.Label); see
	// Plugin.ConfigBy.
	ConfigBy  string    `json:"config_by" gorm:"not null;default:'agent:default'"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// PutCatalog stores a provider's catalog.
func (s *Store) PutCatalog(ctx context.Context, plugin, version, data string) error {
	return s.with(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&CatalogEntry{Plugin: plugin, Version: version, Data: data}).Error
}

// GetCatalog returns a cached catalog.
func (s *Store) GetCatalog(ctx context.Context, plugin, version string) (string, error) {
	var e CatalogEntry
	err := s.with(ctx).Where("plugin = ? AND version = ?", plugin, version).Take(&e).Error
	return e.Data, notFound(err, "catalog", plugin+"@"+version)
}

// DeleteCatalogs forgets every cached catalog of a plugin.
func (s *Store) DeleteCatalogs(ctx context.Context, plugin string) error {
	return s.with(ctx).Where("plugin = ?", plugin).Delete(&CatalogEntry{}).Error
}

// PutProfile stores a named provider configuration.
func (s *Store) PutProfile(ctx context.Context, p Profile) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var cur Profile
		err := tx.Where("plugin = ? AND name = ?", p.Plugin, p.Name).Take(&cur).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			p.ConfigBy = actor.From(ctx).Label()
		case err != nil:
			return err
		case norm(cur.Config) != norm(p.Config):
			p.ConfigBy = actor.From(ctx).Label()
		default:
			p.ConfigBy = cur.ConfigBy
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&p).Error; err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// GetProfile returns a named provider configuration.
func (s *Store) GetProfile(ctx context.Context, plugin, name string) (Profile, error) {
	var p Profile
	err := s.with(ctx).Where("plugin = ? AND name = ?", plugin, name).Take(&p).Error
	return p, notFound(err, "profile", plugin+"/"+name)
}

// Profiles lists a plugin's named configurations.
func (s *Store) Profiles(ctx context.Context, plugin string) ([]Profile, error) {
	var out []Profile
	return out, s.with(ctx).Where("plugin = ?", plugin).Order("name").Find(&out).Error
}

// DeleteProfile removes a named configuration.
func (s *Store) DeleteProfile(ctx context.Context, plugin, name string) error {
	return affected(s.with(ctx).Where("plugin = ? AND name = ?", plugin, name).Delete(&Profile{}), "profile", plugin+"/"+name)
}

// PlansWithPrefix lists plans whose names start with prefix, in name
// order, after the name given (for paging).
func (s *Store) PlansWithPrefix(ctx context.Context, prefix, after string, limit int) ([]Plan, error) {
	var out []Plan
	q := s.with(ctx).Where(`name LIKE ? ESCAPE '\'`, likePrefix(prefix)).Order("name")
	if after != "" {
		q = q.Where("name > ?", after)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	return out, q.Find(&out).Error
}

func likePrefix(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(p) + "%"
}
