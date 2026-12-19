package tfplugin

import (
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func testBlock() *Block {
	return &Block{
		Attributes: map[string]*Attribute{
			"id":     {Type: cty.String, Computed: true},
			"name":   {Type: cty.String, Required: true},
			"secret": {Type: cty.String, Optional: true, Sensitive: true},
			"count":  {Type: cty.Number, Optional: true},
			"tags":   {Type: cty.Map(cty.String), Optional: true},
			"nested": {Nested: &Object{Nesting: NestingList, Attributes: map[string]*Attribute{"x": {Type: cty.Bool, Optional: true}}}},
		},
		BlockTypes: map[string]*NestedBlock{
			"rule":   {Nesting: NestingList, Block: &Block{Attributes: map[string]*Attribute{"port": {Type: cty.Number, Required: true}, "uid": {Type: cty.String, Computed: true}}}},
			"labels": {Nesting: NestingSet, Block: &Block{Attributes: map[string]*Attribute{"k": {Type: cty.String, Optional: true}}}},
			"envs":   {Nesting: NestingMap, Block: &Block{Attributes: map[string]*Attribute{"v": {Type: cty.String, Optional: true}, "c": {Type: cty.String, Computed: true}}}},
			"one":    {Nesting: NestingSingle, Block: &Block{Attributes: map[string]*Attribute{"a": {Type: cty.String, Optional: true}}}},
		},
	}
}

func TestValueFromJSONNormalizes(t *testing.T) {
	b := testBlock()
	v, err := ValueFromJSON(b, []byte(`{"name":"n"}`))
	if err != nil {
		t.Fatal(err)
	}
	if v.GetAttr("rule").IsNull() || v.GetAttr("rule").LengthInt() != 0 || v.GetAttr("labels").IsNull() || v.GetAttr("envs").IsNull() {
		t.Fatal("collection blocks should be empty, not null")
	}
	if !v.GetAttr("one").IsNull() || !v.GetAttr("id").IsNull() {
		t.Fatal("single block and unset attributes should be null")
	}
	if _, err := ValueFromJSON(b, []byte(`{"bogus":1}`)); err == nil {
		t.Fatal("unknown attribute accepted")
	}
	if v, err := ValueFromJSON(b, nil); err != nil || v.GetAttr("name").IsKnown() && !v.GetAttr("name").IsNull() {
		t.Fatalf("empty: %v", err)
	}
	if _, err := ValueFromGo(b, map[string]any{"name": func() {}}); err == nil {
		t.Fatal("unmarshalable input accepted")
	}
	nb := (*Block)(nil)
	if !nb.ImpliedType().Equals(cty.EmptyObject) {
		t.Fatal("nil block type")
	}
}

func TestProposedNewKeepsComputed(t *testing.T) {
	b := testBlock()
	prior, _ := ValueFromJSON(b, []byte(`{"id":"1","name":"a","rule":[{"port":1,"uid":"u1"}],"envs":{"e":{"v":"x","c":"c1"}},"one":{"a":"z"}}`))
	cfg, _ := ValueFromJSON(b, []byte(`{"name":"b","rule":[{"port":2}],"envs":{"e":{"v":"y"},"f":{"v":"w"}},"one":{"a":"q"}}`))
	p := ProposedNew(b, prior, cfg)
	if p.GetAttr("id").AsString() != "1" || p.GetAttr("name").AsString() != "b" {
		t.Fatalf("attrs: %#v", p)
	}
	if p.GetAttr("rule").Index(cty.NumberIntVal(0)).GetAttr("uid").AsString() != "u1" {
		t.Fatal("nested computed lost")
	}
	if p.GetAttr("envs").Index(cty.StringVal("e")).GetAttr("c").AsString() != "c1" {
		t.Fatal("map block computed lost")
	}
	null := cty.NullVal(b.ImpliedType())
	if !ProposedNew(b, prior, null).IsNull() {
		t.Fatal("null config should propose null")
	}
	if !ProposedNew(b, null, cfg).RawEquals(cfg) {
		t.Fatal("create should propose config")
	}
}

func TestDescribeAndGetAttr(t *testing.T) {
	b := testBlock()
	v, _ := ValueFromJSON(b, []byte(`{"name":"n","secret":"s","count":2.5,"tags":{"a":"b"},"nested":[{"x":true}],"rule":[{"port":80}],"labels":[{"k":"l"}],"envs":{"e":{"v":"x"}},"one":{"a":"z"}}`))
	m := v.AsValueMap()
	m["id"] = cty.UnknownVal(cty.String)
	v = cty.ObjectVal(m)
	d := Describe(b, v).(map[string]any)
	if d["secret"] != Sensitive || d["id"] != Unknown || d["name"] != "n" || d["count"] != 2.5 {
		t.Fatalf("describe %v", d)
	}
	if d["rule"].([]any)[0].(map[string]any)["port"] != int64(80) || d["one"].(map[string]any)["a"] != "z" {
		t.Fatalf("describe blocks %v", d)
	}
	if d["envs"].(map[string]any)["e"].(map[string]any)["v"] != "x" || d["nested"].([]any)[0].(map[string]any)["x"] != true {
		t.Fatalf("describe nested %v", d)
	}
	if Describe(b, cty.NullVal(b.ImpliedType())) != nil || Describe(b, cty.UnknownVal(b.ImpliedType())) != Unknown {
		t.Fatal("null/unknown")
	}
	if Describe(nil, cty.StringVal("x")) != "x" {
		t.Fatal("plain")
	}

	for path, want := range map[string]cty.Value{"name": cty.StringVal("n"), "tags.a": cty.StringVal("b"), "rule.0.port": cty.NumberIntVal(80)} {
		got, err := GetAttr(v, splitDots(path))
		if err != nil || !got.RawEquals(want) {
			t.Errorf("%s: %#v %v", path, got, err)
		}
	}
	if got, err := GetAttr(v, []string{"id", "x"}); err != nil || got.IsKnown() {
		t.Fatalf("unknown path: %v", err)
	}
	for _, bad := range []string{"nope", "tags.zz", "rule.x", "rule.9", "name.x", "one.a.b", "secret_none"} {
		if _, err := GetAttr(v, splitDots(bad)); err == nil {
			t.Errorf("%s: expected error", bad)
		}
	}
	nullOne := cty.ObjectVal(map[string]cty.Value{"a": cty.NullVal(cty.Object(map[string]cty.Type{"b": cty.String}))})
	if _, err := GetAttr(nullOne, []string{"a", "b"}); err == nil {
		t.Fatal("null traversal")
	}
}

func splitDots(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '.' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	return append(out, cur)
}

func TestDiagnostics(t *testing.T) {
	ds := Diagnostics{{Summary: "careful"}, {Error: true, Summary: "bad", Detail: "why", Path: []string{"a", "0"}}}
	if ds.Err() == nil || ds.Err().Error() != "Error: bad (at a.0): why" {
		t.Fatalf("err %v", ds.Err())
	}
	if ds.String() != "Warning: careful\nError: bad (at a.0): why" {
		t.Fatalf("string %q", ds.String())
	}
	if (Diagnostics{{Summary: "w"}}).Err() != nil {
		t.Fatal("warnings are not errors")
	}
	if NestingMap.String() != "map" {
		t.Fatal("nesting string")
	}
}

func TestProposedNewSetsListsNested(t *testing.T) {
	b := &Block{
		Attributes: map[string]*Attribute{
			"oc":  {Type: cty.String, Optional: true, Computed: true},
			"obj": {Optional: true, Computed: true, Nested: &Object{Nesting: NestingSingle, Attributes: map[string]*Attribute{"u": {Type: cty.String, Optional: true}, "c": {Type: cty.String, Computed: true}}}},
			"lst": {Optional: true, Nested: &Object{Nesting: NestingList, Attributes: map[string]*Attribute{"u": {Type: cty.String, Optional: true}, "c": {Type: cty.String, Computed: true}}}},
		},
		BlockTypes: map[string]*NestedBlock{
			"s": {Nesting: NestingSet, Block: &Block{Attributes: map[string]*Attribute{"k": {Type: cty.String, Required: true}, "id": {Type: cty.String, Computed: true}}}},
			"l": {Nesting: NestingList, Block: &Block{Attributes: map[string]*Attribute{"k": {Type: cty.String, Required: true}, "id": {Type: cty.String, Computed: true}}}},
		},
	}
	prior, err := ValueFromJSON(b, []byte(`{"oc":"p","obj":{"u":null,"c":"comp"},"lst":[{"u":"a","c":"c1"}],"s":[{"k":"x","id":"1"},{"k":"y","id":"2"}],"l":[{"k":"a","id":"9"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := ValueFromJSON(b, []byte(`{"lst":[{"u":"a"},{"u":"b"}],"s":[{"k":"y"},{"k":"z"}],"l":[{"k":"a"},{"k":"b"}]}`))
	p := ProposedNew(b, prior, cfg)
	if p.GetAttr("oc").AsString() != "p" || p.GetAttr("obj").GetAttr("c").AsString() != "comp" {
		t.Fatalf("attrs %#v", p)
	}
	if p.GetAttr("lst").Index(cty.NumberIntVal(0)).GetAttr("c").AsString() != "c1" {
		t.Fatal("nested list attribute computed lost")
	}
	if p.GetAttr("l").Index(cty.NumberIntVal(0)).GetAttr("id").AsString() != "9" || !p.GetAttr("l").Index(cty.NumberIntVal(1)).GetAttr("id").IsNull() {
		t.Fatal("list block pairing by index")
	}
	ids := map[string]bool{}
	for it := p.GetAttr("s").ElementIterator(); it.Next(); {
		_, e := it.Element()
		if !e.GetAttr("id").IsNull() {
			ids[e.GetAttr("k").AsString()+"="+e.GetAttr("id").AsString()] = true
		}
	}
	if !ids["y=2"] || len(ids) != 1 {
		t.Fatalf("set pairing %v", ids)
	}
	// A user-set nested object removed from config stays removed.
	prior2, _ := ValueFromJSON(b, []byte(`{"obj":{"u":"mine","c":"comp"}}`))
	if p := ProposedNew(b, prior2, cfg); !p.GetAttr("obj").IsNull() {
		t.Fatal("user-set nested attribute should not come back")
	}
}

func TestCheckConfigAndSensitivePath(t *testing.T) {
	b := &Block{
		Attributes: map[string]*Attribute{
			"name": {Type: cty.String, Required: true},
			"auth": {Nested: &Object{Nesting: NestingList, Attributes: map[string]*Attribute{"key": {Type: cty.String, Sensitive: true}, "user": {Type: cty.String, Required: true}}}},
		},
		BlockTypes: map[string]*NestedBlock{
			"rule": {Nesting: NestingList, MinItems: 1, MaxItems: 2, Block: &Block{Attributes: map[string]*Attribute{"p": {Type: cty.Number, Required: true}}}},
			"g":    {Nesting: NestingGroup, Block: &Block{Attributes: map[string]*Attribute{"x": {Type: cty.String, Optional: true}}}},
		},
	}
	v, _ := ValueFromJSON(b, []byte(`{"auth":[{"key":"k"}],"rule":[{},{"p":1},{"p":2}]}`))
	ds := b.CheckConfig(v)
	msg := ds.String()
	for _, want := range []string{`"name" is required`, `"user" is required`, `"p" is required`, "No more than 2"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %s", want, msg)
		}
	}
	none, _ := ValueFromJSON(b, []byte(`{"name":"n"}`))
	if !strings.Contains(b.CheckConfig(none).String(), "At least 1") {
		t.Fatal("min items")
	}
	if none.GetAttr("g").IsNull() {
		t.Fatal("group block should be non-null")
	}
	if !b.SensitivePath([]string{"auth", "0", "key"}) || b.SensitivePath([]string{"auth", "0", "user"}) || b.SensitivePath([]string{"name"}) || b.SensitivePath([]string{"rule", "0", "p"}) {
		t.Fatal("sensitive path")
	}
	if !b.HasSensitive() || (&Block{}).HasSensitive() {
		t.Fatal("has sensitive")
	}
	d := Describe(b, v).(map[string]any)
	if d["auth"].([]any)[0].(map[string]any)["key"] != Sensitive {
		t.Fatalf("nested sensitive not redacted: %v", d["auth"])
	}
}

// Plugin processes never see mcpd's secrets.
func TestChildEnv(t *testing.T) {
	t.Setenv("MCPD_SECRET_KEY", "k")
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/credentials/mcpd")
	t.Setenv("GITHUB_TOKEN", "ghp")
	t.Setenv("NOTIFY_SOCKET", "/run/systemd/notify")
	t.Setenv("MCPDTEST_KEEP", "1")
	env := strings.Join(ChildEnv("EXTRA=1"), "\n")
	for _, bad := range []string{"MCPD_SECRET_KEY", "CREDENTIALS_DIRECTORY", "GITHUB_TOKEN", "NOTIFY_SOCKET"} {
		if strings.Contains(env, bad+"=") {
			t.Errorf("%s passed to plugins", bad)
		}
	}
	if !strings.Contains(env, "MCPDTEST_KEEP=1") || !strings.Contains(env, "EXTRA=1") || !strings.Contains(env, "PATH=") {
		t.Error("needed variables dropped")
	}
}
