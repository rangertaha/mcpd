package tfplugin

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	"github.com/zclconf/go-cty/cty/msgpack"
)

// Unknown is how values not known until apply are shown.
const Unknown = "(known after apply)"

// Sensitive replaces sensitive values in output for agents and humans.
const Sensitive = "(sensitive)"

// ValueFromJSON decodes a JSON document into a value of the block's type.
// Missing attributes become null and absent list, set and map blocks
// become empty collections, as Terraform passes them to providers.
func ValueFromJSON(b *Block, raw []byte) (cty.Value, error) {
	ty := b.ImpliedType()
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	v, err := ctyjson.Unmarshal(raw, ty)
	if err != nil {
		return cty.NilVal, err
	}
	return normalize(b, v), nil
}

// ValueFromGo is ValueFromJSON for a decoded JSON value.
func ValueFromGo(b *Block, v any) (cty.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return cty.NilVal, err
	}
	return ValueFromJSON(b, raw)
}

// StateJSON encodes a known value as JSON, the format of stored state.
func StateJSON(b *Block, v cty.Value) ([]byte, error) {
	return ctyjson.Marshal(v, b.ImpliedType())
}

func encode(b *Block, v cty.Value) ([]byte, error) {
	ty := b.ImpliedType()
	if v == cty.NilVal {
		v = cty.NullVal(ty)
	}
	return msgpack.Marshal(v, ty)
}

func decode(b *Block, raw []byte) (cty.Value, error) {
	ty := b.ImpliedType()
	if len(raw) == 0 {
		return cty.NullVal(ty), nil
	}
	// Providers may send JSON instead of msgpack (DynamicValue.json).
	// The type is an object, so msgpack starts with a map, nil or
	// extension byte (0x80 and up); JSON with "{" or "null" (below).
	if raw[0] < 0x80 {
		return ctyjson.Unmarshal(raw, ty)
	}
	return msgpack.Unmarshal(raw, ty)
}

// ValueFromState decodes stored state JSON written with the same schema.
func ValueFromState(b *Block, raw []byte) (cty.Value, error) {
	ty := b.ImpliedType()
	if len(raw) == 0 {
		return cty.NullVal(ty), nil
	}
	return ctyjson.Unmarshal(raw, ty)
}

// normalize replaces null list, set and map blocks with empty ones.
func normalize(b *Block, v cty.Value) cty.Value {
	if b == nil || v.IsNull() || !v.IsKnown() || !v.Type().IsObjectType() {
		return v
	}
	attrs := v.AsValueMap()
	if attrs == nil {
		return v
	}
	for name, nb := range b.BlockTypes {
		bv, ok := attrs[name]
		if !ok {
			continue
		}
		ety := nb.Block.ImpliedType()
		switch nb.Nesting {
		case NestingGroup:
			if bv.IsNull() {
				// A group block always exists, with its attributes null.
				bv, _ = ValueFromJSON(nb.Block, nil)
			}
			attrs[name] = normalize(nb.Block, bv)
		case NestingSingle:
			attrs[name] = normalize(nb.Block, bv)
		case NestingList, NestingSet, NestingMap:
			if bv.IsNull() {
				switch {
				case nb.Nesting == NestingList && bv.Type().IsListType():
					attrs[name] = cty.ListValEmpty(ety)
				case nb.Nesting == NestingSet:
					attrs[name] = cty.SetValEmpty(ety)
				case nb.Nesting == NestingMap && bv.Type().IsMapType():
					attrs[name] = cty.MapValEmpty(ety)
				}
				continue
			}
			attrs[name] = mapElems(bv, func(e cty.Value) cty.Value { return normalize(nb.Block, e) })
		}
	}
	return cty.ObjectVal(attrs)
}

