// Package provkit has what mcpd's in-process providers share: reading and
// building cty values, and rules for local paths.
package provkit

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Attr is an attribute; use is required, optional, sensitive, computed or
// optional+computed.
func Attr(t cty.Type, use, desc string) *tfplugin.Attribute {
	a := &tfplugin.Attribute{Type: t, TypeName: t.FriendlyName(), Description: desc}
	switch use {
	case "required":
		a.Required = true
	case "optional":
		a.Optional = true
	case "sensitive":
		a.Optional, a.Sensitive = true, true
	case "computed":
		a.Computed = true
	case "optional+computed":
		a.Optional, a.Computed = true, true
	}
	return a
}

// Str is string attribute n of v, or "" when null or unknown.
func Str(v cty.Value, n string) string {
	a := v.GetAttr(n)
	if a.IsNull() || !a.IsKnown() {
		return ""
	}
	return a.AsString()
}

// IsTrue reports whether bool attribute n of v is set and true.
func IsTrue(v cty.Value, n string) bool {
	a := v.GetAttr(n)
	return !a.IsNull() && a.IsKnown() && a.True()
}

// Strs is list attribute n of v, without nulls.
func Strs(v cty.Value, n string) []string {
	a := v.GetAttr(n)
	if a.IsNull() || !a.IsWhollyKnown() {
		return nil
	}
	var out []string
	for _, e := range a.AsValueSlice() {
		if !e.IsNull() {
			out = append(out, e.AsString())
		}
	}
	return out
}

// Number is attribute n of v, a whole number of at least 1, or def.
func Number(v cty.Value, n string, def int64) (int64, error) {
	a := v.GetAttr(n)
	if a.IsNull() || !a.IsKnown() {
		return def, nil
	}
	i, acc := a.AsBigFloat().Int64()
	if acc != 0 || i < 1 {
		return 0, fmt.Errorf("%s: want a whole number of at least 1", n)
	}
	return i, nil
}

// Set returns object v with vals replaced.
func Set(v cty.Value, vals map[string]cty.Value) cty.Value {
	m := v.AsValueMap()
	for k, x := range vals {
		m[k] = x
	}
	return cty.ObjectVal(m)
}

// OrNull is s, or null when empty.
func OrNull(s string) cty.Value {
	if s == "" {
		return cty.NullVal(cty.String)
	}
	return cty.StringVal(s)
}

// ListOf is a list of t, which may be empty.
func ListOf(t cty.Type, vals []cty.Value) cty.Value {
	if len(vals) == 0 {
		return cty.ListValEmpty(t)
	}
	return cty.ListVal(vals)
}

// Outside refuses a directory that holds, or is in, one of mcpd's own:
// file_content could read its secret key and database back.
func Outside(dir string, protected []string) error {
	dir = Resolved(dir)
	for _, p := range protected {
		p = Resolved(p)
		if Within(dir, p) || Within(p, dir) {
			return fmt.Errorf("directory %s overlaps mcpd's own directory %s; choose another, or leave it out for the default", dir, p)
		}
	}
	return nil
}

// Within reports whether p is dir or below it. Both must be clean.
func Within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Resolved follows symlinks in the part of p that exists.
func Resolved(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if parent := filepath.Dir(p); parent != p {
		return filepath.Join(Resolved(parent), filepath.Base(p))
	}
	return p
}

// CheckName accepts a relative slash-separated name that means the same
// thing in a directory and in a bucket.
func CheckName(name string) error {
	if name == "" || path.Clean("/"+name) != "/"+name {
		return fmt.Errorf("name %q: want a relative path without empty, . or .. parts", name)
	}
	for _, r := range name {
		if r < 32 || r == 127 || r == '\\' || r == '\uFFFD' {
			return fmt.Errorf("name %q has a character that can't be used in a file name", name)
		}
	}
	return nil
}
