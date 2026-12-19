package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/zclconf/go-cty/cty"
	"sort"
	"strconv"
	"strings"
)

// MaxModuleDepth limits module nesting.
const MaxModuleDepth = 16

// Loader returns the spec of a saved plan, for use as a module.
type Loader func(ctx context.Context, plan string) (*Spec, error)

// Expand replaces a plan's modules with their nodes, so the whole
// composition runs as one DAG. A module's nodes are named
// MODULE/NAME (nested: OUTER/INNER/NAME); its inputs and outputs are
// substituted as expressions, so references across module boundaries
// become ordinary dependencies. A spec without modules is returned as is.
func Expand(ctx context.Context, s *Spec, load Loader) (*Spec, error) {
	return expandAs(ctx, "", s, load)
}

// expandAs is Expand for the saved plan name (if any), so a module that
// leads back to it is refused as a cycle.
func expandAs(ctx context.Context, name string, s *Spec, load Loader) (*Spec, error) {
	var stack []string
	if name != "" {
		stack = []string{name}
	}
	out, err := expand(ctx, s, load, stack, 0)
	if err != nil {
		return nil, err
	}
	if len(s.Modules) > 0 {
		if err := out.Validate(); err != nil {
			return nil, fmt.Errorf("expanded plan: %w", err)
		}
	}
	return out, nil
}

