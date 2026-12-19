package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// errProtected explains a refused delete or replace.
func errProtected(addr, what string) error {
	return fmt.Errorf("%s is protected (prevent_destroy): refusing to %s it. Unprotect it first (mcpd p PROVIDER TYPE unprotect), and drop prevent_destroy from the plan if it is set there", addr, what)
}

// protected reports whether a stored resource may not be deleted or
// replaced: protected in state, or prevent_destroy in the plan.
func (r *runState) protected(s store.Resource) bool {
	if s.Protected {
		return true
	}
	if name, ok := strings.CutPrefix(s.Address, "resource."); ok && r.spec != nil {
		return r.spec.Resources[name].lifecycle().PreventDestroy
	}
	return false
}

// triggered reports whether a resource named in replace_triggered_by
// changed (or is planned to change) in this run.
func (r *runState) triggered(refs []string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range refs {
		ref, err := parseRef(t)
		if err != nil {
			continue
		}
		nr := r.results[ref.Address()]
		if nr == nil || (nr.Status != StatusOK && nr.Status != StatusPlanned) {
			continue
		}
		switch nr.Action {
		case store.ActionCreate, store.ActionReplace:
			return t
		case store.ActionUpdate:
			// Compare values, not views: views hide sensitive values.
			if v, ok := r.planned[ref.Address()]; len(ref.Path) == 0 || !ok || changedAt(v[0], v[1], ref.Path) {
				return t
			}
		}
	}
	return ""
}

// changedAt reports whether one attribute differs between two values.
// A value not known until apply counts as changed.
func changedAt(before, after cty.Value, path []string) bool {
	get := func(v cty.Value) cty.Value {
		v, _ = v.Unmark()
		for _, p := range path {
			if v.IsNull() || !v.IsKnown() {
				return v
			}
			ty := v.Type()
			switch {
			case ty.IsObjectType() && ty.HasAttribute(p):
				v = v.GetAttr(p)
			case ty.IsMapType() && v.HasIndex(cty.StringVal(p)).True():
				v = v.Index(cty.StringVal(p))
			default:
				return cty.NullVal(cty.DynamicPseudoType)
			}
			v, _ = v.Unmark()
		}
		return v
	}
	b, a := get(before), get(after)
	if !b.IsWhollyKnown() || !a.IsWhollyKnown() {
		return true
	}
	if b.IsNull() || a.IsNull() {
		return b.IsNull() != a.IsNull()
	}
	eq := b.Equals(a)
	return !eq.IsKnown() || eq.False()
}

// ignoreChanges replaces config values with prior state for the given
// paths, so differences there are not planned.
func ignoreChanges(b *tfplugin.Block, cfg, prior cty.Value, paths []string) cty.Value {
	if len(paths) == 0 || cfg.IsNull() || prior.IsNull() || !cfg.IsKnown() || !prior.IsKnown() {
		return cfg
	}
	cm, pm := cfg.AsValueMap(), prior.AsValueMap()
	if cm == nil || pm == nil {
		return cfg
	}
	for _, p := range paths {
		if p == "all" {
			for name, a := range b.Attributes {
				if (a.Optional || a.Required) && !a.WriteOnly {
					cm[name] = pm[name]
				}
			}
			for name := range b.BlockTypes {
				cm[name] = pm[name]
			}
			continue
		}
		top, rest, _ := strings.Cut(p, ".")
		if a, ok := b.Attributes[top]; ok && a.WriteOnly {
			continue // never stored, so there is nothing to keep
		}
		pv, ok := pm[top]
		if !ok {
			continue
		}
		if rest == "" {
			cm[top] = pv
			continue
		}
		cm[top] = keepAt(cm[top], pv, strings.Split(rest, "."))
	}
	return cty.ObjectVal(cm)
}

// keepAt copies prior's element at path into cur.
func keepAt(cur, prior cty.Value, path []string) cty.Value {
	if cur.IsNull() || !cur.IsKnown() || prior.IsNull() || !prior.IsKnown() {
		return cur
	}
	ty := cur.Type()
	if !ty.IsMapType() && !ty.IsObjectType() {
		return cur
	}
	k := path[0]
	cm := cur.AsValueMap()
	if cm == nil {
		cm = map[string]cty.Value{}
	}
	var pv cty.Value
	has := false
	if ty.IsMapType() && prior.Type().IsMapType() {
		if prior.HasIndex(cty.StringVal(k)).True() {
			pv, has = prior.Index(cty.StringVal(k)), true
		}
	} else if prior.Type().IsObjectType() && prior.Type().HasAttribute(k) {
		pv, has = prior.GetAttr(k), true
	}
	switch {
	case len(path) > 1 && has:
		if c, ok := cm[k]; ok {
			cm[k] = keepAt(c, pv, path[1:])
		}
	case has:
		cm[k] = pv
	case ty.IsMapType():
		delete(cm, k) // not in state: keep it out
	}
	if ty.IsObjectType() {
		return cty.ObjectVal(cm)
	}
	if len(cm) == 0 {
		return cty.MapValEmpty(ty.ElementType())
	}
	return cty.MapVal(cm)
}

// Protect protects a resource from deletion and replacement, or (on
// false) lifts the protection. Lifting it is refused while the plan
// itself sets prevent_destroy.
func (e *Engine) Protect(ctx context.Context, plan, address string, on bool) error {
	if !on {
		p, err := e.Store.GetPlan(ctx, plan)
		if err != nil {
			return err
		}
		spec, err := Parse([]byte(p.Spec))
		if err != nil {
			return err
		}
		if name, ok := strings.CutPrefix(address, "resource."); ok && spec.Resources[name].lifecycle().PreventDestroy {
			return fmt.Errorf("%s/%s sets prevent_destroy in the plan; change the plan to lift it", plan, address)
		}
	}
	if _, err := e.Store.GetResource(ctx, plan, address); err != nil {
		return err
	}
	return e.Store.SetProtected(ctx, plan, address, on)
}