// mapElems applies f to each element of a known collection.
func mapElems(v cty.Value, f func(cty.Value) cty.Value) cty.Value {
	if v.IsNull() || !v.IsKnown() || v.LengthInt() == 0 {
		return v
	}
	ty := v.Type()
	switch {
	case ty.IsListType():
		var out []cty.Value
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			out = append(out, f(e))
		}
		return cty.ListVal(out)
	case ty.IsSetType():
		var out []cty.Value
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			out = append(out, f(e))
		}
		return cty.SetVal(out)
	case ty.IsMapType():
		out := map[string]cty.Value{}
		for it := v.ElementIterator(); it.Next(); {
			k, e := it.Element()
			out[k.AsString()] = f(e)
		}
		return cty.MapVal(out)
	case ty.IsTupleType():
		var out []cty.Value
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			out = append(out, f(e))
		}
		return cty.TupleVal(out)
	}
	return v
}

// ProposedNew is the state Terraform proposes to a provider: the config,
// with computed values the config leaves null carried over from prior
// state, at every level of nesting. Nested list elements pair by index,
// map elements by key and set elements by their non-computed attributes.
func ProposedNew(b *Block, prior, config cty.Value) cty.Value {
	return proposedObject(b.Attributes, b.BlockTypes, prior, config)
}

func known(v cty.Value) bool { return v != cty.NilVal && !v.IsNull() && v.IsKnown() }

func proposedObject(attrs map[string]*Attribute, blocks map[string]*NestedBlock, prior, config cty.Value) cty.Value {
	if !known(config) || !known(prior) || !config.Type().IsObjectType() || !prior.Type().IsObjectType() {
		return config
	}
	cm, pm := config.AsValueMap(), prior.AsValueMap()
	if cm == nil {
		return config
	}
	for name, a := range attrs {
		cv, pv := cm[name], pm[name]
		cm[name] = proposedAttr(a, pv, cv)
	}
	for name, nb := range blocks {
		cv, pv := cm[name], pm[name]
		cm[name] = proposedNesting(nb.Nesting, nb.Block.Attributes, nb.Block.BlockTypes, pv, cv)
	}
	return cty.ObjectVal(cm)
}

func proposedAttr(a *Attribute, pv, cv cty.Value) cty.Value {
	if a.WriteOnly || pv == cty.NilVal {
		return cv
	}
	if a.Nested == nil {
		if a.Computed && cv.IsNull() {
			return pv
		}
		return cv
	}
	if cv.IsNull() {
		// Optional+computed nested attribute left out of config: keep the
		// prior value only if the provider computed it. Prior data in
		// non-computed attributes means the user set it and removed it.
		if a.Computed && !hasConfigData(a.Nested.Attributes, pv) {
			return pv
		}
		return cv
	}
	return proposedNesting(a.Nested.Nesting, a.Nested.Attributes, nil, pv, cv)
}

// hasConfigData reports whether any non-computed attribute is set in v.
func hasConfigData(attrs map[string]*Attribute, v cty.Value) bool {
	if !known(v) {
		return false
	}
	found := false
	visit := func(obj cty.Value) {
		if !known(obj) || !obj.Type().IsObjectType() {
			return
		}
		for name, a := range attrs {
			if !a.Computed && obj.Type().HasAttribute(name) && !obj.GetAttr(name).IsNull() {
				found = true
			}
		}
	}
	if v.Type().IsObjectType() {
		visit(v)
		return found
	}
	if v.CanIterateElements() {
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			visit(e)
		}
	}
	return found
}

