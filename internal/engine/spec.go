// Package engine executes plans: DAGs of Terraform resources and data
// sources. MCP servers take part through the built-in "mcp" provider
// (resource mcp_call, data sources mcp_read and mcp_tools). One request applies a whole plan; the
// engine orders nodes by their references, runs independent nodes in
// parallel and records each node as its own transaction.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strings"
)

// Spec is a plan document.
//
//	{
//	  "variables": {"dir": "/tmp/site"},
//	  "providers": {"local": {"plugin": "local", "config": {}}},
//	  "data":      {"me":   {"type": "http", "config": {"url": "https://..."}}},
//	  "resources": {"page": {"type": "local_file", "config": {"filename": "${var.dir}/index.html", "content": "..."}}},
//	  "resources": {"notify": {"type": "mcp_call", "config": {"server": "slack", "tool": "post", "arguments": {"text": "${resource.page.id}"}}}},
//	  "outputs":   {"path": "${resource.page.filename}"}
//	}
type Spec struct {
	Description string `json:"description,omitempty"`
	// Instructions tell agents what the plan is for and how to use it,
	// alone or as a module. Shown by plan_search and plan_get.
	Instructions string `json:"instructions,omitempty"`
	// Inputs are the plan's typed parameters. Variables is the short
	// form: name -> default value, any type.
	Inputs    map[string]*Input  `json:"inputs,omitempty"`
	Variables map[string]any     `json:"variables,omitempty"`
	Context   []ContextUse       `json:"context,omitempty"`
	Prompts   map[string]*Prompt `json:"prompts,omitempty"`
	Modules   map[string]*Module `json:"modules,omitempty"`

	expanded  bool                 // nodes and providers may have MODULE/ prefixes
	Providers map[string]*Provider `json:"providers,omitempty"`
	Data      map[string]*Node     `json:"data,omitempty"`
	Resources map[string]*Node     `json:"resources,omitempty"`
	Outputs   map[string]Output    `json:"outputs,omitempty"`
}

// Provider configures a Terraform provider for one plan. Without an
// entry, a resource's provider is the installed plugin named by the
// type's prefix, configured as the plugin's stored config says.
type Provider struct {
	Plugin string `json:"plugin,omitempty"` // local plugin name; defaults to the map key
	// Source is a Terraform provider address (hashicorp/aws or
	// HOSTNAME/NAMESPACE/TYPE). When set, mcpd installs the provider from
	// the registry on first use and locks its version for this plan, as
	// terraform init does.
	Source  string         `json:"source,omitempty"`
	Version string         `json:"version,omitempty"` // constraint: "~> 6.0", ">= 5.1, < 7", "6.2.0"
	Config  map[string]any `json:"config,omitempty"`  // overrides the plugin's stored config
}

// Node is a resource or data source.
type Node struct {
	Type      string         `json:"type"`
	Provider  string         `json:"provider,omitempty"` // key in Providers or a plugin name
	Config    map[string]any `json:"config,omitempty"`
	DependsOn []string       `json:"depends_on,omitempty"`
	Lifecycle *Lifecycle     `json:"lifecycle,omitempty"`
}

// Lifecycle changes how a resource is changed, as in Terraform.
type Lifecycle struct {
	// PreventDestroy refuses any run that would delete or replace the
	// resource. The protection is kept with the resource's state, so it
	// holds even if the resource leaves the plan.
	PreventDestroy bool `json:"prevent_destroy,omitempty"`
	// IgnoreChanges lists attributes (name, or name.key for maps and
	// objects) whose differences from state are ignored; "all" ignores
	// every attribute after create.
	IgnoreChanges []string `json:"ignore_changes,omitempty"`
	// CreateBeforeDestroy creates the replacement before deleting the old
	// object.
	CreateBeforeDestroy bool `json:"create_before_destroy,omitempty"`
	// ReplaceTriggeredBy replaces this resource whenever one of these
	// resources (resource.NAME, or resource.NAME.attr) changes.
	ReplaceTriggeredBy []string `json:"replace_triggered_by,omitempty"`
}

func (n *Node) lifecycle() Lifecycle {
	if n == nil || n.Lifecycle == nil {
		return Lifecycle{}
	}
	return *n.Lifecycle
}

// Output is a value the plan reports after apply. It is either a bare
// expression or {"value": ..., "sensitive": true}.
type Output struct {
	Value       any    `json:"value"`
	Sensitive   bool   `json:"sensitive,omitempty"`
	Description string `json:"description,omitempty"`
	Type        string `json:"type,omitempty"` // checked after apply, as for inputs
}

