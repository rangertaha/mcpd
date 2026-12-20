package lint

import (
	"go/ast"
	"go/types"
	"reflect"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// SpecOwner keeps one owner per data format: plan specs are parsed only
// by internal/engine. The store decodes no JSON at all and may not import
// the engine: it receives what the engine derives (Store.ModulesOf,
// Store.MigrateSpec) instead of reading specs, so no destination type
// (embedded fields, maps, json.RawMessage, an interface) slips past.
// Elsewhere, decoding JSON into a struct shaped like a plan (a field,
// promoted ones included, tagged with a key only plans have) is reported.
var SpecOwner = &analysis.Analyzer{
	Name: "mcpdspecowner",
	Doc:  "plan specs are parsed only by internal/engine; the store never parses them",
	Run:  runSpecOwner,
}

// planOnlyKeys are top-level plan keys no other mcpd document uses.
var planOnlyKeys = map[string]bool{"modules": true, "resources": true, "providers": true, "outputs": true, "prompts": true, "instructions": true}

func runSpecOwner(pass *analysis.Pass) (any, error) {
	if pkgIs(pass.Pkg.Path(), "/internal/engine") {
		return nil, nil
	}
	if pkgIs(pass.Pkg.Path(), "/internal/store") {
		for _, f := range pass.Files {
			if isTest(pass, f.Pos()) {
				continue
			}
			for _, imp := range f.Imports {
				if strings.HasSuffix(strings.Trim(imp.Path.Value, `"`), "/internal/engine") {
					pass.Reportf(imp.Pos(), "the store may not import the engine: take what it derives from specs (Store.ModulesOf)")
				}
			}
		}
	}
	inStore := pkgIs(pass.Pkg.Path(), "/internal/store")
	funcs(pass, func(_ *ast.FuncDecl, n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		f := calledFunc(pass, call)
		if f == nil || f.Pkg() == nil || f.Pkg().Path() != "encoding/json" {
			return
		}
		if inStore {
			switch f.Name() {
			case "Unmarshal", "NewDecoder", "Decode":
				if !isTest(pass, call.Pos()) {
					pass.Reportf(call.Pos(), "the store decodes no JSON (json.%s): plan specs are the engine's; take what it derives (Store.ModulesOf, Store.MigrateSpec)", f.Name())
				}
			}
			return
		}
		var dst ast.Expr
		switch {
		case f.Name() == "Unmarshal" && len(call.Args) == 2:
			dst = call.Args[1]
		case f.Name() == "Decode" && len(call.Args) == 1:
			dst = call.Args[0]
		default:
			return
		}
		if key := planKey(pass.TypesInfo.TypeOf(dst)); key != "" {
			pass.Reportf(call.Pos(), "decodes a plan spec (field %q) outside internal/engine: use engine.Parse or what the engine derives", key)
		}
	})
	return nil, nil
}

// planKey returns a plan-only key that t (or what it points to) has a
// field for, or "".
func planKey(t types.Type) string {
	for {
		p, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = p.Elem()
	}
	if t == nil {
		return ""
	}
	return structKey(t, map[types.Type]bool{})
}

// structKey is planKey for a struct, following embedded structs, whose
// fields encoding/json promotes.
func structKey(t types.Type, seen map[types.Type]bool) string {
	for {
		p, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = p.Elem()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok || seen[t] {
		return ""
	}
	seen[t] = true
	for i := range st.NumFields() {
		name, _, _ := strings.Cut(reflect.StructTag(st.Tag(i)).Get("json"), ",")
		if st.Field(i).Embedded() && name == "" {
			if k := structKey(st.Field(i).Type(), seen); k != "" {
				return k
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(st.Field(i).Name())
		}
		if planOnlyKeys[name] {
			return name
		}
	}
	return ""
}
