package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Value prefixes.
const (
	FilePrefix   = "file://"
	SecretPrefix = "secret://"
)

// node is parsed shorthand: a string, an object or a list.
type node struct {
	str    *string
	obj    [][2]any // key string, value *node
	list   []*node
	isObj  bool
	isList bool
}

type parser struct {
	s   string
	pos int
}

func (p *parser) peek() byte {
	if p.pos < len(p.s) {
		return p.s[p.pos]
	}
	return 0
}

func (p *parser) errf(format string, args ...any) error {
	return fmt.Errorf("at character %d: %s", p.pos+1, fmt.Sprintf(format, args...))
}

// parseShorthand reads AWS-style shorthand: K=V,K2={A=B},K3=[a,b],
// [{...},{...}], or plain values. top is how the whole string reads:
// "object", "list" or "value".
func parseShorthand(s, top string) (*node, error) {
	p := &parser{s: s}
	var n *node
	var err error
	switch top {
	case "object":
		if strings.HasPrefix(s, "{") {
			n, err = p.value()
		} else {
			n, err = p.members(0)
		}
	case "list":
		if strings.HasPrefix(s, "[") {
			n, err = p.value()
		} else {
			n, err = p.items(0)
		}
	default:
		n, err = p.value()
	}
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.s) {
		return nil, p.errf("unexpected %q", p.s[p.pos:])
	}
	return n, nil
}

// value reads one value: {object}, [list], "quoted" or bare text.
func (p *parser) value() (*node, error) {
	switch p.peek() {
	case '{':
		p.pos++
		n, err := p.members('}')
		if err != nil {
			return nil, err
		}
		if p.peek() != '}' {
			return nil, p.errf("missing }")
		}
		p.pos++
		return n, nil
	case '[':
		p.pos++
		n, err := p.items(']')
		if err != nil {
			return nil, err
		}
		if p.peek() != ']' {
			return nil, p.errf("missing ]")
		}
		p.pos++
		return n, nil
	case '"':
		p.pos++
		var b strings.Builder
		for p.pos < len(p.s) && p.s[p.pos] != '"' {
			if p.s[p.pos] == '\\' && p.pos+1 < len(p.s) {
				p.pos++
			}
			b.WriteByte(p.s[p.pos])
			p.pos++
		}
		if p.peek() != '"' {
			return nil, p.errf("missing closing quote")
		}
		p.pos++
		v := b.String()
		return &node{str: &v}, nil
	}
	start := p.pos
	depth := 0
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if (c == ',' || c == '}' || c == ']') && depth == 0 {
			break
		}
		if c == '(' {
			depth++
		} else if c == ')' && depth > 0 {
			depth--
		}
		p.pos++
	}
	v := p.s[start:p.pos]
	return &node{str: &v}, nil
}