// expand inlines s's modules. stack holds the plans above s, for cycle
// checks (it may start with s's own name); depth is how many module
// levels s is below the plan being expanded, whatever the stack holds.
func expand(ctx context.Context, s *Spec, load Loader, stack []string, depth int) (*Spec, error) {
	if len(s.Modules) == 0 {
		return s, nil
	}
	if depth >= MaxModuleDepth {
		return nil, fmt.Errorf("modules nested more than %d deep: %s", MaxModuleDepth, strings.Join(stack, " > "))
	}
	out := s.shallowCopy()
	out.Modules = nil
	out.expanded = true
	order, err := moduleOrder(s)
	if err != nil {
		return nil, err
	}
	outputs := map[string]map[string]any{} // module -> output -> expression (in this plan)
	members := map[string][]string{}       // module -> node addresses
	for _, name := range order {
		m := s.Modules[name]
		for _, p := range stack {
			if p == m.Plan {
				return nil, fmt.Errorf("module %s: plan %s uses itself (%s > %s)", name, m.Plan, strings.Join(stack, " > "), m.Plan)
			}
		}
		child, err := load(ctx, m.Plan)
		if err != nil {
			return nil, fmt.Errorf("module %s: %w", name, err)
		}
		if child, err = expand(ctx, child, load, append(stack, m.Plan), depth+1); err != nil {
			return nil, fmt.Errorf("module %s: %w", name, err)
		}
		// Inputs may use outputs of modules already expanded.
		inputs := map[string]any{}
		for k, v := range m.Inputs {
			if _, ok := child.Inputs[k]; !ok {
				return nil, fmt.Errorf("module %s: plan %s has no input %q (inputs: %s)", name, m.Plan, k, strings.Join(sortedKeys(child.Inputs), ", "))
			}
			if inputs[k], err = substitute(v, moduleRefs(outputs)); err != nil {
				return nil, fmt.Errorf("module %s input %s: %w", name, k, err)
			}
		}
		for k, in := range child.Inputs {
			v, given := inputs[k]
			switch {
			case !given && in.Default != nil:
				v = in.Default
			case !given && in.Required:
				return nil, fmt.Errorf("module %s: input %s is required", name, k)
			}
			if v != nil && len(refsIn(v)) == 0 {
				// Check the value itself, not its redacted form.
				if _, err := in.Value(plainExpr(v)); err != nil {
					return nil, fmt.Errorf("module %s input %s: %w", name, k, err)
				}
			}
			inputs[k] = v
		}
		prefix := name + "/"
		local := func(r Ref) (any, bool, error) {
			switch r.Kind {
			case "resource", "data":
				return "${" + Ref{Kind: r.Kind, Name: prefix + r.Name, Path: r.Path}.String() + "}", true, nil
			case "var":
				v, ok := inputs[r.Name]
				if !ok {
					return nil, false, fmt.Errorf("undeclared input %q", r.Name)
				}
				if v == nil {
					return nil, true, nil
				}
				in := child.Inputs[r.Name]
				x := moduleExpr{V: v, Sensitive: in.Sensitive}
				if len(refsIn(v)) > 0 {
					// Checked when the reference has a value.
					x.Checks, x.Whole = []inputCheck{{In: in, Name: "input " + name + "." + r.Name, V: v}}, true
				}
				if !x.Sensitive && len(x.Checks) == 0 {
					return v, true, nil
				}
				return x, true, nil
			}
			return nil, false, nil
		}
		rw := func(v any) (any, error) { return substitute(v, local) }

		// Providers the module declares get their own instance.
		provs := map[string]string{}
		for k, p := range child.Providers {
			cfg, err := rw(p.Config)
			if err != nil {
				return nil, fmt.Errorf("module %s provider %s: %w", name, k, err)
			}
			plugin := p.Plugin
			if plugin == "" {
				plugin = k
			}
			cm, _ := cfg.(map[string]any)
			out.Providers[prefix+k] = &Provider{Plugin: plugin, Source: p.Source, Version: p.Version, Config: cm}
			provs[k] = prefix + k
		}
		addNodes := func(kind string, from, to map[string]*Node) error {
			for n, node := range from {
				cfg, err := rw(node.Config)
				if err != nil {
					return fmt.Errorf("module %s %s.%s: %w", name, kind, n, err)
				}
				cm, _ := cfg.(map[string]any)
				nn := &Node{Type: node.Type, Config: cm}
				nn.Provider = node.Provider
				if node.Lifecycle != nil {
					lc := *node.Lifecycle
					lc.ReplaceTriggeredBy = nil
					for _, t := range node.Lifecycle.ReplaceTriggeredBy {
						lc.ReplaceTriggeredBy = append(lc.ReplaceTriggeredBy, prefixAddr(t, prefix))
					}
					lc.IgnoreChanges = append([]string(nil), node.Lifecycle.IgnoreChanges...)
					nn.Lifecycle = &lc
				}
				if k := ProviderKey(node); provs[k] != "" {
					nn.Provider = provs[k]
				}
				for _, d := range node.DependsOn {
					nn.DependsOn = append(nn.DependsOn, prefixAddr(d, prefix))
				}
				nn.DependsOn = append(nn.DependsOn, m.DependsOn...) // module-level, in the parent's names
				to[prefix+n] = nn
				members[name] = append(members[name], kind+"."+prefix+n)
			}
			return nil
		}
		if err := addNodes("resource", child.Resources, out.Resources); err != nil {
			return nil, err
		}
		if err := addNodes("data", child.Data, out.Data); err != nil {
			return nil, err
		}
		outputs[name] = map[string]any{}
		for o, ov := range child.Outputs {
			if outputs[name][o], err = rw(ov.Value); err != nil {
				return nil, fmt.Errorf("module %s output %s: %w", name, o, err)
			}
			if ov.Type != "" {
				// A typed output is checked, and converted, when it has a
				// value: literals now, references when they resolve.
				v := outputs[name][o]
				in := &Input{Type: ov.Type}
				if len(refsIn(v)) == 0 {
					cv, err := in.Value(plainExpr(v))
					if err != nil {
						return nil, fmt.Errorf("module %s output %s: %w", name, o, err)
					}
					// The parent gets the converted value ("5" as 5), unless
					// parts of it carry their own marks (a sensitive input
					// inside an object): converting would drop them, so it
					// keeps the value as checked.
					if !hasInnerExpr(v) {
						lit := literalOf(cv)
						if mx, ok := v.(moduleExpr); ok {
							outputs[name][o] = mx.rewrap(lit)
						} else {
							outputs[name][o] = lit
						}
					}
				} else {
					outputs[name][o] = moduleExpr{V: v, Checks: []inputCheck{{In: in, Name: "module " + name + " output " + o, V: v}}, Whole: true}
				}
			}
			if ov.Sensitive {
				outputs[name][o] = sensitive(outputs[name][o])
			}
		}
		out.Context = mergeContext(out.Context, child.Context)
	}
	// Module-level depends_on entries refer to parent names; module.X in
	// depends_on means every node of module X.
	fix := func(deps []string) []string {
		var res []string
		for _, d := range deps {
			if mod, ok := strings.CutPrefix(d, "module."); ok && members[mod] != nil {
				res = append(res, members[mod]...)
				continue
			}
			res = append(res, d)
		}
		return res
	}
	refs := moduleRefs(outputs)
	for _, nodes := range []map[string]*Node{out.Resources, out.Data} {
		for n, node := range nodes {
			node.DependsOn = fix(node.DependsOn)
			if strings.Contains(n, "/") {
				continue // module nodes were rewritten already
			}
			cfg, err := substitute(node.Config, refs)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", n, err)
			}
			node.Config, _ = cfg.(map[string]any)
		}
	}
	for n, o := range out.Outputs {
		v, err := substitute(o.Value, refs)
		if err != nil {
			return nil, fmt.Errorf("output %s: %w", n, err)
		}
		o.Value = v
		out.Outputs[n] = o
	}
	return out, nil
}