func proposedNesting(n Nesting, attrs map[string]*Attribute, blocks map[string]*NestedBlock, pv, cv cty.Value) cty.Value {
	switch n {
	case NestingSingle, NestingGroup, NestingInvalid:
		return proposedObject(attrs, blocks, pv, cv)
	}
	if !known(cv) || cv.LengthInt() == 0 || !cv.CanIterateElements() {
		return cv
	}
	ty := cv.Type()
	switch {
	case ty.IsListType() || ty.IsTupleType():
		var ps []cty.Value
		if known(pv) && pv.CanIterateElements() {
			ps = pv.AsValueSlice()
		}
		out := make([]cty.Value, 0, cv.LengthInt())
		i := 0
		for it := cv.ElementIterator(); it.Next(); i++ {
			_, e := it.Element()
			if i < len(ps) {
				e = proposedObject(attrs, blocks, ps[i], e)
			}
			out = append(out, e)
		}
		if ty.IsTupleType() {
			return cty.TupleVal(out)
		}
		return cty.ListVal(out)
	case ty.IsMapType() || ty.IsObjectType():
		var pmv map[string]cty.Value
		if known(pv) && (pv.Type().IsMapType() || pv.Type().IsObjectType()) {
			pmv = pv.AsValueMap()
		}
		out := map[string]cty.Value{}
		for k, e := range cv.AsValueMap() {
			if p, ok := pmv[k]; ok {
				e = proposedObject(attrs, blocks, p, e)
			}
			out[k] = e
		}
		if ty.IsObjectType() {
			return cty.ObjectVal(out)
		}
		return cty.MapVal(out)
	case ty.IsSetType():
		var ps []cty.Value
		if known(pv) && pv.CanIterateElements() {
			ps = pv.AsValueSlice()
		}
		used := make([]bool, len(ps))
		var out []cty.Value
		for it := cv.ElementIterator(); it.Next(); {
			_, e := it.Element()
			for i, p := range ps {
				if !used[i] && sameConfig(attrs, blocks, p, e) {
					used[i] = true
					e = proposedObject(attrs, blocks, p, e)
					break
				}
			}
			out = append(out, e)
		}
		return cty.SetVal(out)
	}
	return cv
}

// sameConfig reports whether two objects agree on every non-computed
// attribute and nested block: the way set elements are paired.
func sameConfig(attrs map[string]*Attribute, blocks map[string]*NestedBlock, a, b cty.Value) bool {
	if !known(a) || !known(b) || !a.Type().IsObjectType() || !b.Type().IsObjectType() {
		return false
	}
	for name, at := range attrs {
		if at.Computed && !at.Optional {
			continue
		}
		bv := b.GetAttr(name)
		if at.Computed && bv.IsNull() {
			continue // optional+computed left unset: anything matches
		}
		if !a.GetAttr(name).RawEquals(bv) {
			return false
		}
	}
	for name := range blocks {
		if !a.GetAttr(name).RawEquals(b.GetAttr(name)) {
			return false
		}
	}
	return true
}

// CheckConfig reports required attributes left null and nested blocks
// with too few or too many items, as Terraform does while decoding
// configuration. Unknown values are not checked.
func (b *Block) CheckConfig(v cty.Value) Diagnostics {
	var ds Diagnostics
	b.check(v, nil, &ds)
	return ds
}

func (b *Block) check(v cty.Value, path []string, ds *Diagnostics) {
	if !known(v) || !v.Type().IsObjectType() {
		return
	}
	for name, a := range b.Attributes {
		av := v.GetAttr(name)
		p := append(append([]string(nil), path...), name)
		if a.Required && av.IsNull() {
			*ds = append(*ds, Diagnostic{Error: true, Summary: "Missing required argument", Detail: fmt.Sprintf("The argument %q is required.", name), Path: p})
		}
		if a.Nested != nil {
			a.Nested.check(av, p, ds)
		}
	}
	for name, nb := range b.BlockTypes {
		bv := v.GetAttr(name)
		p := append(append([]string(nil), path...), name)
		if !bv.IsKnown() {
			continue
		}
		n := 0
		switch nb.Nesting {
		case NestingSingle, NestingGroup:
			if !bv.IsNull() {
				n = 1
				nb.Block.check(bv, p, ds)
			}
		default:
			if !bv.IsNull() {
				n = bv.LengthInt()
				for it := bv.ElementIterator(); it.Next(); {
					_, e := it.Element()
					nb.Block.check(e, p, ds)
				}
			}
		}
		if nb.MinItems > 0 && int64(n) < nb.MinItems {
			*ds = append(*ds, Diagnostic{Error: true, Summary: "Insufficient " + name + " blocks", Detail: fmt.Sprintf("At least %d %q blocks are required.", nb.MinItems, name), Path: p})
		}
		if nb.MaxItems > 0 && int64(n) > nb.MaxItems {
			*ds = append(*ds, Diagnostic{Error: true, Summary: "Too many " + name + " blocks", Detail: fmt.Sprintf("No more than %d %q blocks are allowed.", nb.MaxItems, name), Path: p})
		}
	}
}