// UnmarshalJSON accepts a bare value or an object with "value".
func (o *Output) UnmarshalJSON(b []byte) error {
	var full struct {
		Value       *json.RawMessage `json:"value"`
		Sensitive   bool             `json:"sensitive"`
		Description string           `json:"description"`
		Type        string           `json:"type"`
	}
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		if err := json.Unmarshal(b, &full); err == nil && full.Value != nil {
			o.Sensitive, o.Description, o.Type = full.Sensitive, full.Description, full.Type
			return json.Unmarshal(*full.Value, &o.Value)
		}
	}
	return json.Unmarshal(b, &o.Value)
}

var (
	nameRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	pathNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(/[A-Za-z_][A-Za-z0-9_-]*)*$`)
)

// ErrTrailing refuses a plan document with anything but whitespace after
// its one JSON object.
var ErrTrailing = errors.New("plan spec: data after the plan: give exactly one JSON object")

// ModulesOf returns the plans spec uses as modules, as Parse reads it:
// the store records them (Store.ModulesOf) without parsing specs itself.
func ModulesOf(spec string) ([]string, error) {
	s, err := Parse([]byte(spec))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(s.Modules))
	for _, m := range s.Modules {
		if m != nil {
			out = append(out, m.Plan)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ErrDuplicateKey refuses a plan document that gives one key twice in an
// object: decoders disagree on what that means (encoding/json merges
// objects), so it is never accepted.
var ErrDuplicateKey = errors.New("plan spec: a key is given twice")

// noDuplicateKeys refuses raw if any object in it repeats a key. An
// object decoded into a struct also refuses keys that differ only in
// case, since encoding/json matches field names case-insensitively and
// would merge them; a map keeps its keys as written.
func noDuplicateKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		obj  bool
		fold bool // keys compared case-insensitively (a struct)
		keys map[string]bool
		key  bool         // the next token in this object is a key
		typ  reflect.Type // what this object or array decodes into; nil: untyped
		next reflect.Type // what the next value decodes into
	}
	var stack []*frame
	root := reflect.TypeOf(Spec{})
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return nil // Decode reports malformed documents
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.obj && top.key {
			if k, ok := tok.(string); ok {
				seen := k
				if top.fold {
					seen = strings.ToLower(k)
				}
				if top.keys[seen] {
					return fmt.Errorf("%w: %q", ErrDuplicateKey, k)
				}
				top.keys[seen] = true
				top.key = false
				top.next = childType(top.typ, k)
				continue
			}
		}
		next := root
		if top != nil {
			next = top.next
		}
		switch tok {
		case json.Delim('{'):
			t := decodedType(next)
			stack = append(stack, &frame{obj: true, fold: t != nil && t.Kind() == reflect.Struct, keys: map[string]bool{}, key: true, typ: t})
			continue
		case json.Delim('['):
			t := decodedType(next)
			f := &frame{typ: t}
			if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
				f.next = t.Elem()
			}
			stack = append(stack, f)
			continue
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
		// A value ended: the next token of an enclosing object is a key.
		if len(stack) > 0 && stack[len(stack)-1].obj {
			stack[len(stack)-1].key = true
		}
	}
}

var unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// decodedType is the type encoding/json decodes a value into for t:
// pointers followed; nil for untyped values and types that decode
// themselves.
func decodedType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() == reflect.Interface || reflect.PointerTo(t).Implements(unmarshalerType) {
		return nil
	}
	return t
}

// childType is the type of key k's value in an object decoded into t:
// a map's element, or the struct field encoding/json matches k to
// (case-insensitively, promoted fields included); nil if unknown.
func childType(t reflect.Type, k string) reflect.Type {
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Map:
		return t.Elem()
	case reflect.Struct:
		for _, f := range reflect.VisibleFields(t) {
			if !f.IsExported() || f.Anonymous {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			if strings.EqualFold(name, k) {
				return f.Type
			}
		}
	}
	return nil
}

// ErrUnmigratable marks a stored spec the migration can't rewrite
// without changing its meaning: the old parser could not read it either,
// or its canonical form would not parse back to the same plan.
var ErrUnmigratable = errors.New("stored plan spec can't be rewritten without changing its meaning")

// decodeLegacy decodes raw the way mcpd did before parsing became
// strict: the FIRST JSON value only (anything after it ignored), unknown
// fields refused, duplicate keys resolved by encoding/json itself
// (case-insensitive field matching, later keys win, objects decoded into
// the same map merge).
func decodeLegacy(raw []byte) (*Spec, error) {
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("plan spec: %w", err)
	}
	return &s, nil
}

// MigrateSpec returns a stored spec as the strict parser accepts it,
// with the meaning the old parser gave it. A spec Parse reads is
// returned as is (changed false). Otherwise the old decoder's result is
// written out canonically, and kept only if Parse reads that back to
// exactly what the old parser ran; else ErrUnmigratable.
func MigrateSpec(raw string) (string, bool, error) {
	if _, err := Parse([]byte(raw)); err == nil {
		return raw, false, nil
	}
	ran, err := decodeLegacy([]byte(raw))
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrUnmigratable, err)
	}
	canon, err := canonical(ran)
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrUnmigratable, err)
	}
	if err := ran.normalize(); err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrUnmigratable, err)
	}
	if err := ran.Validate(); err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrUnmigratable, err)
	}
	got, err := Parse([]byte(canon))
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrUnmigratable, err)
	}
	if !samePlan(got, ran) {
		return "", false, fmt.Errorf("%w: its canonical form reads differently", ErrUnmigratable)
	}
	return canon, true, nil
}

// canonical writes s as JSON: fields in declaration order, map keys
// sorted, empty fields left out, no HTML escaping.
func canonical(s *Spec) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// samePlan reports whether two parsed plans mean the same: equal
// canonical forms, so an empty map and none are alike.
func samePlan(a, b *Spec) bool {
	ca, err := canonical(a)
	if err != nil {
		return false
	}
	cb, err := canonical(b)
	return err == nil && ca == cb && a.expanded == b.expanded
}

// Parse decodes and validates a plan document.
func Parse(raw []byte) (*Spec, error) {
	if err := noDuplicateKeys(raw); err != nil {
		return nil, err
	}
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("plan spec: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrTrailing
	}
	if err := s.normalize(); err != nil {
		return nil, err
	}
	return &s, s.Validate()
}

// Validate checks names, required fields and references, and that the
// dependency graph has no cycles.
func (s *Spec) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	for kind, names := range map[string][]string{"input": keys(s.Inputs), "module": keys(s.Modules), "prompt": keys(s.Prompts), "provider": keys(s.Providers),
		"data": keys(s.Data), "resource": keys(s.Resources), "output": keys(s.Outputs)} {
		for _, n := range names {
			ok := nameRE.MatchString(n)
			if !ok && s.expanded && (kind == "resource" || kind == "data" || kind == "provider") {
				ok = pathNameRE.MatchString(n)
			}
			if !ok {
				add("%s name %q: use letters, digits, _ and -", kind, n)
			}
		}
	}
	for n, d := range s.Data {
		if d == nil || d.Type == "" {
			add("data.%s: type is required", n)
		}
	}
	for n, r := range s.Resources {
		if r == nil || r.Type == "" {
			add("resource.%s: type is required", n)
		}
	}
	for n, p := range s.Providers {
		if p == nil {
			add("provider %s: empty", n)
			continue
		}
		for _, e := range badRefs(p.Config) {
			add("provider %s: %v", n, e)
		}
		for _, r := range refsIn(p.Config) {
			if r.Kind != "var" && r.Kind != "secret" && r.Kind != "context" {
				add("provider %s: config may only reference var, secret and context, not %s", n, r)
			} else if err := s.checkRef(r); err != nil {
				add("provider %s: %v", n, err)
			}
		}
	}
	for n, in := range s.Inputs {
		if err := in.check(); err != nil {
			add("input %s: %v", n, err)
		}
	}
	for n, m := range s.Modules {
		if m == nil || m.Plan == "" {
			add("module %s: plan is required", n)
			continue
		}
		for k, v := range m.Inputs {
			for _, e := range badRefs(v) {
				add("module %s input %s: %v", n, k, e)
			}
			for _, r := range refsIn(v) {
				if err := s.checkRef(r); err != nil {
					add("module %s input %s: %v", n, k, err)
				}
			}
		}
	}
	for n, o := range s.Outputs {
		for _, e := range badRefs(o.Value) {
			add("output %s: %v", n, e)
		}
		if o.Type != "" {
			if _, err := ParseType(o.Type); err != nil {
				add("output %s: %v", n, err)
			}
		}
	}
	for i, c := range s.Context {
		if c.Scope == "" || c.Key == "" {
			add("context[%d]: scope and key are required", i)
		}
	}
	for n, p := range s.Prompts {
		if p == nil || p.Template == "" {
			add("prompt %s: template is required", n)
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("plan spec: %s", strings.Join(errs, "; "))
	}
	g, err := s.Graph()
	if err != nil {
		return err
	}
	if _, err := g.Order(); err != nil {
		return err
	}
	for name, o := range s.Outputs {
		for _, r := range refsIn(o.Value) {
			if err := s.checkRef(r); err != nil {
				return fmt.Errorf("output %s: %w", name, err)
			}
		}
	}
	return nil
}

func (s *Spec) checkRef(r Ref) error {
	var ok bool
	switch r.Kind {
	case "var":
		_, ok = s.Inputs[r.Name]
	case "secret", "context":
		return nil
	case "module":
		_, ok = s.Modules[r.Name]
	case "resource":
		_, ok = s.Resources[r.Name]
	case "data":
		_, ok = s.Data[r.Name]
	}
	if !ok {
		return fmt.Errorf("reference to undeclared %s", r)
	}
	return nil
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
