package engine

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// Ref is a reference such as ${resource.web.id} or ${secret.aws/key}.
type Ref struct {
	Kind string   // var, secret, context, resource or data
	Name string   // node, variable or secret name (secret: [scope/]name)
	Path []string // attribute path within the value
}

func (r Ref) String() string {
	s := r.Kind + "." + r.Name
	if len(r.Path) > 0 {
		s += "." + strings.Join(r.Path, ".")
	}
	return s
}

// Address is the node address a reference points at, such as resource.web.
func (r Ref) Address() string { return r.Kind + "." + r.Name }

// refRE matches ${ref}, and $${...}, the escape for a literal "${".
var refRE = regexp.MustCompile(`\$\$?\{\s*([^}]+?)\s*\}`)

// findRefs returns the submatch indexes of the references in s, leaving
// out escaped ones ($${...}).
func findRefs(s string) [][]int {
	ms := refRE.FindAllStringSubmatchIndex(s, -1)
	out := ms[:0]
	for _, m := range ms {
		if s[m[0]+1] != '$' {
			out = append(out, m)
		}
	}
	return out
}

// unescape turns $${ into a literal ${ in evaluated text.
func unescape(s string) string { return strings.ReplaceAll(s, "$${", "${") }

// unescapeDeep unescapes every string in a literal value.
func unescapeDeep(v any) any {
	switch x := v.(type) {
	case string:
		return unescape(x)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = unescapeDeep(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = unescapeDeep(e)
		}
		return l
	}
	return v
}

func parseRef(s string) (Ref, error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || parts[1] == "" {
		return Ref{}, fmt.Errorf("reference ${%s}: want kind.name[.attr...]", s)
	}
	r := Ref{Kind: parts[0], Name: parts[1], Path: parts[2:]}
	switch r.Kind {
	case "var", "resource", "data":
	case "module":
		if len(r.Path) == 0 {
			return Ref{}, fmt.Errorf("reference ${%s}: want module.NAME.OUTPUT", s)
		}
	case "context":
		if len(r.Path) == 0 {
			return Ref{}, fmt.Errorf("reference ${%s}: want context.SCOPE.KEY", s)
		}
	case "secret":
		if len(r.Path) > 0 {
			return Ref{}, fmt.Errorf("reference ${%s}: secrets have no attributes", s)
		}
	default:
		return Ref{}, fmt.Errorf("reference ${%s}: unknown kind %q (want var, secret, context, module, resource or data)", s, r.Kind)
	}
	return r, nil
}

// refsIn returns every well-formed reference inside a JSON-like value.
func refsIn(v any) []Ref {
	var out []Ref
	walkStrings(v, func(s string) {
		for _, m := range findRefs(s) {
			if r, err := parseRef(s[m[2]:m[3]]); err == nil {
				out = append(out, r)
			}
		}
	})
	return out
}

// badRefs returns errors for malformed references inside v.
func badRefs(v any) []error {
	var out []error
	walkStrings(v, func(s string) {
		for _, m := range findRefs(s) {
			if _, err := parseRef(s[m[2]:m[3]]); err != nil {
				out = append(out, err)
			}
		}
	})
	return out
}

func walkStrings(v any, f func(string)) {
	switch x := v.(type) {
	case moduleExpr:
		walkStrings(x.V, f)
		for _, c := range x.Checks {
			walkStrings(c.V, f) // a check depends on what it checks
		}
	case string:
		f(x)
	case map[string]any:
		for _, e := range x {
			walkStrings(e, f)
		}
	case []any:
		for _, e := range x {
			walkStrings(e, f)
		}
	}
}

// Resolver looks up the value a reference points at.
type Resolver func(Ref) (cty.Value, error)