func (o *Object) check(v cty.Value, path []string, ds *Diagnostics) {
	if !known(v) {
		return
	}
	b := &Block{Attributes: o.Attributes}
	switch o.Nesting {
	case NestingSingle, NestingGroup:
		b.check(v, path, ds)
	default:
		if v.CanIterateElements() {
			for it := v.ElementIterator(); it.Next(); {
				_, e := it.Element()
				b.check(e, path, ds)
			}
		}
	}
}

// SensitivePath reports whether the attribute path (attribute names and
// element keys) passes through a sensitive attribute at any depth.
func (b *Block) SensitivePath(path []string) bool {
	attrs, blocks := b.Attributes, b.BlockTypes
	for i := 0; i < len(path); i++ {
		step := path[i]
		if a, ok := attrs[step]; ok {
			if a.Sensitive {
				return true
			}
			if a.Nested == nil {
				return false
			}
			if a.Nested.Nesting != NestingSingle && a.Nested.Nesting != NestingGroup {
				i++ // element key
			}
			attrs, blocks = a.Nested.Attributes, nil
			continue
		}
		if nb, ok := blocks[step]; ok {
			if nb.Nesting != NestingSingle && nb.Nesting != NestingGroup {
				i++
			}
			attrs, blocks = nb.Block.Attributes, nb.Block.BlockTypes
			continue
		}
		return false
	}
	return false
}

// SensitiveWithin reports whether the value at path is sensitive or holds
// a sensitive attribute below it: SensitivePath, or a nested block or
// attribute at path with a sensitive attribute inside.
func (b *Block) SensitiveWithin(path []string) bool {
	if b.SensitivePath(path) {
		return true
	}
	attrs, blocks := b.Attributes, b.BlockTypes
	for i := 0; i < len(path); i++ {
		step := path[i]
		if a, ok := attrs[step]; ok {
			if a.Nested == nil {
				return false
			}
			if a.Nested.Nesting != NestingSingle && a.Nested.Nesting != NestingGroup {
				i++
			}
			attrs, blocks = a.Nested.Attributes, nil
			continue
		}
		if nb, ok := blocks[step]; ok {
			if nb.Nesting != NestingSingle && nb.Nesting != NestingGroup {
				i++
			}
			attrs, blocks = nb.Block.Attributes, nb.Block.BlockTypes
			continue
		}
		return false
	}
	return (&Block{Attributes: attrs, BlockTypes: blocks}).HasSensitive()
}

// HasSensitive reports whether any attribute at any depth is sensitive.
func (b *Block) HasSensitive() bool {
	if b == nil {
		return false
	}
	for _, a := range b.Attributes {
		if a.Sensitive || a.Nested != nil && (&Block{Attributes: a.Nested.Attributes}).HasSensitive() {
			return true
		}
	}
	for _, nb := range b.BlockTypes {
		if nb.Block.HasSensitive() {
			return true
		}
	}
	return false
}

// Describe converts a value to plain JSON-friendly Go values for output:
// unknown values become Unknown and sensitive attributes become Sensitive.
func Describe(b *Block, v cty.Value) any {
	if v == cty.NilVal || v.IsNull() {
		return nil
	}
	if !v.IsKnown() {
		return Unknown
	}
	if b == nil || !v.Type().IsObjectType() {
		return plain(v)
	}
	out := map[string]any{}
	for name, av := range v.AsValueMap() {
		if a, ok := b.Attributes[name]; ok {
			out[name] = describeAttr(a, av)
			continue
		}
		if nb, ok := b.BlockTypes[name]; ok {
			switch {
			case av.IsNull():
				out[name] = nil
			case !av.IsKnown():
				out[name] = Unknown
			case nb.Nesting == NestingSingle || nb.Nesting == NestingGroup:
				out[name] = Describe(nb.Block, av)
			case av.Type().IsMapType() || av.Type().IsObjectType():
				m := map[string]any{}
				for k, e := range av.AsValueMap() {
					m[k] = Describe(nb.Block, e)
				}
				out[name] = m
			default:
				l := []any{}
				for it := av.ElementIterator(); it.Next(); {
					_, e := it.Element()
					l = append(l, Describe(nb.Block, e))
				}
				out[name] = l
			}
			continue
		}
		out[name] = plain(av)
	}
	return out
}

