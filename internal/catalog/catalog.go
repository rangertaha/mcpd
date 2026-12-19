// Package catalog describes what a Terraform provider offers, derived
// from its schema: types, attributes, the flags and shorthand that set
// them, and how safe each verb is. The command line and the agent tools
// are built from it, with no per-type code.
package catalog

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Provider is one provider's catalog.
type Provider struct {
	Name        string  `json:"name"`
	Version     string  `json:"version,omitempty"`
	Description string  `json:"description,omitempty"`
	Config      []*Attr `json:"config,omitempty"` // provider configuration
	Types       []*Type `json:"types"`
}

// Type is a resource type, a data source, or both under one name.
type Type struct {
	Name        string  `json:"name"`  // full name, such as aws_instance
	Short       string  `json:"short"` // without the provider prefix: instance
	Description string  `json:"description,omitempty"`
	Resource    []*Attr `json:"resource,omitempty"` // attributes, when it is a resource
	Data        []*Attr `json:"data,omitempty"`     // attributes, when it is a data source
	IsResource  bool    `json:"is_resource"`
	IsData      bool    `json:"is_data"`
}

// Attribute kinds.
const (
	KindString  = "string"
	KindNumber  = "number"
	KindBool    = "bool"
	KindList    = "list"    // list or set of scalars
	KindMap     = "map"     // map of scalars
	KindObject  = "object"  // one nested object (block or object attribute)
	KindObjects = "objects" // list or set of nested objects
	KindOther   = "other"   // set with -f only, see Unsupported
)

// Attr is one attribute or nested block.
type Attr struct {
	Name        string          `json:"name"`
	Flag        string          `json:"flag"` // kebab-case flag name
	Description string          `json:"description,omitempty"`
	Kind        string          `json:"kind"`
	Elem        string          `json:"elem,omitempty"` // scalar element kind of lists and maps
	Set         bool            `json:"set,omitempty"`  // unordered collection
	Required    bool            `json:"required,omitempty"`
	Optional    bool            `json:"optional,omitempty"`
	Computed    bool            `json:"computed,omitempty"`
	Sensitive   bool            `json:"sensitive,omitempty"`
	WriteOnly   bool            `json:"write_only,omitempty"` // sent to the provider, never stored
	Deprecated  bool            `json:"deprecated,omitempty"`
	MaxItems    int64           `json:"max_items,omitempty"`
	Wrap        bool            `json:"wrap,omitempty"`  // a block list of at most one, set as one object
	Attrs       []*Attr         `json:"attrs,omitempty"` // members of objects
	Unsupported string          `json:"unsupported,omitempty"`
	CtyType     json.RawMessage `json:"cty_type,omitempty"`
}

// Settable reports whether a user can set the attribute.
func (a *Attr) Settable() bool { return !a.Computed || a.Optional || a.Required }

// Type is the attribute's value type.
func (a *Attr) Type() cty.Type {
	if len(a.CtyType) == 0 {
		return cty.DynamicPseudoType
	}
	t, err := ctyjson.UnmarshalType(a.CtyType)
	if err != nil {
		return cty.DynamicPseudoType
	}
	return t
}

// Flag converts snake_case to kebab-case.
func Flag(name string) string { return strings.ReplaceAll(name, "_", "-") }

// Short strips the provider prefix from a type name.
func Short(provider, typ string) string {
	if s, ok := strings.CutPrefix(typ, provider+"_"); ok && s != "" {
		return s
	}
	return typ
}

// TypePrefix is the provider's type name as its types use it (aws in
// aws_instance), whatever name it was installed under.
func TypePrefix(s *tfplugin.ProviderSchema) string {
	count := map[string]int{}
	for _, m := range []map[string]*tfplugin.Schema{s.Resources, s.DataSources} {
		for n := range m {
			if i := strings.Index(n, "_"); i > 0 {
				count[n[:i]]++
			} else {
				count[n]++
			}
		}
	}
	best, n := "", 0
	for k, c := range count {
		if c > n || (c == n && k < best) {
			best, n = k, c
		}
	}
	return best
}