// Eval turns a JSON-like value into a cty value, substituting references.
// A string that is exactly one reference takes the referenced value's
// type; references inside longer strings are interpolated as text.
func Eval(v any, resolve Resolver) (cty.Value, error) {
	switch x := v.(type) {
	case nil:
		return cty.NullVal(cty.DynamicPseudoType), nil
	case bool:
		return cty.BoolVal(x), nil
	case json.Number:
		f, _, err := big.ParseFloat(string(x), 10, 512, big.ToNearestEven)
		if err != nil {
			return cty.NilVal, err
		}
		return cty.NumberVal(f), nil
	case float64:
		return cty.NumberFloatVal(x), nil
	case int:
		return cty.NumberIntVal(int64(x)), nil
	case int64:
		return cty.NumberIntVal(x), nil
	case string:
		return evalString(x, resolve)
	case moduleExpr:
		return x.eval(resolve)
	case map[string]any:
		m := map[string]cty.Value{}
		for k, e := range x {
			ev, err := Eval(e, resolve)
			if err != nil {
				return cty.NilVal, fmt.Errorf("%s: %w", k, err)
			}
			m[k] = ev
		}
		return cty.ObjectVal(m), nil
	case []any:
		if len(x) == 0 {
			return cty.EmptyTupleVal, nil
		}
		l := make([]cty.Value, len(x))
		for i, e := range x {
			ev, err := Eval(e, resolve)
			if err != nil {
				return cty.NilVal, fmt.Errorf("[%d]: %w", i, err)
			}
			l[i] = ev
		}
		return cty.TupleVal(l), nil
	case map[string]string:
		m := map[string]any{}
		for k, e := range x {
			m[k] = e
		}
		return Eval(m, resolve)
	case []string:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = e
		}
		return Eval(l, resolve)
	}
	return cty.NilVal, fmt.Errorf("unsupported value %T", v)
}

func evalString(s string, resolve Resolver) (cty.Value, error) {
	ms := findRefs(s)
	if len(ms) == 0 {
		return cty.StringVal(unescape(s)), nil
	}
	if len(ms) == 1 && ms[0][0] == 0 && ms[0][1] == len(s) {
		r, err := parseRef(s[ms[0][2]:ms[0][3]])
		if err != nil {
			return cty.NilVal, err
		}
		return resolve(r)
	}
	var b strings.Builder
	last := 0
	allMarks := cty.ValueMarks{}
	for _, m := range ms {
		b.WriteString(unescape(s[last:m[0]]))
		last = m[1]
		r, err := parseRef(s[m[2]:m[3]])
		if err != nil {
			return cty.NilVal, err
		}
		v, err := resolve(r)
		if err != nil {
			return cty.NilVal, err
		}
		v, marks := v.Unmark()
		if !v.IsKnown() {
			return cty.UnknownVal(cty.String).WithMarks(marks), nil
		}
		if v.IsNull() {
			return cty.NilVal, fmt.Errorf("${%s} is null and cannot be interpolated", r)
		}
		sv, err := convert.Convert(v, cty.String)
		if err != nil {
			return cty.NilVal, fmt.Errorf("${%s} cannot be interpolated: %w", r, err)
		}
		b.WriteString(sv.AsString())
		for m := range marks {
			allMarks[m] = struct{}{}
		}
	}
	b.WriteString(unescape(s[last:]))
	return cty.StringVal(b.String()).WithMarks(allMarks), nil
}

