package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"reflect"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Plugin kinds.
const (
	KindTerraform = "terraform"
	KindMCP       = "mcp"
)

// Plugin is an installed Terraform provider or MCP server.
type Plugin struct {
	Name    string `json:"name" gorm:"primaryKey"`
	Kind    string `json:"kind" gorm:"not null;index"`
	Source  string `json:"source,omitempty"`  // owner/repo, or a local path
	Version string `json:"version,omitempty"` // release tag
	Path    string `json:"path,omitempty"`    // executable
	URL     string `json:"url,omitempty"`     // remote MCP endpoint, instead of Path
	// Transport for MCP servers: stdio (Path), http (Streamable HTTP, the
	// default for URL) or sse (the older HTTP+SSE transport).
	Transport string            `json:"transport,omitempty"`
	Args      []string          `json:"args,omitempty" gorm:"serializer:json"`
	Env       map[string]string `json:"env,omitempty" gorm:"serializer:json"`    // values may be secret references
	Config    map[string]any    `json:"config,omitempty" gorm:"serializer:json"` // provider configuration
	Enabled   bool              `json:"enabled"`
	// ConfigBy labels who last changed a setting that can carry a
	// secret or choose where one goes: config, env, args, URL or
	// transport (actor.Label). A person's secret goes only to settings a
	// person set. Unlabelled reads as an agent's.
	ConfigBy string `json:"config_by" gorm:"not null;default:'agent:default'"`

	InstalledAt time.Time `json:"installed_at" gorm:"autoCreateTime"`
	UpdatedAt   time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// ErrReserved is returned for a plugin record under a reserved name.
var ErrReserved = errors.New("reserved name")

// PutPlugin inserts or replaces a plugin, keeping its install time.
func (s *Store) PutPlugin(ctx context.Context, p Plugin) error {
	if s.Reserved != nil && s.Reserved(p.Name) {
		return fmt.Errorf("plugin name %q is a built-in provider (%w); give the plugin another name", p.Name, ErrReserved)
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		var cur Plugin
		err := tx.Where("name = ?", p.Name).Take(&cur).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			p.ConfigBy = actor.From(ctx).Label()
		case err != nil:
			return err
		case settingsChanged(cur, p):
			p.ConfigBy = actor.From(ctx).Label()
		default:
			p.ConfigBy = cur.ConfigBy
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "name"}},
			DoUpdates: clause.AssignmentColumns([]string{"kind", "source", "version", "path", "url", "transport", "args", "env", "config", "enabled", "config_by", "updated_at"}),
		}).Create(&p).Error; err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// GetPlugin returns one plugin.
func (s *Store) GetPlugin(ctx context.Context, name string) (Plugin, error) {
	var p Plugin
	err := s.with(ctx).Where("name = ?", name).Take(&p).Error
	return p, notFound(err, "plugin", name)
}

// ListPlugins returns plugins of kind ("" for all) whose name or source
// contains query, ordered by name.
func (s *Store) ListPlugins(ctx context.Context, kind, query string) ([]Plugin, error) {
	var out []Plugin
	q := s.with(ctx).Where(`name LIKE ? ESCAPE '\' OR source LIKE ? ESCAPE '\'`, like(query), like(query))
	if kind != "" {
		q = q.Where("kind = ?", kind)
	}
	return out, q.Order("name").Find(&out).Error
}

// DeletePlugin removes a plugin and its scoped secrets.
func (s *Store) DeletePlugin(ctx context.Context, name string) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := affected(tx.Where("name = ?", name).Delete(&Plugin{}), "plugin", name); err != nil {
			return err
		}
		if err := tx.Where("scope = ?", name).Delete(&Secret{}).Error; err != nil {
			return err
		}
		// Its profiles hold provider config and secret references: a
		// plugin installed later under this name must not inherit them.
		if err := tx.Where("plugin = ?", name).Delete(&Profile{}).Error; err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// DropPluginRecord deletes only a plugin's record, keeping its profiles
// and secrets, and reports whether there was one.
func (s *Store) DropPluginRecord(ctx context.Context, name string) (bool, error) {
	var dropped bool
	err := s.with(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("name = ?", name).Delete(&Plugin{})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		dropped = true
		return bump(tx, SettingsCounter)
	})
	return dropped, err
}

// RenamePlugin replaces the record of plugin from with p stored as to,
// with secrets (sealed, scoped to to) added, all in one transaction: on
// any failure nothing is written. A secret that exists already fails it.
// It keeps the install time, and bypasses Reserved for the old name,
// which is being vacated.
func (s *Store) RenamePlugin(ctx context.Context, from string, p Plugin, to string, secrets []Secret) error {
	if s.Reserved != nil && s.Reserved(to) {
		return fmt.Errorf("plugin name %q is a built-in provider (%w)", to, ErrReserved)
	}
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		for _, sec := range secrets {
			sec.Scope = to
			if err := tx.Create(&sec).Error; err != nil {
				return err
			}
		}
		p.Name = to
		if err := tx.Create(&p).Error; err != nil {
			return err
		}
		if err := affected(tx.Where("name = ?", from).Delete(&Plugin{}), "plugin", from); err != nil {
			return err
		}
		return bump(tx, SettingsCounter)
	})
}

// settingsChanged reports whether b changes a setting of a that can carry
// a secret or choose where one goes.
func settingsChanged(a, b Plugin) bool {
	return !reflect.DeepEqual(norm(a.Config), norm(b.Config)) || !reflect.DeepEqual(normS(a.Env), normS(b.Env)) ||
		!slices.Equal(a.Args, b.Args) || a.URL != b.URL || a.Transport != b.Transport || a.Path != b.Path
}

// norm treats a nil and an empty map alike, and compares values as JSON
// would store them.
func norm(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func normS(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}
