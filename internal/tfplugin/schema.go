// Package tfplugin runs Terraform providers and talks to them over the
// Terraform plugin protocol, versions 5 and 6, the same way Terraform
// does: go-plugin handshake, gRPC, msgpack-encoded values.
package tfplugin

import (
	"fmt"
	"sort"

	"github.com/zclconf/go-cty/cty"
)

// Nesting is how a nested block or nested attribute repeats.
type Nesting int

// Nesting modes, matching the protocol's.
const (
	NestingInvalid Nesting = iota
	NestingSingle
	NestingList
	NestingSet
	NestingMap
	NestingGroup
)

func (n Nesting) String() string {
	return [...]string{"invalid", "single", "list", "set", "map", "group"}[n]
}

// Schema is the schema of a provider, resource or data source.
type Schema struct {
	Version int64  `json:"version"`
	Block   *Block `json:"block"`
}

// Block is a configuration block: attributes and nested blocks.
type Block struct {
	Attributes  map[string]*Attribute   `json:"attributes,omitempty"`
	BlockTypes  map[string]*NestedBlock `json:"block_types,omitempty"`
	Description string                  `json:"description,omitempty"`
	Deprecated  bool                    `json:"deprecated,omitempty"`
}

// Attribute is one attribute of a block.
type Attribute struct {
	Type        cty.Type `json:"-"`
	TypeName    string   `json:"type"`
	Nested      *Object  `json:"nested,omitempty"` // protocol 6 nested attributes
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Optional    bool     `json:"optional,omitempty"`
	Computed    bool     `json:"computed,omitempty"`
	Sensitive   bool     `json:"sensitive,omitempty"`
	WriteOnly   bool     `json:"write_only,omitempty"`
	Deprecated  bool     `json:"deprecated,omitempty"`
}

// Object is a protocol 6 nested attribute type.
type Object struct {
	Attributes map[string]*Attribute `json:"attributes"`
	Nesting    Nesting               `json:"nesting"`
}

// NestedBlock is a block type nested in another block.
type NestedBlock struct {
	Block    *Block  `json:"block"`
	Nesting  Nesting `json:"nesting"`
	MinItems int64   `json:"min_items,omitempty"`
	MaxItems int64   `json:"max_items,omitempty"`
}

// ProviderSchema is everything a provider's GetProviderSchema returns.
type ProviderSchema struct {
	Provider    *Schema            `json:"provider"`
	Resources   map[string]*Schema `json:"resources"`
	DataSources map[string]*Schema `json:"data_sources"`
}

// ImpliedType is the cty object type of a block's values.
func (b *Block) ImpliedType() cty.Type {
	if b == nil {
		return cty.EmptyObject
	}
	atys := map[string]cty.Type{}
	for name, a := range b.Attributes {
		atys[name] = a.impliedType()
	}
	for name, nb := range b.BlockTypes {
		ety := nb.Block.ImpliedType()
		switch nb.Nesting {
		case NestingSingle, NestingGroup:
			atys[name] = ety
		case NestingList:
			if ety.HasDynamicTypes() {
				atys[name] = cty.DynamicPseudoType
			} else {
				atys[name] = cty.List(ety)
			}
		case NestingSet:
			atys[name] = cty.Set(ety)
		case NestingMap:
			if ety.HasDynamicTypes() {
				atys[name] = cty.DynamicPseudoType
			} else {
				atys[name] = cty.Map(ety)
			}
		}
	}
	return cty.Object(atys)
}

func (a *Attribute) impliedType() cty.Type {
	if a.Nested == nil {
		return a.Type
	}
	return a.Nested.impliedType()
}

func (o *Object) impliedType() cty.Type {
	atys := map[string]cty.Type{}
	for name, a := range o.Attributes {
		atys[name] = a.impliedType()
	}
	ety := cty.Object(atys)
	switch o.Nesting {
	case NestingList:
		return cty.List(ety)
	case NestingSet:
		return cty.Set(ety)
	case NestingMap:
		return cty.Map(ety)
	default:
		return ety
	}
}

// Names returns the sorted keys of a schema map.
func Names(m map[string]*Schema) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func typeName(t cty.Type) string {
	if t == cty.NilType {
		return ""
	}
	return t.FriendlyName()
}

func parseType(raw []byte) (cty.Type, error) {
	if len(raw) == 0 {
		return cty.NilType, nil
	}
	var t cty.Type
	if err := t.UnmarshalJSON(raw); err != nil {
		return cty.NilType, fmt.Errorf("attribute type %s: %w", raw, err)
	}
	return t, nil
}
