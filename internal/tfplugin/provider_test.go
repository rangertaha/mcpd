package tfplugin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func TestProviderLifecycle(t *testing.T) {
	for _, proto := range []string{"5", "6"} {
		t.Run("protocol"+proto, func(t *testing.T) {
			ctx := context.Background()
			p, err := Start(ctx, testProvider, Options{Env: []string{"TESTPROVIDER_PROTOCOL=" + proto}})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			if got := p.Protocol(); (proto == "5") != (got == 5) {
				t.Fatalf("protocol %d", got)
			}
			s := p.Schema()
			if Names(s.Resources)[0] != "mcpdtest_file" || s.DataSources["mcpdtest_echo"] == nil {
				t.Fatalf("schema: %v", Names(s.Resources))
			}
			if !s.Provider.Block.Attributes["prefix"].Sensitive {
				t.Fatal("prefix should be sensitive")
			}

			pcfg := mustT[cty.Value](t)(ValueFromJSON(s.Provider.Block, []byte(`{"prefix":"> "}`)))
			if _, err := p.Validate(ctx, ValidateProvider, "", pcfg); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Configure(ctx, pcfg); err != nil {
				t.Fatal(err)
			}

			rs := mustT[*Schema](t)(p.ResourceSchema("mcpdtest_file"))
			file := filepath.Join(t.TempDir(), "a.txt")
			cfg := mustT[cty.Value](t)(ValueFromGo(rs.Block, map[string]any{"filename": file, "content": "hi"}))
			if _, err := p.Validate(ctx, ValidateResource, "mcpdtest_file", cfg); err != nil {
				t.Fatal(err)
			}
			null := cty.NullVal(rs.Block.ImpliedType())

			// Create.
			plan := mustT[PlanResult](t)(p.Plan(ctx, "mcpdtest_file", null, cfg, nil))
			desc := Describe(rs.Block, plan.Planned).(map[string]any)
			if desc["id"] != Unknown || desc["content"] != "hi" {
				t.Fatalf("planned %v", desc)
			}
			res := mustT[StateResult](t)(p.Apply(ctx, "mcpdtest_file", null, plan.Planned, cfg, plan.Private))
			if b, _ := os.ReadFile(file); string(b) != "> hi" {
				t.Fatalf("file %q", b)
			}
			state := res.State
			raw := mustT[[]byte](t)(StateJSON(rs.Block, state))
			if !strings.Contains(string(raw), `"written":"\u003e hi"`) && !strings.Contains(string(raw), `"written":"> hi"`) {
				t.Fatalf("state json %s", raw)
			}

			// Upgrade (state round trip), then read.
			up := mustT[StateResult](t)(p.Upgrade(ctx, "mcpdtest_file", rs.Version, raw))
			if !up.State.RawEquals(state) {
				t.Fatalf("upgrade changed state: %#v", up.State)
			}
			rd := mustT[StateResult](t)(p.Read(ctx, "mcpdtest_file", state, res.Private))
			if rd.State.GetAttr("written").AsString() != "> hi" {
				t.Fatal("read")
			}

			// Update in place.
			cfg2 := mustT[cty.Value](t)(ValueFromGo(rs.Block, map[string]any{"filename": file, "content": "bye", "tags": map[string]string{"a": "b"}}))
			plan = mustT[PlanResult](t)(p.Plan(ctx, "mcpdtest_file", state, cfg2, rd.Private))
			if len(plan.RequiresReplace) != 0 {
				t.Fatalf("unexpected replace %v", plan.RequiresReplace)
			}
			res = mustT[StateResult](t)(p.Apply(ctx, "mcpdtest_file", state, plan.Planned, cfg2, plan.Private))
			state = res.State
			if b, _ := os.ReadFile(file); string(b) != "> bye" {
				t.Fatalf("file %q", b)
			}

			// A new filename requires replacement.
			cfg3 := mustT[cty.Value](t)(ValueFromGo(rs.Block, map[string]any{"filename": file + "2", "content": "bye"}))
			plan = mustT[PlanResult](t)(p.Plan(ctx, "mcpdtest_file", state, cfg3, nil))
			if len(plan.RequiresReplace) != 1 || plan.RequiresReplace[0][0] != "filename" {
				t.Fatalf("replace %v", plan.RequiresReplace)
			}

			// Delete.
			plan = mustT[PlanResult](t)(p.Plan(ctx, "mcpdtest_file", state, null, res.Private))
			if !plan.Planned.IsNull() {
				t.Fatal("delete plan should be null")
			}
			res = mustT[StateResult](t)(p.Apply(ctx, "mcpdtest_file", state, plan.Planned, null, plan.Private))
			if !res.State.IsNull() {
				t.Fatal("deleted state should be null")
			}
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatal("file not deleted")
			}

			// Read after the object is gone returns null.
			rd = mustT[StateResult](t)(p.Read(ctx, "mcpdtest_file", state, nil))
			if !rd.State.IsNull() {
				t.Fatal("read of deleted resource should be null")
			}

			// Data source.
			ds := mustT[*Schema](t)(p.DataSourceSchema("mcpdtest_echo"))
			dcfg := mustT[cty.Value](t)(ValueFromGo(ds.Block, map[string]any{"input": "x"}))
			if _, err := p.Validate(ctx, ValidateData, "mcpdtest_echo", dcfg); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Validate(ctx, ValidateData, "nope", dcfg); err == nil {
				t.Fatal("validate unknown data source")
			}
			if _, err := p.Validate(ctx, ValidateResource, "nope", dcfg); err == nil {
				t.Fatal("validate unknown resource")
			}
			dr := mustT[StateResult](t)(p.ReadData(ctx, "mcpdtest_echo", dcfg))
			if dr.State.GetAttr("output").AsString() != "echo: x" {
				t.Fatal("data source")
			}

			// Errors.
			if _, err := p.ResourceSchema("nope"); err == nil {
				t.Fatal("unknown resource type")
			}
			if _, err := p.DataSourceSchema("nope"); err == nil {
				t.Fatal("unknown data source")
			}
			imp, _, err := p.Import(ctx, "mcpdtest_file", "/some/file")
			if err != nil || len(imp) != 1 || imp[0].State.GetAttr("filename").AsString() != "/some/file" {
				t.Fatalf("import: %v %v", imp, err)
			}
			if _, _, err := p.Import(ctx, "nope", "x"); err == nil {
				t.Fatal("import of an unknown type")
			}
			bad := mustT[cty.Value](t)(ValueFromGo(rs.Block, map[string]any{"filename": "/proc/nope/x", "content": "x"}))
			plan = mustT[PlanResult](t)(p.Plan(ctx, "mcpdtest_file", null, bad, nil))
			if _, err := p.Apply(ctx, "mcpdtest_file", null, plan.Planned, bad, nil); err == nil {
				t.Fatal("apply should fail")
			}
		})
	}
}

func TestStartErrors(t *testing.T) {
	if _, err := Start(context.Background(), "/nonexistent/provider", Options{}); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Start(context.Background(), "/bin/true", Options{}); err == nil {
		t.Fatal("expected handshake error")
	}
}
