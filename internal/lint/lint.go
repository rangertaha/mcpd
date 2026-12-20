// Package lint holds mcpd's own static checks: rules learned from bugs
// that came back, run by `make lint` next to staticcheck.
package lint

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Analyzers are the checks mcpdlint runs.
var Analyzers = []*analysis.Analyzer{CLIOut, ToolWrap, InsecureTLS, Boundary, SpecOwner}

// pkgIs reports whether path is, or ends with, one of the suffixes
// (/internal/cli matches github.com/rangertaha/mcpd/internal/cli).
func pkgIs(path string, suffixes ...string) bool {
	for _, s := range suffixes {
		if path == strings.TrimPrefix(s, "/") || strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

// isTest reports whether the file at pos is a test file.
func isTest(pass *analysis.Pass, pos token.Pos) bool {
	return strings.HasSuffix(pass.Fset.Position(pos).Filename, "_test.go")
}

// hasDirective reports whether a function's doc comment carries
// //mcpd:NAME.
func hasDirective(fn *ast.FuncDecl, name string) bool {
	if fn == nil || fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if strings.TrimSpace(c.Text) == "//mcpd:"+name {
			return true
		}
	}
	return false
}

// funcs calls visit for each node of each non-test file, with the
// function declaration it is in (nil at top level).
func funcs(pass *analysis.Pass, visit func(fn *ast.FuncDecl, n ast.Node)) {
	for _, f := range pass.Files {
		if isTest(pass, f.Pos()) {
			continue
		}
		for _, d := range f.Decls {
			fn, _ := d.(*ast.FuncDecl)
			ast.Inspect(d, func(n ast.Node) bool {
				if n != nil {
					visit(fn, n)
				}
				return true
			})
		}
	}
}

// relFile is a file's path from its module root's internal/ directory
// on (internal/cli/plan.go), the form the boundary allowlist uses.
func relFile(pass *analysis.Pass, pos token.Pos) string {
	name := filepath.ToSlash(pass.Fset.Position(pos).Filename)
	if i := strings.LastIndex(name, "/internal/"); i >= 0 {
		return name[i+1:]
	}
	return filepath.Base(name)
}