// Build derives a catalog from a provider schema.
func Build(name, version string, s *tfplugin.ProviderSchema) *Provider {
	p := &Provider{Name: name, Version: version}
	prefix := TypePrefix(s)
	if prefix == "" {
		prefix = name
	}
	if s.Provider != nil && s.Provider.Block != nil {
		p.Config = attrs(s.Provider.Block, 0)
		p.Description = s.Provider.Block.Description
	}
	types := map[string]*Type{}
	get := func(n string) *Type {
		if t, ok := types[n]; ok {
			return t
		}
		t := &Type{Name: n, Short: Short(prefix, n)}
		types[n] = t
		return t
	}
	for n, rs := range s.Resources {
		t := get(n)
		t.IsResource, t.Resource = true, attrs(rs.Block, 0)
		if rs.Block != nil {
			t.Description = rs.Block.Description
		}
	}
	for n, ds := range s.DataSources {
		t := get(n)
		t.IsData, t.Data = true, attrs(ds.Block, 0)
		if t.Description == "" && ds.Block != nil {
			t.Description = ds.Block.Description
		}
	}
	for _, t := range types {
		p.Types = append(p.Types, t)
	}
	sort.Slice(p.Types, func(i, j int) bool { return p.Types[i].Short < p.Types[j].Short })
	return p
}

// EmptyBlocks fills required blocks that need no attributes (such as
// azurerm's features {}) when they are not set.
func EmptyBlocks(attrs []*Attr, set map[string]any) {
	for _, a := range attrs {
		if !a.Required || a.Kind != KindObject && a.Kind != KindObjects {
			continue
		}
		if _, ok := set[a.Name]; ok {
			continue
		}
		needs := false
		for _, s := range a.Attrs {
			needs = needs || s.Required
		}
		if needs {
			continue
		}
		if a.Wrap || a.Kind == KindObjects {
			set[a.Name] = []any{map[string]any{}}
		} else {
			set[a.Name] = map[string]any{}
		}
	}
}

