package store

import (
	"context"

	"gorm.io/gorm"
)

// Edge kinds.
const (
	EdgeReference = "reference"  // the node's config references the target
	EdgeDependsOn = "depends_on" // declared with depends_on
)

// Edge is a dependency between two nodes of a plan: From depends on To.
// Nodes and edges form an adjacency list that recursive SQL walks the
// same way on SQLite and PostgreSQL.
type Edge struct {
	Plan string `json:"plan" gorm:"primaryKey;index:edges_to,priority:1"`
	From string `json:"from" gorm:"primaryKey;column:from_node;index:edges_to,priority:3"`
	To   string `json:"to" gorm:"primaryKey;column:to_node;index:edges_to,priority:2"`
	Kind string `json:"kind" gorm:"not null"`
}

// SetEdges replaces a plan's whole edge set.
func (s *Store) SetEdges(ctx context.Context, plan string, edges []Edge) error {
	return s.with(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("plan = ?", plan).Delete(&Edge{}).Error; err != nil {
			return err
		}
		if len(edges) == 0 {
			return nil
		}
		for i := range edges {
			edges[i].Plan = plan
		}
		return tx.Create(&edges).Error
	})
}

// Edges returns a plan's edges.
func (s *Store) Edges(ctx context.Context, plan string) ([]Edge, error) {
	var out []Edge
	return out, s.with(ctx).Where("plan = ?", plan).Order("from_node, to_node").Find(&out).Error
}

// Walk returns every node reachable from address, following edges
// downstream (the nodes that depend on it) or upstream (what it depends on).
func (s *Store) Walk(ctx context.Context, plan, address string, downstream bool) ([]string, error) {
	next, start := "e.from_node", "to_node"
	join := "e.to_node = w.node"
	if !downstream {
		next, start, join = "e.to_node", "from_node", "e.from_node = w.node"
	}
	sql := `WITH RECURSIVE w(node) AS (
		SELECT ` + map[bool]string{true: "from_node", false: "to_node"}[downstream] + ` FROM edges WHERE plan = ? AND ` + start + ` = ?
		UNION
		SELECT ` + next + ` FROM edges e JOIN w ON ` + join + ` WHERE e.plan = ?
	) SELECT node FROM w ORDER BY node`
	var out []string
	return out, s.with(ctx).Raw(sql, plan, address, plan).Scan(&out).Error
}
