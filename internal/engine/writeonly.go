package engine

import (
	"fmt"
	"strings"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// checkWriteOnly refuses literal values in write-only and sensitive
// attributes. Plan specs are stored, so such a value must come from a
// reference (a secret, variable or another resource) resolved at run
// time; otherwise the secret would sit in clear in the plan and state.
func checkWriteOnly(cfg map[string]any, b *tfplugin.Block, path string) error {
	if b == nil {
		return nil
	}
	return checkWO(cfg, b.Attributes, b.BlockTypes, path)
}

func checkWO(cfg map[string]any, attrs map[string]*tfplugin.Attribute, blocks map[string]*tfplugin.NestedBlock, path string) error {
	for name, v := range cfg {
		p := strings.TrimPrefix(path+"."+name, ".")
		if a, ok := attrs[name]; ok {
			if a.WriteOnly && literal(v) {
				return fmt.Errorf("%s is write-only: give it as ${secret.NAME} or a variable, not a literal value (plans are stored; write-only values never are)", p)
			}
			if a.Sensitive && literal(v) {
				return fmt.Errorf("%s is sensitive: give it as ${secret.NAME} or a variable, not a literal value (plans and state are stored)", p)
			}
			if a.Nested != nil {
				if err := eachMap(v, func(m map[string]any) error { return checkWO(m, a.Nested.Attributes, nil, p) }); err != nil {
					return err
				}
			}
			continue
		}
		if nb, ok := blocks[name]; ok {
			if err := eachMap(v, func(m map[string]any) error { return checkWO(m, nb.Block.Attributes, nb.Block.BlockTypes, p) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// literal reports whether v holds a value with no ${...} reference.
func literal(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case moduleExpr:
		return literal(x.V)
	case string:
		// Only one whole reference is not literal: "pa${x}" is.
		ms := findRefs(x)
		return len(ms) != 1 || ms[0][0] != 0 || ms[0][1] != len(x)
	case []any:
		for _, e := range x {
			if literal(e) {
				return true
			}
		}
		return false
	case map[string]any:
		for _, e := range x {
			if literal(e) {
				return true
			}
		}
		return false
	}
	return true // numbers, bools
}

func eachMap(v any, fn func(map[string]any) error) error {
	switch x := v.(type) {
	case map[string]any:
		return fn(x)
	case []any:
		for _, e := range x {
			if m, ok := e.(map[string]any); ok {
				if err := fn(m); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// WriteOnlyView is cfg as the write-only checks must see it: module
// wrappers removed (the parent's expression is what was written), and a
// whole ${var.NAME} replaced by that input's default when the default is
// a literal, since the default is stored in the spec too.
func WriteOnlyView(s *Spec, cfg map[string]any) map[string]any {
	out, _ := woView(s, cfg, 0).(map[string]any)
	return out
}

func woView(s *Spec, v any, depth int) any {
	if depth > 32 {
		return v
	}
	switch x := v.(type) {
	case moduleExpr:
		return woView(s, x.V, depth+1)
	case string:
		ms := findRefs(x)
		if s == nil || len(ms) != 1 || ms[0][0] != 0 || ms[0][1] != len(x) {
			return x
		}
		r, err := parseRef(x[ms[0][2]:ms[0][3]])
		if err != nil || r.Kind != "var" {
			return x
		}
		in := s.Inputs[r.Name]
		if in == nil || in.Default == nil {
			return x
		}
		d := in.Default
		if len(r.Path) > 0 {
			// ${var.creds.password}: the part of the default it names.
			nv, ok, err := navigate(d, r.Path)
			if err != nil || !ok {
				return x
			}
			d = nv
		}
		return woView(s, d, depth+1)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = woView(s, e, depth+1)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = woView(s, e, depth+1)
		}
		return l
	}
	return v
}
