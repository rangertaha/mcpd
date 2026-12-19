package lint

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Boundary keeps the front ends thin: packages in Clients may not call
// functions or methods of packages in Owners, but go through app. Calls
// that exist today are listed in boundary_allowlist.txt, by file, callee
// and count. The list is written by hand and only ever shrinks: a new
// call fails, and so does an entry that allows more calls than remain
// (lower or delete it). Later, Clients and Owners can change (only the
// daemon calling app) without changing this code.
var Boundary = &analysis.Analyzer{
	Name: "mcpdboundary",
	Doc:  "front ends call app, not store, engine, runtime and the other cores",
	Run:  runBoundary,
}

var (
	// Clients are the packages held to the boundary.
	Clients = []string{"/internal/cli", "/internal/server"}
	// Owners are the packages only app may call into.
	Owners = []string{"/internal/store", "/internal/engine", "/internal/runtime", "/internal/runs",
		"/internal/connect", "/internal/k8scon", "/internal/wincon", "/internal/tfplugin",
		"/internal/installer", "/internal/secrets"}
	// renderOK are methods fine to call on any value, for output.
	renderOK = map[string]bool{"String": true, "Error": true}

	//go:embed boundary_allowlist.txt
	allowlistText string
	// BoundaryAllowlist is the allowlist in use (tests replace it).
	BoundaryAllowlist = allowlistText
)

type allowKey struct{ file, callee string }

func parseAllowlist(text string) (map[allowKey]int, error) {
	out := map[allowKey]int{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		n, err := strconv.Atoi(f[len(f)-1])
		if len(f) != 3 || err != nil || n < 1 {
			return nil, fmt.Errorf("boundary_allowlist.txt line %d: want FILE CALLEE COUNT", i+1)
		}
		out[allowKey{f[0], f[1]}] = n
	}
	return out, nil
}

func runBoundary(pass *analysis.Pass) (any, error) {
	if !pkgIs(pass.Pkg.Path(), Clients...) {
		return nil, nil
	}
	allowed, err := parseAllowlist(BoundaryAllowlist)
	if err != nil {
		return nil, err
	}
	sites := map[allowKey][]token.Pos{}
	dirs := map[string]bool{}
	var first token.Pos
	for _, f := range pass.Files {
		if !isTest(pass, f.Pos()) {
			dirs[path.Dir(relFile(pass, f.Pos()))] = true
			if first == token.NoPos {
				first = f.Pos()
			}
		}
	}
	funcs(pass, func(_ *ast.FuncDecl, n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		f := calledFunc(pass, call)
		if f == nil || f.Pkg() == nil || !pkgIs(f.Pkg().Path(), Owners...) || renderOK[f.Name()] {
			return
		}
		k := allowKey{relFile(pass, call.Pos()), callee(f)}
		sites[k] = append(sites[k], call.Pos())
	})
	for k, ps := range sites {
		if n := allowed[k]; len(ps) > n {
			for _, p := range ps {
				pass.Reportf(p, "direct call to %s from a front end (%d here, %d allowed): add an app operation instead", k.callee, len(ps), n)
			}
		}
	}
	var stale []string
	for k, n := range allowed {
		if dirs[path.Dir(k.file)] && len(sites[k]) < n {
			stale = append(stale, fmt.Sprintf("%s %s allows %d, %d left", k.file, k.callee, n, len(sites[k])))
		}
	}
	sort.Strings(stale)
	for _, s := range stale {
		pass.Reportf(first, "boundary_allowlist.txt is stale: %s (lower or delete the entry)", s)
	}
	return nil, nil
}

// callee names a function as the allowlist does: (*store.Store).GetPlan
// or engine.Parse.
func callee(f *types.Func) string {
	q := func(p *types.Package) string { return p.Name() }
	if sig, ok := f.Type().(*types.Signature); ok && sig.Recv() != nil {
		return "(" + types.TypeString(sig.Recv().Type(), q) + ")." + f.Name()
	}
	return f.Pkg().Name() + "." + f.Name()
}
