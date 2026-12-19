package store

import (
	"context"
	"time"

	"gorm.io/gorm/clause"
)

// ForwardSet is a saved group of port forwards through one host, such as
// the services a development stack needs.
type ForwardSet struct {
	Name      string    `json:"name" gorm:"primaryKey"`
	Target    string    `json:"target" gorm:"not null"` // PLAN/NAME of a host
	Resource  string    `json:"resource,omitempty"`     // clusters: pod/NAME, svc/NAME or deploy/NAME
	Namespace string    `json:"namespace,omitempty"`    // clusters
	Specs     []string  `json:"specs" gorm:"serializer:json"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// PutForwardSet saves a forward set.
func (s *Store) PutForwardSet(ctx context.Context, f ForwardSet) error {
	return s.with(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&f).Error
}

// GetForwardSet returns a forward set.
func (s *Store) GetForwardSet(ctx context.Context, name string) (ForwardSet, error) {
	var f ForwardSet
	err := s.with(ctx).Where("name = ?", name).Take(&f).Error
	return f, notFound(err, "forward set", name)
}

// ForwardSets lists saved forward sets.
func (s *Store) ForwardSets(ctx context.Context) ([]ForwardSet, error) {
	var out []ForwardSet
	return out, s.with(ctx).Order("name").Find(&out).Error
}

// DeleteForwardSet removes a forward set.
func (s *Store) DeleteForwardSet(ctx context.Context, name string) error {
	return affected(s.with(ctx).Where("name = ?", name).Delete(&ForwardSet{}), "forward set", name)
}
