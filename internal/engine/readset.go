package engine

import (
	"context"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"slices"
	"sort"

	"github.com/rangertaha/mcpd/internal/store"
)

// ErrStaleRead is returned when something a save was checked against
// changed before the save could be written. It is a store.ErrConflict.
var ErrStaleRead = fmt.Errorf("changed since the save was checked: %w", store.ErrConflict)

// ReadSet records what a save's checks read from the store: the version
// of every plan loaded (as a module, or as a plan using the one being
// saved) and every list of a plan's users. Revalidating it in the write's
// transaction (Engine.Unchanged) means the save lands only on the state
// it was checked against, without pinning modules: plans still get their
// modules' later versions. Save-time checks that read more add to it.
type ReadSet struct {
	plans map[string]int64    // version read; 0: did not exist
	users map[string][]string // ModuleUsers results, sorted
	// authors are the labels of the plan versions read (Plan.Author).
	authors map[string]string
}

// NewReadSet returns an empty read set.
func NewReadSet() *ReadSet {
	return &ReadSet{plans: map[string]int64{}, users: map[string][]string{}, authors: map[string]string{}}
}

func (rs *ReadSet) plan(name string, version int64) {
	if rs == nil {
		return
	}
	if _, ok := rs.plans[name]; !ok { // the first read is what checks used
		rs.plans[name] = version
	}
}

func (rs *ReadSet) author(name, label string) {
	if rs == nil {
		return
	}
	if rs.authors == nil {
		rs.authors = map[string]string{}
	}
	if _, ok := rs.authors[name]; !ok {
		rs.authors[name] = label
	}
}

// authorOf is the most restrictive of who asks (ctx), the author of plan
// version p and every plan version expansion read (rs): a run is an
// agent's as soon as any of them is.
func authorOf(ctx context.Context, p store.Plan, rs *ReadSet) actor.Actor {
	as := []actor.Actor{actor.From(ctx), actor.ParseLabel(p.Author)}
	if rs != nil {
		names := make([]string, 0, len(rs.authors))
		for n := range rs.authors {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			as = append(as, actor.ParseLabel(rs.authors[n]))
		}
	}
	return actor.Restrict(as...)
}

func (rs *ReadSet) usersOf(name string, users []string) {
	if rs == nil {
		return
	}
	if _, ok := rs.users[name]; !ok {
		rs.users[name] = sorted(users)
	}
}

// Plans is the number of plans recorded.
func (rs *ReadSet) Plans() int { return len(rs.plans) }

// Unchanged checks, through st (the write's transaction), that every plan
// rs recorded is still at the version read and every users list is the
// same; otherwise it returns an ErrStaleRead.
func (e *Engine) Unchanged(ctx context.Context, st *store.Store, rs *ReadSet) error {
	if rs == nil {
		return nil
	}
	names := make([]string, 0, len(rs.plans))
	for n := range rs.plans {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		var now int64
		p, err := st.GetPlan(ctx, n)
		switch {
		case err == nil:
			now = p.Version
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		if now != rs.plans[n] {
			return fmt.Errorf("plan %s %w", n, ErrStaleRead)
		}
	}
	for n, was := range rs.users {
		now, err := moduleUsers(ctx, st, n)
		if err != nil {
			return err
		}
		if !slices.Equal(sorted(now), was) {
			return fmt.Errorf("the plans using %s %w", n, ErrStaleRead)
		}
	}
	return nil
}

// loadFrom reads modules from st, recording what it read in rs (nil:
// not recorded).
func loadFrom(st *store.Store, rs *ReadSet) Loader {
	return func(ctx context.Context, name string) (*Spec, error) {
		p, err := st.GetPlan(ctx, name)
		if errors.Is(err, store.ErrNotFound) {
			rs.plan(name, 0)
		}
		if err != nil {
			return nil, err
		}
		rs.plan(name, p.Version)
		rs.author(name, p.Author)
		s, err := Parse([]byte(p.Spec))
		if err != nil {
			return nil, fmt.Errorf("plan %s: %w", name, err)
		}
		return s, nil
	}
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}