// Find returns the attribute with a name.
func Find(attrs []*Attr, name string) *Attr {
	for _, a := range attrs {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// Type finds a type by short or full name.
func (p *Provider) Type(name string) (*Type, error) {
	for _, t := range p.Types {
		if t.Short == name || t.Name == name {
			return t, nil
		}
	}
	return nil, fmt.Errorf("provider %s has no type %q (see: mcpd p %s help)", p.Name, name, p.Name)
}

// maxDepth is how deep shorthand goes; deeper values are set with -f.
const maxDepth = 3

func attrs(b *tfplugin.Block, depth int) []*Attr {
	if b == nil {
		return nil
	}
	var out []*Attr
	for n, a := range b.Attributes {
		out = append(out, attribute(n, a, depth))
	}
	for n, nb := range b.BlockTypes {
		out = append(out, block(n, nb, depth))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func scalar(t cty.Type) string {
	switch {
	case t == cty.String:
		return KindString
	case t == cty.Number:
		return KindNumber
	case t == cty.Bool:
		return KindBool
	}
	return ""
}

func attribute(n string, a *tfplugin.Attribute, depth int) *Attr {
	out := &Attr{Name: n, Flag: Flag(n), Description: a.Description, Required: a.Required, Optional: a.Optional,
		Computed: a.Computed, Sensitive: a.Sensitive || a.WriteOnly, WriteOnly: a.WriteOnly, Deprecated: a.Deprecated}
	t := a.Type
	if a.Nested != nil {
		t = cty.DynamicPseudoType
		if nb := nestedType(a); nb != cty.NilType {
			t = nb
		}
	}
	out.CtyType, _ = ctyjson.MarshalType(t)
	classify(out, t, depth)
	if a.Nested != nil && len(out.Attrs) > 0 {
		// Members from the schema, not the type: the type has no
		// required, sensitive or write-only flags.
		out.Attrs = nestedAttrs(a.Nested.Attributes, depth+1)
	}
	return out
}

func nestedAttrs(m map[string]*tfplugin.Attribute, depth int) []*Attr {
	out := make([]*Attr, 0, len(m))
	for n, a := range m {
		out = append(out, attribute(n, a, depth))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func nestedType(a *tfplugin.Attribute) (t cty.Type) {
	defer func() {
		if recover() != nil {
			t = cty.NilType
		}
	}()
	b := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{"x": a}}
	return b.ImpliedType().AttributeType("x")
}

// classify sets Kind, Elem and member attributes from a value type.
func classify(out *Attr, t cty.Type, depth int) {
	if k := scalar(t); k != "" {
		out.Kind = k
		return
	}
	switch {
	case t == cty.DynamicPseudoType:
		out.Kind, out.Unsupported = KindOther, "any type: set with -f"
	case t.IsListType() || t.IsSetType():
		et := t.ElementType()
		out.Set = t.IsSetType()
		if k := scalar(et); k != "" {
			out.Kind, out.Elem = KindList, k
		} else if et.IsObjectType() && depth < maxDepth {
			out.Kind, out.Attrs = KindObjects, objectAttrs(et, depth+1)
		} else {
			out.Kind, out.Unsupported = KindOther, "nested too deep for shorthand: set with -f"
		}
	case t.IsMapType():
		if k := scalar(t.ElementType()); k != "" {
			out.Kind, out.Elem = KindMap, k
		} else {
			out.Kind, out.Unsupported = KindOther, "map of complex values: set with -f"
		}
	case t.IsObjectType() && depth < maxDepth:
		out.Kind, out.Attrs = KindObject, objectAttrs(t, depth+1)
	case t.IsTupleType():
		out.Kind, out.Unsupported = KindOther, "tuple: set with -f"
	default:
		out.Kind, out.Unsupported = KindOther, "nested too deep for shorthand: set with -f"
	}
}

func objectAttrs(t cty.Type, depth int) []*Attr {
	var out []*Attr
	for n, at := range t.AttributeTypes() {
		a := &Attr{Name: n, Flag: Flag(n), Optional: true}
		if t.AttributeOptional(n) {
			a.Optional = true
		}
		a.CtyType, _ = ctyjson.MarshalType(at)
		classify(a, at, depth)
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func block(n string, nb *tfplugin.NestedBlock, depth int) *Attr {
	out := &Attr{Name: n, Flag: Flag(n), Required: nb.MinItems > 0, Optional: nb.MinItems == 0, MaxItems: nb.MaxItems}
	if nb.Block != nil {
		out.Description = nb.Block.Description
		out.Deprecated = nb.Block.Deprecated
	}
	out.CtyType, _ = ctyjson.MarshalType(nb.Block.ImpliedType())
	if depth >= maxDepth {
		out.Kind, out.Unsupported = KindOther, "nested too deep for shorthand: set with -f"
		return out
	}
	switch nb.Nesting {
	case tfplugin.NestingSingle, tfplugin.NestingGroup:
		out.Kind = KindObject
	case tfplugin.NestingList, tfplugin.NestingSet:
		out.Kind, out.Set = KindObjects, nb.Nesting == tfplugin.NestingSet
		if nb.MaxItems == 1 {
			out.Kind, out.Wrap = KindObject, true // a list of at most one reads as one object
		}
	default:
		out.Kind, out.Unsupported = KindOther, "map of blocks: set with -f"
		return out
	}
	out.Attrs = attrs(nb.Block, depth+1)
	return out
}

// WriteOnlyLiteral returns the path of a write-only attribute that cfg
// gives a literal value (not a ${...} reference), or "".
func WriteOnlyLiteral(attrs []*Attr, cfg map[string]any) string {
	return findIn(attrs, cfg, func(a *Attr, v any) bool { return a.WriteOnly && hasLiteral(v) })
}

// SensitiveRefLiteral returns the path of a sensitive attribute that cfg
// gives a literal value rather than a ${...} reference, or "". Plans may
// take a sensitive value from any reference (a secret or a variable
// given at run time), never as a stored literal.
func SensitiveRefLiteral(attrs []*Attr, cfg map[string]any) string {
	return findIn(attrs, cfg, func(a *Attr, v any) bool { return a.Sensitive && hasLiteral(v) })
}

// hasLiteral reports whether v holds a value that is not one whole
// ${...} reference ("pa${x}" is partly literal).
func hasLiteral(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return !oneRefRE.MatchString(x)
	case []any:
		for _, e := range x {
			if hasLiteral(e) {
				return true
			}
		}
		return false
	case map[string]any:
		for _, e := range x {
			if hasLiteral(e) {
				return true
			}
		}
		return false
	}
	return true
}
