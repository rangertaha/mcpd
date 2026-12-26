package lint

import (
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// InsecureTLS refuses InsecureSkipVerify: true unless the line, or the
// line above, says //mcpd:pinned (the certificate is then checked
// against a pin by the code around it).
var InsecureTLS = &analysis.Analyzer{
	Name: "mcpdinsecuretls",
	Doc:  "InsecureSkipVerify only where a pin check replaces verification, marked mcpd:pinned",
	Run:  runInsecureTLS,
}

func runInsecureTLS(pass *analysis.Pass) (any, error) {
	for _, f := range pass.Files {
		if isTest(pass, f.Pos()) {
			continue
		}
		pinned := map[int]bool{} // lines with or just below an mcpd:pinned comment
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.Contains(c.Text, "mcpd:pinned") {
					l := pass.Fset.Position(c.Pos()).Line
					pinned[l], pinned[l+1] = true, true
				}
			}
		}
		check := func(pos token.Pos, val ast.Expr) {
			if id, ok := val.(*ast.Ident); ok && id.Name == "false" {
				return
			}
			if !pinned[pass.Fset.Position(pos).Line] {
				pass.Reportf(pos, "InsecureSkipVerify without a pin check: mark the line mcpd:pinned only if a pin replaces verification")
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := x.Key.(*ast.Ident); ok && k.Name == "InsecureSkipVerify" {
					check(x.Pos(), x.Value)
				}
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					if s, ok := l.(*ast.SelectorExpr); ok && s.Sel.Name == "InsecureSkipVerify" && i < len(x.Rhs) {
						check(x.Pos(), x.Rhs[i])
					}
				}
			}
			return true
		})
	}
	return nil, nil
}
