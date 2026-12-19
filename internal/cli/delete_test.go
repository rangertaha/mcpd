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
