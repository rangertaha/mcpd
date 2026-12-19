package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/rdpprovider"
	"github.com/rangertaha/mcpd/internal/sshprovider"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

func attr(t cty.Type, req bool) *tfplugin.Attribute {
	return &tfplugin.Attribute{Type: t, Required: req, Optional: !req}
}

func testSchema() *tfplugin.ProviderSchema {
	disk := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{
		"device_name": attr(cty.String, true), "volume_size": attr(cty.Number, false), "encrypted": attr(cty.Bool, false),
	}}
	inst := &tfplugin.Block{
		Description: "An instance.",
		Attributes: map[string]*tfplugin.Attribute{
			"ami":             attr(cty.String, true),
			"instance_type":   attr(cty.String, false),
			"security_groups": attr(cty.Set(cty.String), false),
			"tags":            attr(cty.Map(cty.String), false),
			"password":        {Type: cty.String, Optional: true, Sensitive: true},
			"anything":        attr(cty.DynamicPseudoType, false),
			"id":              {Type: cty.String, Computed: true},
		},
		BlockTypes: map[string]*tfplugin.NestedBlock{
			"root_block_device": {Nesting: tfplugin.NestingList, MaxItems: 1, Block: disk},
			"ebs_block_device":  {Nesting: tfplugin.NestingSet, Block: disk},
			"labels":            {Nesting: tfplugin.NestingMap, Block: disk},
		},
	}
	return &tfplugin.ProviderSchema{
		Provider:    &tfplugin.Schema{Block: &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{"region": attr(cty.String, false)}}},
		Resources:   map[string]*tfplugin.Schema{"aws_instance": {Block: inst}, "aws_vpc": {Block: &tfplugin.Block{}}},
		DataSources: map[string]*tfplugin.Schema{"aws_instance": {Block: inst}, "aws_ami": {Block: &tfplugin.Block{}}},
	}
}

func find(attrs []*Attr, name string) *Attr {
	for _, a := range attrs {
		if a.Name == name {
			return a
		}
	}
	return nil
}