func describeAttr(a *Attribute, v cty.Value) any {
	switch {
	case a.Sensitive && !v.IsNull():
		return Sensitive
	case a.Nested == nil || !known(v):
		return plain(v)
	}
	inner := &Block{Attributes: a.Nested.Attributes}
	switch a.Nested.Nesting {
	case NestingSingle, NestingGroup:
		return Describe(inner, v)
	}
	if v.Type().IsMapType() || v.Type().IsObjectType() {
		m := map[string]any{}
		for k, e := range v.AsValueMap() {
			m[k] = Describe(inner, e)
		}
		return m
	}
	l := []any{}
	for it := v.ElementIterator(); it.Next(); {
		_, e := it.Element()
		l = append(l, Describe(inner, e))
	}
	return l
}

func plain(v cty.Value) any {
	if v.IsMarked() {
		v, _ = v.Unmark()
	}
	switch {
	case v.IsNull():
		return nil
	case !v.IsKnown():
		return Unknown
	}
	ty := v.Type()
	switch {
	case ty == cty.String:
		return v.AsString()
	case ty == cty.Bool:
		return v.True()
	case ty == cty.Number:
		bf := v.AsBigFloat()
		if bf.IsInt() {
			if i, acc := bf.Int64(); acc == big.Exact {
				return i
			}
		}
		f, _ := bf.Float64()
		return f
	case ty.IsObjectType() || ty.IsMapType():
		m := map[string]any{}
		for k, e := range v.AsValueMap() {
			m[k] = plain(e)
		}
		return m
	case ty.IsListType() || ty.IsSetType() || ty.IsTupleType():
		l := []any{}
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			l = append(l, plain(e))
		}
		return l
	}
	return fmt.Sprintf("%#v", v)
}

// GetAttr returns attribute path elements from an object value, for
// references such as resource.web.id or resource.web.tags.env.
func GetAttr(v cty.Value, path []string) (cty.Value, error) {
	for i, step := range path {
		switch {
		case v.IsNull():
			return cty.NilVal, fmt.Errorf("%s is null", joinPath(path[:i]))
		case !v.IsKnown():
			return cty.DynamicVal, nil
		}
		ty := v.Type()
		switch {
		case ty.IsObjectType():
			if !ty.HasAttribute(step) {
				return cty.NilVal, fmt.Errorf("no attribute %q", joinPath(path[:i+1]))
			}
			v = v.GetAttr(step)
		case ty.IsMapType():
			k := cty.StringVal(step)
			if !v.HasIndex(k).True() {
				return cty.NilVal, fmt.Errorf("no key %q", joinPath(path[:i+1]))
			}
			v = v.Index(k)
		case ty.IsListType() || ty.IsTupleType():
			var n int
			if _, err := fmt.Sscanf(step, "%d", &n); err != nil {
				return cty.NilVal, fmt.Errorf("%s: index %q is not a number", joinPath(path[:i]), step)
			}
			k := cty.NumberIntVal(int64(n))
			if !v.HasIndex(k).True() {
				return cty.NilVal, fmt.Errorf("%s: index %d out of range", joinPath(path[:i]), n)
			}
			v = v.Index(k)
		default:
			return cty.NilVal, fmt.Errorf("%s is a %s, not an object", joinPath(path[:i]), ty.FriendlyName())
		}
	}
	return v, nil
}

func joinPath(p []string) string {
	s := ""
	for i, e := range p {
		if i > 0 {
			s += "."
		}
		s += e
	}
	return s
}

