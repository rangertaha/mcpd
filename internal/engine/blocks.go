package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Input is a typed plan parameter.
type Input struct {
	// Type uses Terraform's type syntax: string, number, bool, any,
	// list(string), map(number), set(string), object({name=string}), ...
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	Default     any    `json:"default,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Sensitive   bool   `json:"sensitive,omitempty"`
	// Validation.
	Enum    []any    `json:"enum,omitempty"`
	Pattern string   `json:"pattern,omitempty"` // strings: a regular expression the whole value must match
	Min     *float64 `json:"min,omitempty"`     // numbers: value; strings and collections: length
	Max     *float64 `json:"max,omitempty"`
}

// ContextUse declares a context entry a plan reads.
type ContextUse struct {
	Scope       string `json:"scope"`
	Key         string `json:"key"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"` // fail before running if missing
}

// Prompt is a reusable instruction for agents, published as an MCP prompt.
type Prompt struct {
	Description string      `json:"description,omitempty"`
	Template    string      `json:"template"` // text; {{name}} is replaced by an argument
	Arguments   []PromptArg `json:"arguments,omitempty"`
}

// PromptArg is a prompt argument.
type PromptArg struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Render fills a prompt's template.
func (p *Prompt) Render(args map[string]string) (string, error) {
	for _, a := range p.Arguments {
		if a.Required && args[a.Name] == "" {
			return "", fmt.Errorf("argument %s is required", a.Name)
		}
	}
	out := p.Template
	for _, a := range p.Arguments {
		out = strings.ReplaceAll(out, "{{"+a.Name+"}}", args[a.Name])
	}
	return out, nil
}

// Module uses another plan as a building block.
type Module struct {
	Plan      string         `json:"plan"`             // the plan to use
	Inputs    map[string]any `json:"inputs,omitempty"` // values or expressions in this plan
	DependsOn []string       `json:"depends_on,omitempty"`
}

// ParseType parses a type in Terraform syntax.
func ParseType(s string) (cty.Type, error) {
	if s == "" || s == "any" {
		return cty.DynamicPseudoType, nil
	}
	expr, diags := hclsyntax.ParseExpression([]byte(s), "type", hcl.InitialPos)
	if diags.HasErrors() {
		return cty.NilType, fmt.Errorf("type %q: %s", s, diags.Error())
	}
	ty, diags := typeexpr.TypeConstraint(expr)
	if diags.HasErrors() {
		return cty.NilType, fmt.Errorf("type %q: %s", s, diags.Error())
	}
	return ty, nil
}

func (in *Input) check() error {
	if in == nil {
		return errors.New("empty")
	}
	if _, err := ParseType(in.Type); err != nil {
		return err
	}
	if in.Pattern != "" {
		if _, err := regexp.Compile(in.Pattern); err != nil {
			return fmt.Errorf("pattern: %w", err)
		}
	}
	if in.Required && in.Default != nil {
		return errors.New("required inputs have no default")
	}
	if in.Default != nil && len(refsIn(in.Default)) > 0 {
		return errors.New("defaults cannot contain references")
	}
	if in.Default != nil {
		if _, err := in.Value(in.Default); err != nil {
			return fmt.Errorf("default: %w", err)
		}
	}
	return nil
}

// Value converts and validates a value for the input.
func (in *Input) Value(v any) (cty.Value, error) {
	cv, err := tfplugin.FromJSONValue(normalizeJSON(v))
	if err != nil {
		return cty.NilVal, err
	}
	return in.Convert(cv)
}