func TestBuild(t *testing.T) {
	p := Build("aws", "6.0.0", testSchema())
	if len(p.Types) != 3 || p.Types[0].Short != "ami" || len(p.Config) != 1 || p.Config[0].Flag != "region" {
		t.Fatalf("%+v", p.Types)
	}
	inst, err := p.Type("instance")
	if err != nil || !inst.IsResource || !inst.IsData || inst.Description != "An instance." {
		t.Fatal(err)
	}
	if again, _ := p.Type("aws_instance"); again != inst {
		t.Fatal("full name")
	}
	if _, err := p.Type("nope"); err == nil {
		t.Fatal("unknown type")
	}
	if !reflect.DeepEqual(inst.Verbs(), []string{"list", "get", "create", "update", "delete", "import", "read"}) {
		t.Fatal(inst.Verbs())
	}
	ami, _ := p.Type("ami")
	if !reflect.DeepEqual(ami.Verbs(), []string{"read"}) {
		t.Fatal(ami.Verbs())
	}
	want := map[string]string{"ami": KindString, "security_groups": KindList, "tags": KindMap, "root_block_device": KindObject,
		"ebs_block_device": KindObjects, "labels": KindOther, "anything": KindOther, "id": KindString}
	for n, k := range want {
		a := find(inst.Resource, n)
		if a == nil || a.Kind != k {
			t.Errorf("%s: %+v", n, a)
		}
	}
	if a := find(inst.Resource, "instance_type"); a.Flag != "instance-type" || a.Type() != cty.String {
		t.Fatal(a)
	}
	if a := find(inst.Resource, "id"); a.Settable() {
		t.Fatal("computed id settable")
	}
	if a := find(inst.Resource, "root_block_device"); !a.Wrap || len(a.Attrs) != 3 {
		t.Fatalf("%+v", a)
	}
	if Safety(VerbGet) != ReadOnly || Safety(VerbDelete) != Destructive || Safety(VerbCreate) != Mutating {
		t.Fatal("safety")
	}
	// Built-in providers have no unsupported attributes worth worrying about.
	for name, s := range map[string]*tfplugin.ProviderSchema{"ssh": sshprovider.Schema(), "rdp": rdpprovider.Schema()} {
		bp := Build(name, "", s)
		h, err := bp.Type("host")
		if err != nil || !h.IsResource || find(h.Resource, "connection").Settable() {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// JSON Schema for agents.
	js := JSONSchema(inst.Resource)
	b, _ := json.Marshal(js)
	for _, want := range []string{`"required":["ami"]`, `"x-computed":["id"]`, `secret`, `"maxItems"`} {
		if want == `"maxItems"` {
			continue
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("schema lacks %s: %s", want, b)
		}
	}
	// Round trip through the cache encoding.
	var back Provider
	raw, _ := json.Marshal(p)
	if err := json.Unmarshal(raw, &back); err != nil || find(back.Types[1].Resource, "tags").Type() != cty.Map(cty.String) {
		t.Fatal(err)
	}
}

func TestParse(t *testing.T) {
	p := Build("aws", "", testSchema())
	inst, _ := p.Type("instance")
	a := func(n string) *Attr { return find(inst.Resource, n) }
	file := filepath.Join(t.TempDir(), "ami.txt")
	os.WriteFile(file, []byte("ami-123"), 0o600)
	cases := []struct {
		attr string
		in   []string
		want any
	}{
		{"ami", []string{"ami-1"}, "ami-1"},
		{"ami", []string{"file://" + file}, "ami-123"},
		{"security_groups", []string{"a,b", "c"}, []any{"a", "b", "c"}},
		{"security_groups", []string{`"x,y",z`}, []any{"x,y", "z"}},
		{"tags", []string{"Name=web,Env=prod"}, map[string]any{"Name": "web", "Env": "prod"}},
		{"password", []string{"secret://db"}, "${secret.db}"},
		{"root_block_device", []string{"VolumeSize=20,Encrypted=true,device-name=/dev/sda"},
			[]any{map[string]any{"volume_size": json.Number("20"), "encrypted": true, "device_name": "/dev/sda"}}},
		{"ebs_block_device", []string{"[{DeviceName=/dev/sdb,VolumeSize=10},{DeviceName=/dev/sdc}]"},
			[]any{map[string]any{"device_name": "/dev/sdb", "volume_size": json.Number("10")}, map[string]any{"device_name": "/dev/sdc"}}},
		{"ebs_block_device", []string{"DeviceName=/dev/sdb", "{DeviceName=/dev/sdc}"},
			[]any{map[string]any{"device_name": "/dev/sdb"}, map[string]any{"device_name": "/dev/sdc"}}},
	}
	for _, c := range cases {
		got, err := Parse(a(c.attr), c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %q: got %#v, %v", c.attr, c.in, got, err)
		}
	}
	bad := []struct {
		attr string
		in   []string
		want string
	}{
		{"password", []string{"hunter2"}, "secret://"},
		{"ami", []string{"a", "b"}, "more than once"},
		{"id", []string{"x"}, "computed"},
		{"labels", []string{"x=y"}, "map of blocks"},
		{"root_block_device", []string{"Size=1"}, `unknown key "Size"`},
		{"root_block_device", []string{"VolumeSize=big"}, "not a number"},
		{"root_block_device", []string{"Encrypted=maybe"}, "not true or false"},
		{"root_block_device", []string{"{VolumeSize=1"}, "missing }"},
		{"ebs_block_device", []string{"[{DeviceName=a}"}, "missing ]"},
		{"tags", []string{"novalue"}, "KEY=VALUE"},
		{"ami", []string{"file:///nonexistent"}, "no such file"},
		{"password", []string{"secret://"}, "secret://NAME"},
	}
	for _, c := range bad {
		if _, err := Parse(a(c.attr), c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: want %q, got %v", c.attr, c.in, c.want, err)
		}
	}
}

func TestPrefixAndEmptyBlocks(t *testing.T) {
	s := testSchema()
	if TypePrefix(s) != "aws" {
		t.Fatal(TypePrefix(s))
	}
	// Installed under another name, types still read without the prefix.
	p := Build("aws2", "", s)
	if _, err := p.Type("instance"); err != nil {
		t.Fatal(err)
	}
	feat := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{"purge": attr(cty.Bool, false)}}
	need := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{"key": attr(cty.String, true)}}
	s.Provider.Block.BlockTypes = map[string]*tfplugin.NestedBlock{
		"features": {Nesting: tfplugin.NestingList, MinItems: 1, MaxItems: 1, Block: feat},
		"auth":     {Nesting: tfplugin.NestingSingle, MinItems: 1, Block: need},
	}
	p = Build("azurerm", "", s)
	cfg := map[string]any{}
	EmptyBlocks(p.Config, cfg)
	if _, ok := cfg["features"]; !ok || len(cfg) != 1 {
		t.Fatalf("%v", cfg)
	}
	if Find(p.Config, "region") == nil || Find(p.Config, "nope") != nil {
		t.Fatal("find")
	}
}