// Conform converts a generic value to ty: objects gain null for missing
// attributes and reject unknown ones; tuples become lists or sets.
func Conform(v cty.Value, ty cty.Type) (cty.Value, error) {
	if ty == cty.DynamicPseudoType {
		return v, nil
	}
	if v.IsNull() {
		return cty.NullVal(ty), nil
	}
	if !v.IsKnown() {
		return cty.UnknownVal(ty), nil
	}
	vt := v.Type()
	switch {
	case ty.IsObjectType():
		if !vt.IsObjectType() && !vt.IsMapType() {
			return cty.NilVal, fmt.Errorf("want an object, got %s", vt.FriendlyName())
		}
		in := v.AsValueMap()
		out := map[string]cty.Value{}
		for name, aty := range ty.AttributeTypes() {
			av, ok := in[name]
			if !ok {
				out[name] = cty.NullVal(aty)
				continue
			}
			cv, err := Conform(av, aty)
			if err != nil {
				return cty.NilVal, fmt.Errorf("%s: %w", name, err)
			}
			out[name] = cv
		}
		for name := range in {
			if !ty.HasAttribute(name) {
				return cty.NilVal, fmt.Errorf("unsupported attribute %q", name)
			}
		}
		return cty.ObjectVal(out), nil
	case ty.IsListType() || ty.IsSetType():
		if !vt.IsTupleType() && !vt.IsListType() && !vt.IsSetType() {
			return cty.NilVal, fmt.Errorf("want a list, got %s", vt.FriendlyName())
		}
		ety := ty.ElementType()
		var elems []cty.Value
		i := 0
		for it := v.ElementIterator(); it.Next(); i++ {
			_, e := it.Element()
			ce, err := Conform(e, ety)
			if err != nil {
				return cty.NilVal, fmt.Errorf("[%d]: %w", i, err)
			}
			elems = append(elems, ce)
		}
		switch {
		case len(elems) == 0 && ty.IsListType():
			return cty.ListValEmpty(ety), nil
		case len(elems) == 0:
			return cty.SetValEmpty(ety), nil
		case ty.IsListType():
			return cty.ListVal(elems), nil
		default:
			return cty.SetVal(elems), nil
		}
	case ty.IsMapType():
		if !vt.IsObjectType() && !vt.IsMapType() {
			return cty.NilVal, fmt.Errorf("want a map, got %s", vt.FriendlyName())
		}
		ety := ty.ElementType()
		m := map[string]cty.Value{}
		for k, e := range v.AsValueMap() {
			ce, err := Conform(e, ety)
			if err != nil {
				return cty.NilVal, fmt.Errorf("%s: %w", k, err)
			}
			m[k] = ce
		}
		if len(m) == 0 {
			return cty.MapValEmpty(ety), nil
		}
		return cty.MapVal(m), nil
	}
	out, err := convert.Convert(v, ty)
	if err != nil {
		return cty.NilVal, fmt.Errorf("want %s: %w", ty.FriendlyName(), err)
	}
	return out, nil
}

// SecretUse is one secret reference in a spec and the provider it is
// resolved for ("" for none, as in outputs and module inputs).
type SecretUse struct {
	Where  string // resource.x, data.y, provider.z, output.o, module.m
	Plugin string
	Ref    string // [scope/]name
}

// SecretUses lists every secret reference in s with the provider scope
// it resolves in at run time, sorted by Where then Ref.
func (s *Spec) SecretUses() []SecretUse {
	var out []SecretUse
	add := func(where, plugin string, v any) {
		for _, r := range refsIn(v) {
			if r.Kind == "secret" {
				out = append(out, SecretUse{Where: where, Plugin: plugin, Ref: r.Name})
			}
		}
	}
	pluginOf := func(key string) string {
		if p, ok := s.Providers[key]; ok && p != nil && p.Plugin != "" {
			return p.Plugin
		}
		return key
	}
	for key, p := range s.Providers {
		if p != nil {
			add("provider."+key, pluginOf(key), p.Config)
		}
	}
	for kind, nodes := range map[string]map[string]*Node{"resource": s.Resources, "data": s.Data} {
		for name, n := range nodes {
			if n != nil {
				add(kind+"."+name, pluginOf(ProviderKey(n)), n.Config)
			}
		}
	}
	for name, o := range s.Outputs {
		add("output."+name, "", o.Value)
	}
	for name, m := range s.Modules {
		if m != nil {
			add("module."+name, "", m.Inputs)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Where != out[j].Where {
			return out[i].Where < out[j].Where
		}
		return out[i].Ref < out[j].Ref
	})
	return out
}

// HasSecretRef reports whether v (a config value, map or list) references
// a secret anywhere.
func HasSecretRef(v any) bool {
	for _, r := range refsIn(v) {
		if r.Kind == "secret" {
			return true
		}
	}
	return false
}