// Convert converts a value to the input's type and validates it. Unknown
// values (known only after apply) are converted but not validated.
func (in *Input) Convert(cv cty.Value) (cty.Value, error) {
	ty, err := ParseType(in.Type)
	if err != nil {
		return cty.NilVal, err
	}
	if ty != cty.DynamicPseudoType {
		if cv, err = convert.Convert(cv, ty); err != nil {
			return cty.NilVal, fmt.Errorf("want %s: %s", in.Type, err)
		}
	}
	if cv.IsNull() {
		if in.Required {
			return cty.NilVal, errors.New("is required")
		}
		return cv, nil
	}
	if !cv.IsWhollyKnown() {
		return cv, nil // known after apply: checked then
	}
	if len(in.Enum) > 0 {
		ok := false
		for _, e := range in.Enum {
			ev, err := tfplugin.FromJSONValue(normalizeJSON(e))
			if err == nil {
				if c, err := convert.Convert(ev, cv.Type()); err == nil && c.Equals(cv).True() {
					ok = true
				}
			}
		}
		if !ok {
			return cty.NilVal, fmt.Errorf("must be one of %v", in.Enum)
		}
	}
	if in.Pattern != "" && cv.Type() == cty.String {
		if !regexp.MustCompile(`^(?:` + in.Pattern + `)$`).MatchString(cv.AsString()) {
			return cty.NilVal, fmt.Errorf("must match %s", in.Pattern)
		}
	}
	if in.Min != nil || in.Max != nil {
		var n float64
		switch {
		case cv.Type() == cty.Number:
			n, _ = cv.AsBigFloat().Float64()
		case cv.Type() == cty.String:
			n = float64(len([]rune(cv.AsString())))
		case cv.CanIterateElements():
			n = float64(cv.LengthInt())
		}
		if in.Min != nil && n < *in.Min {
			return cty.NilVal, fmt.Errorf("must be at least %v", *in.Min)
		}
		if in.Max != nil && n > *in.Max {
			return cty.NilVal, fmt.Errorf("must be at most %v", *in.Max)
		}
	}
	if in.Sensitive {
		cv = cv.Mark(sensitiveMark)
	}
	return cv, nil
}

// normalizeJSON turns float64 numbers (from encoding/json without
// UseNumber) into json.Number so FromJSONValue keeps precision.
func normalizeJSON(v any) any {
	switch x := v.(type) {
	case moduleExpr:
		return x.rewrap(normalizeJSON(x.V))
	case float64:
		return json.Number(new(big.Float).SetFloat64(x).Text('g', -1))
	case int:
		return json.Number(fmt.Sprint(x))
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = normalizeJSON(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = normalizeJSON(e)
		}
		return l
	}
	return v
}

// normalize folds the short variables form into inputs.
func (s *Spec) normalize() error {
	if s.Inputs == nil {
		s.Inputs = map[string]*Input{}
	}
	for k, v := range s.Variables {
		if _, dup := s.Inputs[k]; dup {
			return fmt.Errorf("plan spec: %s is both a variable and an input", k)
		}
		s.Inputs[k] = &Input{Default: v}
	}
	s.Variables = nil
	return nil
}

// Signature summarizes a plan as a building block: what it takes, what
// it returns and how to use it.
type Signature struct {
	Description  string               `json:"description,omitempty"`
	Instructions string               `json:"instructions,omitempty"`
	Inputs       map[string]InputSig  `json:"inputs,omitempty"`
	Outputs      map[string]OutputSig `json:"outputs,omitempty"`
	Context      []ContextUse         `json:"context,omitempty"`
	Prompts      map[string]string    `json:"prompts,omitempty"`
	Modules      map[string]string    `json:"modules,omitempty"` // name -> plan
	Nodes        int                  `json:"nodes"`
}

// InputSig describes an input.
type InputSig struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Default     any    `json:"default,omitempty"`
	Sensitive   bool   `json:"sensitive,omitempty"`
}

// OutputSig describes an output.
type OutputSig struct {
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	Sensitive   bool   `json:"sensitive,omitempty"`
}

// Signature returns the plan's building-block summary.
func (s *Spec) Signature() Signature {
	sig := Signature{Description: s.Description, Instructions: s.Instructions, Context: s.Context,
		Nodes: len(s.Resources) + len(s.Data)}
	if len(s.Inputs) > 0 {
		sig.Inputs = map[string]InputSig{}
		for n, in := range s.Inputs {
			t := in.Type
			if t == "" {
				t = "any"
			}
			d := in.Default
			if in.Sensitive {
				d = nil
			}
			sig.Inputs[n] = InputSig{Type: t, Description: in.Description, Required: in.Required, Default: d, Sensitive: in.Sensitive}
		}
	}
	if len(s.Outputs) > 0 {
		sig.Outputs = map[string]OutputSig{}
		for n, o := range s.Outputs {
			sig.Outputs[n] = OutputSig{Type: o.Type, Description: o.Description, Sensitive: o.Sensitive}
		}
	}
	if len(s.Prompts) > 0 {
		sig.Prompts = map[string]string{}
		for n, p := range s.Prompts {
			sig.Prompts[n] = p.Description
		}
	}
	if len(s.Modules) > 0 {
		sig.Modules = map[string]string{}
		for n, m := range s.Modules {
			sig.Modules[n] = m.Plan
		}
	}
	return sig
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
