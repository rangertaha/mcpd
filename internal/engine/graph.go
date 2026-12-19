package engine

import (
	"fmt"
	"sort"
	"strings"
)

// Graph is a plan's dependency graph. Edges point from a node to the
// nodes it depends on. Addresses are resource.NAME or data.NAME.
type Graph struct {
	Deps map[string][]string
}

// Graph builds the dependency graph from references and depends_on.
func (s *Spec) Graph() (*Graph, error) {
	g := &Graph{Deps: map[string][]string{}}
	var errs []string
	addNode := func(addr string, body any, explicit []string) {
		seen := map[string]bool{}
		var deps []string
		for _, e := range badRefs(body) {
			errs = append(errs, fmt.Sprintf("%s: %v", addr, e))
		}
		for _, r := range refsIn(body) {
			if r.Kind == "secret" || r.Kind == "context" {
				continue
			}
			if err := s.checkRef(r); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", addr, err))
				continue
			}
			if r.Kind == "var" || r.Kind == "module" {
				continue // module references are replaced when modules expand
			}
			if a := r.Address(); !seen[a] {
				seen[a] = true
				deps = append(deps, a)
			}
		}
		for _, d := range explicit {
			if strings.HasPrefix(d, "module.") && s.Modules[strings.TrimPrefix(d, "module.")] != nil {
				continue // expanded to the module's nodes
			}
			r, err := parseRef(d)
			if err != nil || (r.Kind != "resource" && r.Kind != "data") || len(r.Path) > 0 {
				errs = append(errs, fmt.Sprintf("%s: depends_on %q: want resource.NAME or data.NAME", addr, d))
				continue
			}
			if err := s.checkRef(r); err != nil {
				errs = append(errs, fmt.Sprintf("%s: depends_on: %v", addr, err))
				continue
			}
			if !seen[d] {
				seen[d] = true
				deps = append(deps, d)
			}
		}
		sort.Strings(deps)
		g.Deps[addr] = deps
	}
	for n, d := range s.Data {
		if d != nil {
			addNode("data."+n, d.Config, d.DependsOn)
		}
	}
	for n, r := range s.Resources {
		if r == nil {
			continue
		}
		addr := "resource." + n
		addNode(addr, r.Config, r.DependsOn)
		for _, tr := range r.lifecycle().ReplaceTriggeredBy {
			ref, err := parseRef(tr)
			if err != nil || ref.Kind != "resource" {
				errs = append(errs, fmt.Sprintf("%s: replace_triggered_by %q: want resource.NAME or resource.NAME.attr", addr, tr))
				continue
			}
			if err := s.checkRef(ref); err != nil {
				errs = append(errs, fmt.Sprintf("%s: replace_triggered_by: %v", addr, err))
				continue
			}
			if a := ref.Address(); a != addr && !contains(g.Deps[addr], a) {
				g.Deps[addr] = append(g.Deps[addr], a)
				sort.Strings(g.Deps[addr])
			}
		}
		for _, p := range r.lifecycle().IgnoreChanges {
			if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".") {
				errs = append(errs, fmt.Sprintf("%s: ignore_changes %q: want an attribute name, name.key, or all", addr, p))
			}
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, fmt.Errorf("plan spec: %s", strings.Join(errs, "; "))
	}
	return g, nil
}

// Order returns the nodes in dependency order, grouped into levels that
// can run in parallel. It fails on a cycle, naming the nodes in it.
func (g *Graph) Order() ([][]string, error) {
	indeg := map[string]int{}
	users := map[string][]string{}
	for n, deps := range g.Deps {
		indeg[n] += 0
		for _, d := range deps {
			indeg[n]++
			users[d] = append(users[d], n)
		}
	}
	var level []string
	for n, d := range indeg {
		if d == 0 {
			level = append(level, n)
		}
	}
	var out [][]string
	done := 0
	for len(level) > 0 {
		sort.Strings(level)
		out = append(out, level)
		done += len(level)
		var next []string
		for _, n := range level {
			for _, u := range users[n] {
				if indeg[u]--; indeg[u] == 0 {
					next = append(next, u)
				}
			}
		}
		level = next
	}
	if done != len(indeg) {
		var cyc []string
		for n, d := range indeg {
			if d > 0 {
				cyc = append(cyc, n)
			}
		}
		sort.Strings(cyc)
		return nil, fmt.Errorf("plan spec: dependency cycle among %s", strings.Join(cyc, ", "))
	}
	return out, nil
}

// Dependents returns every node that depends on addr, directly or not.
func (g *Graph) Dependents(addr string) []string {
	users := map[string][]string{}
	for n, deps := range g.Deps {
		for _, d := range deps {
			users[d] = append(users[d], n)
		}
	}
	seen := map[string]bool{}
	var walk func(string)
	walk = func(a string) {
		for _, u := range users[a] {
			if !seen[u] {
				seen[u] = true
				walk(u)
			}
		}
	}
	walk(addr)
	out := keys(seen)
	return out
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
