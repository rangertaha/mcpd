package engine

import (
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func TestParseValidation(t *testing.T) {
	bad := map[string]string{
		`{"bogus": 1}`:                                 "unknown field",
		`{"resources": {"a": {}}}`:                     "type is required",
		`{"data": {"a": {}}}`:                          "type is required",
		`{"resources": {"bad name": {"type": "x_y"}}}`: "use letters",
		`{"resources": {"a": {"type": "x_y", "config": {"v": "${resource.zz.id}"}}}}`:                                                           "undeclared resource.zz",
		`{"resources": {"a": {"type": "x_y", "config": {"v": "${nope.zz}"}}}}`:                                                                  "unknown kind",
		`{"resources": {"a": {"type": "x_y", "config": {"v": "${secret.a.b}"}}}}`:                                                               "secrets have no attributes",
		`{"resources": {"a": {"type": "x_y", "config": {"v": "${context.only}"}}}}`:                                                             "context.SCOPE.KEY",
		`{"resources": {"a": {"type": "x_y", "depends_on": ["var.x"]}}}`:                                                                        "depends_on",
		`{"resources": {"a": {"type": "x_y", "depends_on": ["resource.q"]}}}`:                                                                   "undeclared",
		`{"resources": {"a": {"type": "x_y", "config": {"v": "${resource.b.id}"}}, "b": {"type": "x_y", "config": {"v": "${resource.a.id}"}}}}`: "cycle among resource.a, resource.b",
		`{"providers": {"p": {"config": {"x": "${resource.a.id}"}}}, "resources": {"a": {"type": "x_y"}}}`:                                      "may only reference",
		`{"providers": {"p": null}}`:           "empty",
		`{"outputs": {"o": "${var.missing}"}}`: "undeclared var.missing",
	}
	for spec, want := range bad {
		if _, err := Parse([]byte(spec)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", spec, err, want)
		}
	}
	s, err := Parse([]byte(`{"variables": {"v": 1}, "outputs": {"a": "${var.v}", "b": {"value": "${var.v}", "sensitive": true}, "c": {"x": 1}}}`))
	if err != nil || !s.Outputs["b"].Sensitive || s.Outputs["a"].Value != "${var.v}" || s.Outputs["c"].Value == nil {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestGraphOrder(t *testing.T) {
	s, err := Parse([]byte(`{"data": {"d": {"type": "x_y"}},
	  "resources": {"a": {"type": "x_y", "config": {"v": "${data.d.id} ${data.d.id}"}}, "b": {"type": "x_y", "depends_on": ["resource.a", "resource.a"]}, "c": {"type": "x_y"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := s.Graph()
	levels, err := g.Order()
	if err != nil {
		t.Fatal(err)
	}
	if len(levels) != 3 || strings.Join(levels[0], ",") != "data.d,resource.c" || levels[2][0] != "resource.b" {
		t.Fatalf("levels %v", levels)
	}
	if d := g.Dependents("data.d"); strings.Join(d, ",") != "resource.a,resource.b" {
		t.Fatalf("dependents %v", d)
	}
	if r := reverse(g.Deps); strings.Join(r["data.d"], ",") != "resource.a" {
		t.Fatalf("reverse %v", r)
	}
}

func TestEvalAndConform(t *testing.T) {
	res := func(r Ref) (cty.Value, error) {
		switch r.String() {
		case "var.n":
			return cty.NumberIntVal(3), nil
		case "var.u":
			return cty.UnknownVal(cty.String), nil
		case "var.null":
			return cty.NullVal(cty.String), nil
		case "var.l":
			return cty.ListVal([]cty.Value{cty.StringVal("x")}), nil
		}
		return cty.StringVal("?"), nil
	}
	v, err := Eval(map[string]any{"a": "${var.n}", "b": "n=${var.n}!", "c": []any{"${var.l}"}, "d": nil, "e": true, "f": 1.5, "g": []string{"x"}, "h": map[string]string{"k": "v"}, "i": []any{}}, res)
	if err != nil {
		t.Fatal(err)
	}
	if !v.GetAttr("a").RawEquals(cty.NumberIntVal(3)) || v.GetAttr("b").AsString() != "n=3!" {
		t.Fatalf("%#v", v)
	}
	if u, _ := Eval("x${var.u}", res); u.IsKnown() {
		t.Fatal("unknown interpolation should be unknown")
	}
	for _, bad := range []any{"${var.null} x", "${var.l} x", "${bogus.x}", struct{}{}} {
		if _, err := Eval(bad, res); err == nil {
			t.Errorf("%v: expected error", bad)
		}
	}
	marked, _ := Eval("a${var.s}", func(Ref) (cty.Value, error) { return cty.StringVal("s").Mark("sensitive"), nil })
	if !marked.IsMarked() {
		t.Fatal("interpolated secret lost its mark")
	}

	ty := cty.Object(map[string]cty.Type{"s": cty.String, "n": cty.Number, "l": cty.List(cty.String), "set": cty.Set(cty.Number), "m": cty.Map(cty.Bool), "dyn": cty.DynamicPseudoType})
	in, _ := Eval(map[string]any{"s": 5, "n": "7", "l": []any{"a"}, "set": []any{1, 2}, "m": map[string]any{"k": true}, "dyn": []any{1, "x"}}, res)
	out, err := Conform(in, ty)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetAttr("s").AsString() != "5" || out.GetAttr("set").LengthInt() != 2 || !out.GetAttr("m").Index(cty.StringVal("k")).True() {
		t.Fatalf("%#v", out)
	}
	empty, _ := Eval(map[string]any{"l": []any{}, "set": []any{}, "m": map[string]any{}}, res)
	if out, err := Conform(empty, ty); err != nil || out.GetAttr("l").LengthInt() != 0 || out.GetAttr("s").IsKnown() && !out.GetAttr("s").IsNull() {
		t.Fatalf("empty: %v", err)
	}
	for _, bad := range []map[string]any{{"zz": 1}, {"n": "abc"}, {"l": "x"}, {"m": "x"}, {"l": []any{map[string]any{}}}, {"m": map[string]any{"k": "notbool"}}} {
		v, _ := Eval(bad, res)
		if _, err := Conform(v, ty); err == nil {
			t.Errorf("%v: expected conform error", bad)
		}
	}
	if _, err := Conform(cty.StringVal("x"), ty); err == nil {
		t.Fatal("string as object")
	}
	if v, _ := Conform(cty.UnknownVal(cty.String), ty); v.IsKnown() {
		t.Fatal("unknown")
	}
}