// ToGo converts a known value to plain Go values (string, bool, int64 or
// float64, map[string]any, []any, nil). Unknown values become Unknown.
func ToGo(v cty.Value) any { return plain(v) }

// FromJSONValue converts any JSON-encodable Go value to a cty value of
// the type JSON implies.
func FromJSONValue(v any) (cty.Value, error) {
	if v == nil {
		return cty.NullVal(cty.DynamicPseudoType), nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return cty.NilVal, err
	}
	ty, err := ctyjson.ImpliedType(raw)
	if err != nil {
		return cty.NilVal, err
	}
	return ctyjson.Unmarshal(raw, ty)
}

// Normalize replaces null list, set and map blocks with empty ones, as
// Terraform does before sending config to a provider.
func Normalize(b *Block, v cty.Value) cty.Value { return normalize(b, v) }

// HasWriteOnly reports whether a block has any write-only attribute.
func HasWriteOnly(b *Block) bool {
	return b != nil && hasWriteOnly(b.Attributes, b.BlockTypes)
}

func hasWriteOnly(attrs map[string]*Attribute, blocks map[string]*NestedBlock) bool {
	for _, a := range attrs {
		if a.WriteOnly || a.Nested != nil && hasWriteOnly(a.Nested.Attributes, nil) {
			return true
		}
	}
	for _, nb := range blocks {
		if hasWriteOnly(nb.Block.Attributes, nb.Block.BlockTypes) {
			return true
		}
	}
	return false
}

// StripWriteOnly nulls every write-only attribute. Write-only values go
// to the provider in config and are never stored: not in state, plans,
// history or reports.
func StripWriteOnly(b *Block, v cty.Value) cty.Value {
	if !HasWriteOnly(b) {
		return v
	}
	return stripObject(b.Attributes, b.BlockTypes, v)
}

func stripObject(attrs map[string]*Attribute, blocks map[string]*NestedBlock, v cty.Value) cty.Value {
	if v == cty.NilVal || v.IsNull() || !v.IsKnown() || !v.Type().IsObjectType() {
		return v
	}
	m := v.AsValueMap()
	if m == nil {
		return v
	}
	for name, a := range attrs {
		av, ok := m[name]
		if !ok {
			continue
		}
		switch {
		case a.WriteOnly:
			m[name] = cty.NullVal(av.Type())
		case a.Nested != nil:
			m[name] = stripEach(a.Nested.Nesting, av, func(e cty.Value) cty.Value { return stripObject(a.Nested.Attributes, nil, e) })
		}
	}
	for name, nb := range blocks {
		if bv, ok := m[name]; ok {
			m[name] = stripEach(nb.Nesting, bv, func(e cty.Value) cty.Value { return stripObject(nb.Block.Attributes, nb.Block.BlockTypes, e) })
		}
	}
	return cty.ObjectVal(m)
}

// stripEach applies fn to a nested value's objects.
func stripEach(n Nesting, v cty.Value, fn func(cty.Value) cty.Value) cty.Value {
	if v.IsNull() || !v.IsKnown() {
		return v
	}
	switch n {
	case NestingSingle, NestingGroup:
		return fn(v)
	}
	ty := v.Type()
	if v.LengthInt() == 0 {
		return v
	}
	switch {
	case ty.IsListType() || ty.IsTupleType():
		var out []cty.Value
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			out = append(out, fn(e))
		}
		if ty.IsTupleType() {
			return cty.TupleVal(out)
		}
		return cty.ListVal(out)
	case ty.IsSetType():
		var out []cty.Value
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			out = append(out, fn(e))
		}
		return cty.SetVal(out)
	case ty.IsMapType() || ty.IsObjectType():
		out := map[string]cty.Value{}
		for it := v.ElementIterator(); it.Next(); {
			k, e := it.Element()
			out[k.AsString()] = fn(e)
		}
		if ty.IsObjectType() {
			return cty.ObjectVal(out)
		}
		return cty.MapVal(out)
	}
	return v
}
