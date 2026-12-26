package lint

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// CLIOut keeps results on the --json-aware path: in internal/cli, text
// goes to stdout only from functions marked //mcpd:stdout (the
// renderers and g.done / g.human). Anywhere else a direct write would
// print plain text under --json. The rule matches every reference to
// os.Stdout or a stdout field, so writers, encoders and method values
// built from them are caught too.
var CLIOut = &analysis.Analyzer{
	Name: "mcpdcliout",
	Doc:  "internal/cli writes to stdout only from functions marked //mcpd:stdout",
	Run:  runCLIOut,
}

func runCLIOut(pass *analysis.Pass) (any, error) {
	if !pkgIs(pass.Pkg.Path(), "/internal/cli") {
		return nil, nil
	}
	funcs(pass, func(fn *ast.FuncDecl, n ast.Node) {
		if hasDirective(fn, "stdout") {
			return
		}
		switch x := n.(type) {
		case *ast.CallExpr: // fmt.Print* write to stdout without naming it
			if f := calledFunc(pass, x); f != nil && f.Pkg() != nil && f.Pkg().Path() == "fmt" {
				switch f.Name() {
				case "Print", "Printf", "Println":
					pass.Reportf(x.Pos(), "fmt.%s writes to stdout: use g.done, g.show, g.table or a //mcpd:stdout renderer", f.Name())
				}
			}
		case *ast.Ident: // any other way of reaching stdout names it
			if isStdoutVar(pass.TypesInfo.Uses[x]) {
				pass.Reportf(x.Pos(), "stdout outside a //mcpd:stdout function: use g.done, g.show, g.table or a //mcpd:stdout renderer")
			}
		case *ast.SelectorExpr: // the CLI framework's command writer is stdout
			if isCommandWriter(pass, x) {
				pass.Reportf(x.Sel.Pos(), "stdout outside a //mcpd:stdout function: use g.done, g.show, g.table or a //mcpd:stdout renderer")
			}
		}
	})
	return nil, nil
}

// isStdoutVar reports whether obj is os.Stdout or a struct field named
// stdout: every write to stdout, however wrapped, starts from one.
func isStdoutVar(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	if !ok || v.Pkg() == nil {
		return false
	}
	return (v.Pkg().Path() == "os" && v.Name() == "Stdout") || (v.IsField() && v.Name() == "stdout")
}

// calledFunc is the function or method a call calls, if static.
func calledFunc(pass *analysis.Pass, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		id = fn
	case *ast.SelectorExpr:
		id = fn.Sel
	case *ast.IndexExpr: // generic instantiation: F[T](...)
		switch x := fn.X.(type) {
		case *ast.Ident:
			id = x
		case *ast.SelectorExpr:
			id = x.Sel
		}
	}
	if id == nil {
		return nil
	}
	f, _ := pass.TypesInfo.Uses[id].(*types.Func)
	return f
}

// isCommandWriter reports whether sel is the Writer field of a urfave/cli
// Command (cmd.Writer, cmd.Root().Writer), which mcpd sets to stdout.
func isCommandWriter(pass *analysis.Pass, sel *ast.SelectorExpr) bool {
	if sel.Sel.Name != "Writer" {
		return false
	}
	s, ok := pass.TypesInfo.Selections[sel]
	if !ok || s.Kind() != types.FieldVal {
		return false
	}
	t := s.Recv()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Name() != "Command" || n.Obj().Pkg() == nil {
		return false
	}
	return pkgIs(n.Obj().Pkg().Path(), "/urfave/cli/v3", "/urfave/cli/v2", "/urfave/cli")
}
