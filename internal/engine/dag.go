package engine

import (
	"context"
	"sort"
	"sync"
)

// Node statuses in a report.
const (
	StatusOK        = "ok"
	StatusFailed    = "failed"
	StatusSkipped   = "skipped"
	StatusPlanned   = "planned"
	StatusCancelled = "cancelled"
)

// walk runs fn for every node of deps once all its dependencies have
// succeeded, at most parallelism at a time. A node whose dependency
// failed or was skipped is skipped. It returns each node's status.
func walk(ctx context.Context, deps map[string][]string, parallelism int, fn func(context.Context, string) error) map[string]string {
	if parallelism < 1 {
		parallelism = 1
	}
	users := map[string][]string{}
	waiting := map[string]int{}
	for n, ds := range deps {
		waiting[n] = len(ds)
		for _, d := range ds {
			users[d] = append(users[d], n)
		}
	}
	status := make(map[string]string, len(deps))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, parallelism)

	var finish func(n, st string)
	start := func(n string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				finish(n, StatusSkipped)
				return
			}
			err := fn(ctx, n)
			<-sem
			if err != nil {
				finish(n, StatusFailed)
			} else {
				finish(n, StatusOK)
			}
		}()
	}
	// finish records a node's status and releases or skips its users.
	finish = func(n, st string) {
		mu.Lock()
		status[n] = st
		var ready, skip []string
		for _, u := range users[n] {
			if _, done := status[u]; done {
				continue
			}
			if st != StatusOK {
				skip = append(skip, u)
				continue
			}
			if waiting[u]--; waiting[u] == 0 {
				ready = append(ready, u)
			}
		}
		mu.Unlock()
		sort.Strings(ready)
		for _, u := range ready {
			start(u)
		}
		for _, u := range skip {
			mu.Lock()
			_, done := status[u]
			mu.Unlock()
			if !done {
				finish(u, StatusSkipped)
			}
		}
	}
	var roots []string
	for n, w := range waiting {
		if w == 0 {
			roots = append(roots, n)
		}
	}
	sort.Strings(roots)
	for _, n := range roots {
		start(n)
	}
	wg.Wait()
	return status
}

// reverse flips a dependency map, for destroying in reverse order.
func reverse(deps map[string][]string) map[string][]string {
	out := make(map[string][]string, len(deps))
	for n := range deps {
		out[n] = nil
	}
	for n, ds := range deps {
		for _, d := range ds {
			if _, ok := out[d]; ok {
				out[d] = append(out[d], n)
			}
		}
	}
	for n := range out {
		sort.Strings(out[n])
	}
	return out
}
