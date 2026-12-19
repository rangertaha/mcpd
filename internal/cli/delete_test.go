package cli

import (
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/catalog"
)

// A type with a name attribute takes --name on delete, as its usage says.
func TestDeleteTakesName(t *testing.T) {
	typ := &catalog.Type{Name: "x_bucket", Short: "bucket", IsResource: true, Resource: []*catalog.Attr{
		{Name: "name", Flag: "name", Kind: catalog.KindString, Required: true},
	}}
	g := &globals{}
	tc := g.typeCmd(nil, &catalog.Provider{Name: "x"}, typ)
	for _, verb := range []string{catalog.VerbDelete, catalog.VerbUpdate} {
		var found *cli.Command
		for _, c := range tc.Commands {
			if c.Name == verb {
				found = c
			}
		}
		if found == nil {
			t.Fatalf("no %s command", verb)
		}
		ok := false
		for _, f := range found.Flags {
			for _, n := range f.Names() {
				ok = ok || n == "name"
			}
		}
		if !ok {
			t.Errorf("%s has no --name flag", verb)
		}
	}
}

func TestRawScalar(t *testing.T) {
	for v, want := range map[any]string{nil: "", true: "true", "2026-01-02T03:04:05Z": "2026-01-02T03:04:05Z", int64(3): "3", "a b": "a b"} {
		if got := rawScalar(v); got != want {
			t.Errorf("%v: %q, want %q", v, got, want)
		}
	}
}

// pick never panics on any path.
func FuzzPick(f *testing.F) {
	v := map[string]any{"a": map[string]any{"b": []any{map[string]any{"c": 1}}}, "l": []any{1, 2}}
	for _, s := range []string{"a.b[0].c", "l[1]", "l[-1]", "a.b[", "[0]", "a..b", "l[99999999999999999999]", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		pick(v, path)
	})
}

// A negative index is an error, not the whole list.
func TestPickNegativeIndex(t *testing.T) {
	v := map[string]any{"tags": []any{"a", "b"}}
	if got, ok := pick(v, "tags[-1]"); ok {
		t.Fatalf("tags[-1] gave %v", got)
	}
	if got, ok := pick(v, "tags[1]"); !ok || got != "b" {
		t.Fatalf("tags[1] gave %v %v", got, ok)
	}
}
