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
				return &LiteralError{Path: p, What: "write-only"}
			}
			if a.Sensitive && literal(v) {
				return &LiteralError{Path: p, What: "sensitive"}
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

// LiteralError is a write-only or sensitive attribute given a stored
// literal value.
type LiteralError struct {
	Path string
	What string // "write-only" or "sensitive"
}

func (e *LiteralError) Error() string {
	if e.What == "write-only" {
		return e.Path + " is write-only: give it as ${secret.NAME} or a variable, not a literal value (plans are stored; write-only values never are)"
	}
	return e.Path + " is sensitive: give it as ${secret.NAME} or a variable, not a literal value (plans and state are stored)"
}

// DefaultSource names the input whose stored default supplied the
// literal the checks refused at path, or "": only when cfg itself has no
// literal there and the value is a whole ${var.NAME[.path]} whose default
// (as WriteOnlyView resolves it) is not empty.
func (s *Spec) DefaultSource(cfg map[string]any, path string) string {
	if s == nil {
		return ""
	}
	return s.defaultAt(cfg, strings.Split(path, "."), 0)
}

func (s *Spec) defaultAt(v any, path []string, depth int) string {
	if depth > 32 {
		return ""
	}
	switch x := v.(type) {
	case moduleExpr:
		return s.defaultAt(x.V, path, depth+1) // the parent's expression, not its checks
	case []any:
		for _, e := range x {
			if in := s.defaultAt(e, path, depth+1); in != "" {
				return in
			}
		}
		return ""
	case map[string]any:
		if len(path) > 0 {
			return s.defaultAt(x[path[0]], path[1:], depth+1)
		}
		if literal(x) {
			return "" // a literal written here: that is the one refused
		}
		for _, e := range x {
			if in := s.defaultAt(e, nil, depth+1); in != "" {
				return in
			}
		}
		return ""
	case string:
		return s.varDefault(x)
	}
	return ""
}

// varDefault returns NAME when v is exactly ${var.NAME[.path]} and that
// input's default (at path) is a value other than null or "".
func (s *Spec) varDefault(v string) string {
	ms := findRefs(v)
	if len(ms) != 1 || ms[0][0] != 0 || ms[0][1] != len(v) {
		return ""
	}
	r, err := parseRef(v[ms[0][2]:ms[0][3]])
	if err != nil || r.Kind != "var" {
		return ""
	}
	in := s.Inputs[r.Name]
	if in == nil {
		return ""
	}
	d, ok, err := navigate(in.Default, r.Path)
	if err != nil || !ok || d == nil || d == "" {
		return ""
	}
	return r.Name
}

// DefaultLiteral explains a refusal caused by a stored default.
func DefaultLiteral(path, what, input string) error {
	return fmt.Errorf("%s is %s and gets the default of var.%s, which is stored in the plan: remove the default and give the value when running, or use ${secret.NAME}", path, what, input)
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
		if in == nil || in.Default == nil || in.Default == "" {
			return x // no default, or an empty one: the value comes at run time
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
		if d == nil || d == "" {
			return x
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
