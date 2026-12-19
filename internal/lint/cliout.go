package lint

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// CLIOut keeps results on the --json-aware path: in internal/cli, text
// goes to stdout only from functions marked //mcpd:stdout (the
// renderers and g.done / g.human). Anywhere else a direct write would
// print plain text under --json.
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
		call, ok := n.(*ast.CallExpr)
		if !ok || hasDirective(fn, "stdout") {
			return
		}
		f := calledFunc(pass, call)
		if f == nil || f.Pkg() == nil || f.Pkg().Path() != "fmt" {
			return
		}
		switch f.Name() {
		case "Print", "Printf", "Println":
			pass.Reportf(call.Pos(), "fmt.%s writes to stdout: use g.done, g.show, g.table or a //mcpd:stdout renderer", f.Name())
		case "Fprint", "Fprintf", "Fprintln":
			if len(call.Args) > 0 && isStdout(pass, call.Args[0]) {
				pass.Reportf(call.Pos(), "fmt.%s to stdout: use g.done, g.show, g.table or a //mcpd:stdout renderer", f.Name())
			}
		}
	})
	return nil, nil
}

// isStdout reports whether e is os.Stdout or a field named stdout.
func isStdout(pass *analysis.Pass, e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if sel.Sel.Name == "stdout" {
		return true
	}
	if v, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Var); ok && v.Pkg() != nil && v.Pkg().Path() == "os" && v.Name() == "Stdout" {
		return true
	}
	return false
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