// moduleRefs resolves ${module.NAME.OUTPUT[.path]} to the output's expression.
func moduleRefs(outputs map[string]map[string]any) func(Ref) (any, bool, error) {
	return func(r Ref) (any, bool, error) {
		if r.Kind != "module" {
			return nil, false, nil
		}
		outs, ok := outputs[r.Name]
		if !ok {
			return nil, false, fmt.Errorf("module %s is not available here (modules may only use outputs of modules they do not feed)", r.Name)
		}
		v, ok := outs[r.Path[0]]
		if !ok {
			return nil, false, fmt.Errorf("module %s has no output %q (outputs: %s)", r.Name, r.Path[0], strings.Join(sortedKeys(outs), ", "))
		}
		return navigate(v, r.Path[1:])
	}
}

// moduleOrder sorts modules so each comes after the modules its inputs use.
func moduleOrder(s *Spec) ([]string, error) {
	deps := map[string][]string{}
	for n, m := range s.Modules {
		for _, v := range m.Inputs {
			for _, r := range refsIn(v) {
				if r.Kind == "module" {
					if r.Name == n {
						return nil, fmt.Errorf("module %s uses its own output", n)
					}
					deps[n] = append(deps[n], r.Name)
				}
			}
		}
	}
	var order []string
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(string, []string) error
	visit = func(n string, path []string) error {
		switch state[n] {
		case 1:
			return fmt.Errorf("modules depend on each other: %s > %s", strings.Join(path, " > "), n)
		case 2:
			return nil
		}
		state[n] = 1
		for _, d := range deps[n] {
			if err := visit(d, append(path, n)); err != nil {
				return err
			}
		}
		state[n] = 2
		order = append(order, n)
		return nil
	}
	for _, n := range sortedKeys(s.Modules) {
		if err := visit(n, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func prefixAddr(d, prefix string) string {
	if k, n, ok := strings.Cut(d, "."); ok && (k == "resource" || k == "data") {
		return k + "." + prefix + n
	}
	return d
}

func mergeContext(a, b []ContextUse) []ContextUse {
	seen := map[string]int{}
	for i, c := range a {
		seen[c.Scope+"\x00"+c.Key] = i
	}
	for _, c := range b {
		if i, ok := seen[c.Scope+"\x00"+c.Key]; ok {
			a[i].Required = a[i].Required || c.Required
			continue
		}
		seen[c.Scope+"\x00"+c.Key] = len(a)
		a = append(a, c)
	}
	return a
}

// substitute rewrites references in a JSON-like value. f returns the
// replacement for a reference (a JSON-like value, possibly containing
// references) and whether it handled it. A string that is exactly one
// reference becomes the replacement itself (any type); a reference
// inside a longer string is replaced by its text.
func substitute(v any, f func(Ref) (any, bool, error)) (any, error) {
	switch x := v.(type) {
	case moduleExpr:
		r, err := substitute(x.V, f)
		if err != nil {
			return nil, err
		}
		checks := make([]inputCheck, len(x.Checks))
		for i, c := range x.Checks {
			if c.V, err = substitute(c.V, f); err != nil {
				return nil, err
			}
			checks[i] = c
		}
		x.Checks = checks
		return x.rewrap(r), nil
	case string:
		return substString(x, f)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			r, err := substitute(e, f)
			if err != nil {
				return nil, err
			}
			m[k] = r
		}
		return m, nil
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			r, err := substitute(e, f)
			if err != nil {
				return nil, err
			}
			l[i] = r
		}
		return l, nil
	}
	return v, nil
}

func substString(s string, f func(Ref) (any, bool, error)) (any, error) {
	ms := findRefs(s) // escapes ($${) are kept: the result is evaluated later
	if len(ms) == 0 {
		return s, nil
	}
	if len(ms) == 1 && ms[0][0] == 0 && ms[0][1] == len(s) {
		r, err := parseRef(s[ms[0][2]:ms[0][3]])
		if err != nil {
			return nil, err
		}
		v, ok, err := f(r)
		if err != nil {
			return nil, fmt.Errorf("${%s}: %w", r, err)
		}
		if !ok {
			return s, nil
		}
		if r.Kind == "var" {
			nv, _, err := navigate(v, r.Path)
			if err != nil {
				return nil, fmt.Errorf("${%s}: %w", r, err)
			}
			return nv, nil
		}
		return v, nil
	}
	var b strings.Builder
	var want []token // the meaning the joined text must keep
	last := 0
	secret := false
	var checks []inputCheck
	for _, m := range ms {
		b.WriteString(s[last:m[0]])
		want = append(want, tokens(s[last:m[0]])...)
		last = m[1]
		r, err := parseRef(s[m[2]:m[3]])
		if err != nil {
			return nil, err
		}
		v, ok, err := f(r)
		if err != nil {
			return nil, fmt.Errorf("${%s}: %w", r, err)
		}
		if !ok {
			b.WriteString(s[m[0]:m[1]])
			want = append(want, tokens(s[m[0]:m[1]])...)
			continue
		}
		if r.Kind == "var" {
			if v, _, err = navigate(v, r.Path); err != nil {
				return nil, fmt.Errorf("${%s}: %w", r, err)
			}
		}
		if sv, ok := v.(moduleExpr); ok {
			v = sv.V
			secret = secret || sv.Sensitive
			checks = append(checks, sv.Checks...)
		}
		t, err := asText(v)
		if err != nil {
			return nil, fmt.Errorf("${%s}: %w", r, err)
		}
		b.WriteString(t)
		want = append(want, tokens(t)...)
	}
	b.WriteString(s[last:])
	want = append(want, tokens(s[last:])...)
	// Joining raw text can make or break references and escapes: a "$"
	// from one part and "{secret.x}" from the next would make a live
	// reference. Refuse a join whose meaning differs from its parts'.
	if !sameTokens(tokens(b.String()), want) {
		return nil, fmt.Errorf("%q: the values put in here would join into a different expression (a $ next to a reference); separate them", s)
	}
	if secret || len(checks) > 0 {
		return moduleExpr{V: b.String(), Sensitive: secret, Checks: checks}, nil
	}
	return b.String(), nil
}

// navigate follows an attribute path into a replacement value. Into a
// literal it indexes; into a single reference it extends the reference.
func navigate(v any, path []string) (any, bool, error) {
	if len(path) == 0 {
		return v, true, nil
	}
	switch x := v.(type) {
	case moduleExpr:
		// Into part of an input: the input's checks still apply to the
		// whole value, but the result is just this part.
		nv, ok, err := navigate(x.V, path)
		if nv == nil || (!x.Sensitive && len(x.Checks) == 0) {
			return nv, ok, err
		}
		return moduleExpr{V: nv, Sensitive: x.Sensitive, Checks: x.Checks}, ok, err
	case map[string]any:
		e, ok := x[path[0]]
		if !ok {
			return nil, false, fmt.Errorf("no attribute %q", path[0])
		}
		return navigate(e, path[1:])
	case []any:
		i, err := strconv.Atoi(path[0])
		if err != nil || i < 0 || i >= len(x) {
			return nil, false, fmt.Errorf("no element %q", path[0])
		}
		return navigate(x[i], path[1:])
	case string:
		ms := findRefs(x)
		if len(ms) == 1 && ms[0][0] == 0 && ms[0][1] == len(x) {
			r, err := parseRef(x[ms[0][2]:ms[0][3]])
			if err != nil {
				return nil, false, err
			}
			r.Path = append(append([]string{}, r.Path...), path...)
			return "${" + r.String() + "}", true, nil
		}
	}
	return nil, false, fmt.Errorf("cannot take attribute %q of %v", strings.Join(path, "."), v)
}

func asText(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", fmt.Errorf("is null and cannot be interpolated")
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case json.Number:
		return x.String(), nil
	case float64, int, int64:
		return fmt.Sprint(x), nil
	}
	return "", fmt.Errorf("is a %T and cannot be interpolated into text", v)
}