func (p *parser) members(end byte) (*node, error) {
	n := &node{isObj: true}
	for p.pos < len(p.s) && p.peek() != end {
		start := p.pos
		for p.pos < len(p.s) && p.s[p.pos] != '=' && p.s[p.pos] != ',' && p.s[p.pos] != end {
			p.pos++
		}
		key := strings.TrimSpace(p.s[start:p.pos])
		if p.peek() != '=' || key == "" {
			return nil, p.errf("want KEY=VALUE, got %q", p.s[start:p.pos])
		}
		p.pos++
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		n.obj = append(n.obj, [2]any{key, v})
		if err := p.separator(end); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// separator consumes the comma after a member or item. Anything else
// must be the closing bracket (or the end of a top-level value).
func (p *parser) separator(end byte) error {
	switch c := p.peek(); {
	case c == ',':
		p.pos++
		return nil
	case p.pos >= len(p.s), end != 0 && c == end:
		return nil
	default:
		return p.errf("unexpected %q", c)
	}
}

func (p *parser) items(end byte) (*node, error) {
	n := &node{isList: true}
	for p.pos < len(p.s) && p.peek() != end {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		n.list = append(n.list, v)
		if err := p.separator(end); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// norm makes VolumeSize, volume-size and volume_size the same key.
func norm(s string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(s))
}

// Parse turns the values given for one flag (repeated flags are several
// values) into a config value for the attribute.
func Parse(a *Attr, vals []string) (any, error) {
	if a.Kind == KindOther {
		return nil, fmt.Errorf("--%s: %s", a.Flag, a.Unsupported)
	}
	if !a.Settable() {
		return nil, fmt.Errorf("--%s is computed by the provider and cannot be set", a.Flag)
	}
	v, err := parseValues(a, vals)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", a.Flag, err)
	}
	// Every value of a sensitive attribute, and of sensitive members of
	// objects, must be secret://NAME: "secret://a,hunter2" would store
	// hunter2 in clear.
	if a.Sensitive && !SecretOnly(v) {
		return nil, fmt.Errorf("--%s is sensitive: give each value as secret://NAME (store it with: mcpd secret set PROVIDER/NAME)", a.Flag)
	}
	if m, ok := v.(map[string]any); ok {
		if p := SensitiveLiteral(a.Attrs, m); p != "" {
			return nil, fmt.Errorf("--%s: %s is sensitive: give it as secret://NAME", a.Flag, p)
		}
	} else if l, ok := v.([]any); ok {
		for _, e := range l {
			if m, ok := e.(map[string]any); ok {
				if p := SensitiveLiteral(a.Attrs, m); p != "" {
					return nil, fmt.Errorf("--%s: %s is sensitive: give it as secret://NAME", a.Flag, p)
				}
			}
		}
	}
	return v, nil
}

func parseValues(a *Attr, vals []string) (any, error) {
	switch a.Kind {
	case KindString, KindNumber, KindBool:
		if len(vals) != 1 {
			return nil, errors.New("given more than once")
		}
		return scalarValue(a.Kind, vals[0])
	case KindList:
		var out []any
		for _, v := range vals {
			n, err := parseShorthand(v, "list")
			if err != nil {
				return nil, err
			}
			for _, it := range n.list {
				if it.str == nil {
					return nil, errors.New("want plain values")
				}
				x, err := scalarValue(a.Elem, *it.str)
				if err != nil {
					return nil, err
				}
				out = append(out, x)
			}
		}
		return out, nil
	case KindMap:
		out := map[string]any{}
		for _, v := range vals {
			n, err := parseShorthand(v, "object")
			if err != nil {
				return nil, err
			}
			for _, kv := range n.obj {
				vn := kv[1].(*node)
				if vn.str == nil {
					return nil, fmt.Errorf("%s: want a plain value", kv[0])
				}
				x, err := scalarValue(a.Elem, *vn.str)
				if err != nil {
					return nil, err
				}
				out[kv[0].(string)] = x
			}
		}
		return out, nil
	case KindObject:
		if len(vals) != 1 {
			return nil, errors.New("given more than once (it holds one object)")
		}
		n, err := parseShorthand(vals[0], "object")
		if err != nil {
			return nil, err
		}
		o, err := objectValue(a.Attrs, n)
		if err != nil {
			return nil, err
		}
		if a.Wrap {
			return []any{o}, nil
		}
		return o, nil
	case KindObjects:
		var out []any
		for _, v := range vals {
			top := "object"
			if strings.HasPrefix(strings.TrimSpace(v), "[") {
				top = "list"
			}
			n, err := parseShorthand(strings.TrimSpace(v), top)
			if err != nil {
				return nil, err
			}
			items := []*node{n}
			if n.isList {
				items = n.list
			}
			for _, it := range items {
				o, err := objectValue(a.Attrs, it)
				if err != nil {
					return nil, err
				}
				out = append(out, o)
			}
		}
		if a.MaxItems > 0 && int64(len(out)) > a.MaxItems {
			return nil, fmt.Errorf("at most %d allowed, got %d", a.MaxItems, len(out))
		}
		return out, nil
	}
	return nil, fmt.Errorf("cannot be set from the command line")
}

func objectValue(attrs []*Attr, n *node) (map[string]any, error) {
	if !n.isObj {
		return nil, errors.New("want KEY=VALUE,... or {KEY=VALUE,...}")
	}
	byKey := map[string]*Attr{}
	for _, a := range attrs {
		byKey[norm(a.Name)] = a
	}
	out := map[string]any{}
	for _, kv := range n.obj {
		key := kv[0].(string)
		a, ok := byKey[norm(key)]
		if !ok {
			var names []string
			for _, a := range attrs {
				if a.Settable() {
					names = append(names, a.Name)
				}
			}
			return nil, fmt.Errorf("unknown key %q (keys: %s)", key, strings.Join(names, ", "))
		}
		vn := kv[1].(*node)
		var v any
		var err error
		switch {
		case a.Kind == KindOther:
			err = errors.New(a.Unsupported)
		case vn.str != nil:
			v, err = parseValues(a, []string{*vn.str})
		case vn.isObj && (a.Kind == KindObject || a.Kind == KindMap || a.Kind == KindObjects):
			if a.Kind == KindMap {
				m := map[string]any{}
				for _, kv2 := range vn.obj {
					s := kv2[1].(*node)
					if s.str == nil {
						return nil, fmt.Errorf("%s.%s: want a plain value", key, kv2[0])
					}
					if m[kv2[0].(string)], err = scalarValue(a.Elem, *s.str); err != nil {
						return nil, fmt.Errorf("%s: %w", key, err)
					}
				}
				v = m
				break
			}
			var o map[string]any
			o, err = objectValue(a.Attrs, vn)
			v = o
			if a.Wrap || a.Kind == KindObjects {
				v = []any{o}
			}
		case vn.isList && (a.Kind == KindList || a.Kind == KindObjects):
			var items []any
			for _, it := range vn.list {
				var x any
				if a.Kind == KindList {
					if it.str == nil {
						return nil, fmt.Errorf("%s: want plain values", key)
					}
					x, err = scalarValue(a.Elem, *it.str)
				} else {
					x, err = objectValue(a.Attrs, it)
				}
				if err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
				items = append(items, x)
			}
			v = items
		default:
			err = fmt.Errorf("wrong shape for a %s", a.Kind)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out[a.Name] = v
	}
	return out, nil
}

// scalarValue converts one value, after file:// and secret:// prefixes.
func scalarValue(kind, s string) (any, error) {
	switch {
	case strings.HasPrefix(s, SecretPrefix):
		name := strings.TrimPrefix(s, SecretPrefix)
		if name == "" || strings.ContainsAny(name, "{}$ ") {
			return nil, fmt.Errorf("secret reference %q: want secret://NAME", s)
		}
		return "${secret." + name + "}", nil
	case strings.HasPrefix(s, FilePrefix):
		b, err := os.ReadFile(strings.TrimPrefix(s, FilePrefix))
		if err != nil {
			return nil, err
		}
		s = string(b)
		if kind != KindString {
			s = strings.TrimSpace(s)
		}
	}
	switch kind {
	case KindNumber:
		// Kept as written: a float64 would change ids past 2^53.
		if _, err := strconv.ParseFloat(s, 64); err != nil || !json.Valid([]byte(s)) {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return json.Number(s), nil
	case KindBool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not true or false", s)
		}
		return b, nil
	}
	return Literal(s), nil
}

// Literal escapes "${" so text given on the command line or in a file
// (a shell script's ${HOME}, a template) is kept as written, never read
// as a reference. secret://NAME is the only reference a person writes.
func Literal(s string) string { return strings.ReplaceAll(s, "${", "$${") }

// LiteralDeep applies Literal to every string in a decoded value, such
// as values read back from state to become configuration.
func LiteralDeep(v any) any {
	switch x := v.(type) {
	case string:
		return Literal(x)
	case map[string]any:
		for k, e := range x {
			x[k] = LiteralDeep(e)
		}
	case []any:
		for i, e := range x {
			x[i] = LiteralDeep(e)
		}
	}
	return v
}
