package lint

import (
	"go/ast"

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
		call, ok := n.(*ast.CallExpr)
		if !ok || hasDirective(fn, "toolwrapper") {
			return
		}
		f := calledFunc(pass, call)
		if f == nil || f.Pkg() == nil || f.Name() != "AddTool" || !pkgIs(f.Pkg().Path(), "/go-sdk/mcp", "/mcp") {
			return
		}
		pass.Reportf(call.Pos(), "register tools with the //mcpd:toolwrapper function (tool), which enforces read_only")
	})
	return nil, nil
}