func (s *Spec) shallowCopy() *Spec {
	c := *s
	c.Resources = map[string]*Node{}
	c.Data = map[string]*Node{}
	c.Providers = map[string]*Provider{}
	c.Outputs = map[string]Output{}
	c.Context = append([]ContextUse(nil), s.Context...)
	for k, v := range s.Resources {
		n := *v
		c.Resources[k] = &n
	}
	for k, v := range s.Data {
		n := *v
		c.Data[k] = &n
	}
	for k, v := range s.Providers {
		c.Providers[k] = v
	}
	for k, v := range s.Outputs {
		c.Outputs[k] = v
	}
	return &c
}

// Addresses lists a spec's node addresses, sorted.
func (s *Spec) Addresses() []string {
	var out []string
	for n := range s.Resources {
		out = append(out, "resource."+n)
	}
	for n := range s.Data {
		out = append(out, "data."+n)
	}
	sort.Strings(out)
	return out
}

// token is a piece of evaluated text: a reference or literal text (with
// escapes already resolved).
type token struct {
	ref  bool
	text string
}

// tokens splits text as evaluation reads it.
func tokens(s string) []token {
	var out []token
	last := 0
	for _, m := range findRefs(s) {
		out = append(out, token{text: unescape(s[last:m[0]])}, token{ref: true, text: strings.TrimSpace(s[m[2]:m[3]])})
		last = m[1]
	}
	return append(out, token{text: unescape(s[last:])})
}

