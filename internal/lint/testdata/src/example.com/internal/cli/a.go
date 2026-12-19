package cli

import (
	"fmt"
	"os"
)

type globals struct{ stdout, stderr *os.File }

func (g *globals) bad() {
	fmt.Println("x")             // want `fmt.Println writes to stdout`
	fmt.Fprintf(g.stdout, "x")   // want `fmt.Fprintf to stdout`
	fmt.Fprintln(os.Stdout, "x") // want `fmt.Fprintln to stdout`
	fmt.Fprintln(g.stderr, "ok") // stderr is fine
	_ = fmt.Sprintf("ok")        // not a write
}

// render is a renderer.
//
//mcpd:stdout
func (g *globals) render() {
	fmt.Fprintf(g.stdout, "fine here")
}
