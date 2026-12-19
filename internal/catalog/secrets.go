package catalog

import (
	"fmt"
	"regexp"
)

var (
	secretRefRE = regexp.MustCompile(`^\$\{secret\.[^{}$\s]+\}$`)
	oneRefRE    = regexp.MustCompile(`^\$\{[^{}]+\}$`)
)

// IsSecretRef reports whether s is exactly one ${secret.NAME} reference.
func IsSecretRef(s string) bool { return secretRefRE.MatchString(s) }

// SecretOnly reports whether every value in v (nested lists and objects
// included) is a ${secret.NAME} reference: how sensitive values must be
// given, so the value itself is never stored.
func SecretOnly(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return IsSecretRef(x)
	case []any:
		for _, e := range x {
			if !SecretOnly(e) {
				return false
			}
		}
		return true
	case map[string]any:
		for _, e := range x {
			if !SecretOnly(e) {
				return false
			}
		}
		return true
	}
	return false // numbers, bools: a plain value
}

// SensitiveLiteral returns the path of a sensitive attribute (at any
// depth) that cfg gives other than as ${secret.NAME}, or "".
func SensitiveLiteral(attrs []*Attr, cfg map[string]any) string {
	return findIn(attrs, cfg, func(a *Attr, v any) bool { return a.Sensitive && !SecretOnly(v) })
}

func findIn(attrs []*Attr, cfg map[string]any, bad func(*Attr, any) bool) string {
	for _, a := range attrs {
		v, ok := cfg[a.Name]
		if !ok || v == nil {
			continue
		}
		if bad(a, v) {
			return a.Name
		}
		if len(a.Attrs) == 0 {
			continue
		}
		var objs []map[string]any
		switch x := v.(type) {
		case map[string]any:
			objs = append(objs, x)
		case []any:
			for _, e := range x {
				if m, ok := e.(map[string]any); ok {
					objs = append(objs, m)
				}
			}
		}
		for i, m := range objs {
			if p := findIn(a.Attrs, m, bad); p != "" {
				if len(objs) > 1 {
					return fmt.Sprintf("%s[%d].%s", a.Name, i, p)
				}
				return a.Name + "." + p
			}
		}
	}
	return ""
}

// Settable returns the parts of a value read from a provider that a user
// could have set: computed-only and sensitive members are dropped at every
// depth, so adopting imported state as configuration never copies a
// secret into the stored spec.
func Settable(attrs []*Attr, state map[string]any) map[string]any {
	out := map[string]any{}
	for _, a := range attrs {
		v, ok := state[a.Name]
		if !ok || v == nil || a.Sensitive || !(a.Required || a.Optional) {
			continue
		}
		if s, isStr := v.(string); isStr && s == "" && !a.Required {
			continue
		}
		if len(a.Attrs) > 0 {
			switch x := v.(type) {
			case map[string]any:
				v = Settable(a.Attrs, x)
			case []any:
				l := make([]any, 0, len(x))
				for _, e := range x {
					if m, ok := e.(map[string]any); ok {
						l = append(l, Settable(a.Attrs, m))
					} else {
						l = append(l, e)
					}
				}
				v = l
			}
		}
		out[a.Name] = v
	}
	return out
}
