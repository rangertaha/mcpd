package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"example.com/urfave/cli/v3"
)

var pkgOut = os.Stdout // want `stdout outside a //mcpd:stdout function`

var _ = pkgOut

type globals struct{ stdout, stderr *os.File }

func (g *globals) bad() {
	fmt.Println("x")             // want `fmt.Println writes to stdout`
	fmt.Fprintf(g.stdout, "x")   // want `stdout outside a //mcpd:stdout function`
	fmt.Fprintln(os.Stdout, "x") // want `stdout outside a //mcpd:stdout function`
	fmt.Fprintln(g.stderr, "ok") // stderr is fine
	_ = fmt.Sprintf("ok")        // not a write
}

func (g *globals) bypasses() {
	w := g.stdout                   // want `stdout outside a //mcpd:stdout function`
	fmt.Fprintln(w, "x")            //
	g.stdout.WriteString("x")       // want `stdout outside a //mcpd:stdout function`
	io.WriteString(os.Stdout, "x")  // want `stdout outside a //mcpd:stdout function`
	_ = json.NewEncoder(g.stdout)   // want `stdout outside a //mcpd:stdout function`
	os.Stdout.Write([]byte("x"))    // want `stdout outside a //mcpd:stdout function`
	_ = &globals{stdout: os.Stdout} // want `stdout outside a //mcpd:stdout function` `stdout outside a //mcpd:stdout function`
}

func (g *globals) commandWriters(cmd *cli.Command) {
	fmt.Fprintln(cmd.Writer, "x")        // want `stdout outside a //mcpd:stdout function`
	fmt.Fprintln(cmd.Root().Writer, "x") // want `stdout outside a //mcpd:stdout function`
	w := cmd.Writer                      // want `stdout outside a //mcpd:stdout function`
	_ = w
	fmt.Fprintln(cmd.ErrWriter, "ok") // stderr is fine
}

// render is a renderer.
//
//mcpd:stdout
func (g *globals) render() {
	fmt.Fprintf(g.stdout, "fine here")
	_ = json.NewEncoder(g.stdout)
}