// sameTokens compares token lists, merging adjacent literal text.
func sameTokens(a, b []token) bool {
	norm := func(ts []token) []token {
		var out []token
		for _, t := range ts {
			if !t.ref && t.text == "" {
				continue
			}
			if n := len(out); n > 0 && !t.ref && !out[n-1].ref {
				out[n-1].text += t.text
				continue
			}
			out = append(out, t)
		}
		return out
	}
	x, y := norm(a), norm(b)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// plainExpr strips module wrappers from a literal, so it can be checked
// as written rather than in its redacted form.
func plainExpr(v any) any { return woView(nil, v, 0) }

// literalOf turns a converted value back into a spec literal.
func literalOf(v cty.Value) any {
	b, err := json.Marshal(tfplugin.ToGo(v))
	if err != nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var out any
	_ = d.Decode(&out)
	return out
}

// hasInnerExpr says whether v holds a module wrapper below its top.
func hasInnerExpr(v any) bool {
	if mx, ok := v.(moduleExpr); ok {
		v = mx.V
	}
	var walk func(any, int) bool
	walk = func(v any, depth int) bool {
		if depth > 64 {
			return true
		}
		switch x := v.(type) {
		case moduleExpr:
			return true
		case map[string]any:
			for _, e := range x {
				if walk(e, depth+1) {
					return true
				}
			}
		case []any:
			for _, e := range x {
				if walk(e, depth+1) {
					return true
				}
			}
		}
		return false
	}
	return walk(v, 0)
}