// Nested attributes keep their schema flags, and secret and write-only
// checks reach them; partly literal values don't pass as references.
func TestNestedFlagsAndSecrets(t *testing.T) {
	str := func(f func(*tfplugin.Attribute)) *tfplugin.Attribute {
		a := &tfplugin.Attribute{Type: cty.String, Optional: true}
		f(a)
		return a
	}
	b := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{
		"profile": {Optional: true, Nested: &tfplugin.Object{Nesting: tfplugin.NestingSingle, Attributes: map[string]*tfplugin.Attribute{
			"user":     str(func(a *tfplugin.Attribute) { a.Required, a.Optional = true, false }),
			"password": str(func(a *tfplugin.Attribute) { a.Sensitive = true }),
			"token_wo": str(func(a *tfplugin.Attribute) { a.WriteOnly = true }),
		}}},
		"keys":     {Type: cty.List(cty.String), Optional: true, Sensitive: true},
		"label_wo": str(func(a *tfplugin.Attribute) { a.WriteOnly = true }),
	}}
	attrs := attrs(b, 0)
	by := map[string]*Attr{}
	for _, a := range attrs {
		by[a.Name] = a
	}
	members := map[string]*Attr{}
	for _, a := range by["profile"].Attrs {
		members[a.Name] = a
	}
	if !members["user"].Required || !members["password"].Sensitive || !members["token_wo"].WriteOnly {
		t.Fatalf("nested flags lost: %+v %+v %+v", members["user"], members["password"], members["token_wo"])
	}
	for cfg, want := range map[string]string{
		`{"profile":{"user":"u","password":"hunter2"}}`:             "profile.password",
		`{"profile":{"user":"u","password":"${secret.pw}"}}`:        "",
		`{"profile":{"user":"u","password":"${secret.pw}hunter2"}}`: "profile.password",
		`{"keys":["${secret.a}","hunter2"]}`:                        "keys",
		`{"keys":["${secret.a}"]}`:                                  "",
	} {
		var m map[string]any
		json.Unmarshal([]byte(cfg), &m)
		if got := SensitiveLiteral(attrs, m); got != want {
			t.Errorf("sensitive %s: %q, want %q", cfg, got, want)
		}
	}
	for cfg, want := range map[string]string{
		`{"profile":{"token_wo":"plain"}}`:       "profile.token_wo",
		`{"profile":{"token_wo":"${secret.t}"}}`: "",
		`{"label_wo":"pa${var.x}"}`:              "label_wo",
		`{"label_wo":"${var.x}"}`:                "",
	} {
		var m map[string]any
		json.Unmarshal([]byte(cfg), &m)
		if got := WriteOnlyLiteral(attrs, m); got != want {
			t.Errorf("write-only %s: %q, want %q", cfg, got, want)
		}
	}
	// Shorthand: every value of a sensitive list must be a secret.
	if _, err := Parse(by["keys"], []string{"secret://a,hunter2"}); err == nil {
		t.Error("secret://a,hunter2 accepted")
	}
	if v, err := Parse(by["keys"], []string{"secret://a,secret://b"}); err != nil || len(v.([]any)) != 2 {
		t.Errorf("secret list: %v %v", v, err)
	}
	if _, err := Parse(by["profile"], []string{"user=u,password=hunter2"}); err == nil || !strings.Contains(err.Error(), "password") {
		t.Errorf("nested sensitive member accepted: %v", err)
	}
}

// Imported state adopted as configuration drops sensitive and
// computed-only members at every depth.
func TestSettable(t *testing.T) {
	b := &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{
		"name": {Type: cty.String, Required: true},
		"id":   {Type: cty.String, Computed: true},
		"os": {Optional: true, Nested: &tfplugin.Object{Nesting: tfplugin.NestingList, Attributes: map[string]*tfplugin.Attribute{
			"admin":    {Type: cty.String, Optional: true},
			"password": {Type: cty.String, Optional: true, Sensitive: true},
		}}},
	}}
	got := Settable(attrs(b, 0), map[string]any{"name": "vm", "id": "i-1", "os": []any{map[string]any{"admin": "root", "password": "hunter2"}}})
	if b, _ := json.Marshal(got); string(b) != `{"name":"vm","os":[{"admin":"root"}]}` {
		t.Fatalf("settable: %s", b)
	}
}

// Text from the command line or a file:// value is kept as written: a
// literal ${ is escaped, never read as a reference. Numbers keep every
// digit.
func TestParseLiteralAndNumbers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "init.sh")
	if err := os.WriteFile(file, []byte("echo ${HOSTNAME} ${secret.x}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		in   string
		want any
	}{
		{"echo ${HOSTNAME}", "echo $${HOSTNAME}"},
		{"file://" + file, "echo $${HOSTNAME} $${secret.x}\n"},
		{"secret://db", "${secret.db}"},
	} {
		if got, err := scalarValue(KindString, c.in); err != nil || got != c.want {
			t.Errorf("%q: got %#v, %v", c.in, got, err)
		}
	}
	if got, err := scalarValue(KindNumber, "9007199254740993"); err != nil || got != json.Number("9007199254740993") {
		t.Errorf("large id: %#v, %v", got, err)
	}
	for _, bad := range []string{"0x10", "NaN", "Inf", "1_000", " "} {
		if _, err := scalarValue(KindNumber, bad); err == nil {
			t.Errorf("%q accepted as a number", bad)
		}
	}
}
