package engine

import (
	"fmt"
	"strings"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// checkWriteOnly refuses literal values in write-only attributes. Plan
// specs are stored, so a write-only value must come from a reference
// (a secret, variable or another resource) that is resolved at run time.
func checkWriteOnly(cfg map[string]any, b *tfplugin.Block, path string) error {
	if b == nil || !tfplugin.HasWriteOnly(b) {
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
		m := refRE.FindStringIndex(x)
		return m == nil || m[0] != 0 || m[1] != len(x)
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
