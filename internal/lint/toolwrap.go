package lint

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// ToolWrap keeps every agent tool behind the shared wrapper that
// enforces read_only, metrics and error handling: in internal/server,
// only a function marked //mcpd:toolwrapper may call mcp.AddTool or
// (*mcp.Server).AddTool.
var ToolWrap = &analysis.Analyzer{
	Name: "mcpdtoolwrap",
	Doc:  "internal/server registers tools only through the //mcpd:toolwrapper function",
	Run:  runToolWrap,
}

func runToolWrap(pass *analysis.Pass) (any, error) {
	if !pkgIs(pass.Pkg.Path(), "/internal/server") {
		return nil, nil
	}
	funcs(pass, func(fn *ast.FuncDecl, n ast.Node) {
		id, ok := n.(*ast.Ident)
		if !ok || hasDirective(fn, "toolwrapper") {
			return
		}
		// Any reference counts: a call, an explicit instantiation
		// (AddTool[In, Out]) or a method or function value.
		f, _ := pass.TypesInfo.Uses[id].(*types.Func)
		if f == nil || f.Pkg() == nil || f.Name() != "AddTool" || !pkgIs(f.Pkg().Path(), "/go-sdk/mcp", "/mcp") {
			return
		}
		pass.Reportf(id.Pos(), "register tools with the //mcpd:toolwrapper function (tool), which enforces read_only")
	})
	return nil, nil
}
