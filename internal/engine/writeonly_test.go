package engine

import (
	"context"
	"encoding/json"
	"github.com/rangertaha/mcpd/internal/policy"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// dbHas reports whether any of the database's files contain s.
func dbHas(t *testing.T, dir, s string) bool {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err == nil && strings.Contains(string(b), s) {
			return true
		}
	}
	return false
}

func TestWriteOnlyNeverStored(t *testing.T) {
	ctx := context.Background()
	const sentinel = "WO-SENTINEL-7f3a9c"
	dbDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dbDir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	src := &source{}
	t.Cleanup(func() { src.close(); st.Close() })
	e := &Engine{Store: st, Providers: src, Parallelism: 2, HistoryRuns: 50,
		Secret: func(_ context.Context, _ policy.Use, ref string) (string, error) { return sentinel + "-" + ref, nil }}
	dir := t.TempDir()
	f := filepath.Join(dir, "x.txt")

	// A literal write-only value is refused before anything runs.
	spec := func(wo string) string {
		b, _ := json.Marshal(map[string]any{"resources": map[string]any{"x": map[string]any{"type": "mcpdtest_file",
			"config": map[string]any{"filename": f, "content": "c", "secret_wo": wo}}}})
		return string(b)
	}
	put(t, st, "wo", spec("a literal"))
	rep, err := e.Execute(ctx, "wo", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusFailed || !strings.Contains(node(rep, "resource.x").Error, "secret_wo is write-only") {
		t.Fatalf("literal accepted: %v %+v", err, rep)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("literal run wrote")
	}

	// From a secret: the provider gets it, mcpd keeps none of it.
	put(t, st, "wo", spec("${secret.one}"))
	for _, action := range []string{ActionPlan, ActionApply} {
		if rep, err := e.Execute(ctx, "wo", Options{Action: action}); err != nil || rep.Status != StatusOK {
			t.Fatalf("%s: %v %+v", action, err, rep)
		}
	}
	if got := read(t, f+".wo"); got != sentinel+"-one" {
		t.Fatalf("provider did not get the value: %q", got)
	}
	// Change it: an update, still never stored.
	put(t, st, "wo", spec("${secret.two}"))
	if rep, err := e.Execute(ctx, "wo", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("update: %v %+v", err, rep)
	}
	if _, err := e.Execute(ctx, "wo", Options{Action: ActionRefresh}); err != nil {
		t.Fatal(err)
	}
	res, err := st.GetResource(ctx, "wo", "resource.x")
	if err != nil || strings.Contains(res.State, sentinel) || strings.Contains(res.View, sentinel) {
		t.Fatalf("state: %v %s", err, res.State)
	}
	st.Close()
	if dbHas(t, dbDir, sentinel) {
		t.Fatal("a write-only value reached the database")
	}
}

func TestStripWriteOnly(t *testing.T) {
	b := &tfplugin.Block{
		Attributes: map[string]*tfplugin.Attribute{
			"name": {Type: cty.String, Optional: true},
			"pw":   {Type: cty.String, Optional: true, WriteOnly: true},
			"obj": {Nested: &tfplugin.Object{Nesting: tfplugin.NestingList, Attributes: map[string]*tfplugin.Attribute{
				"key": {Type: cty.String, Optional: true, WriteOnly: true},
			}}},
		},
		BlockTypes: map[string]*tfplugin.NestedBlock{
			"auth": {Nesting: tfplugin.NestingSet, Block: &tfplugin.Block{Attributes: map[string]*tfplugin.Attribute{
				"token": {Type: cty.String, Optional: true, WriteOnly: true},
				"user":  {Type: cty.String, Optional: true},
			}}},
		},
	}
	v := cty.ObjectVal(map[string]cty.Value{
		"name": cty.StringVal("n"),
		"pw":   cty.StringVal("secret1"),
		"obj":  cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"key": cty.StringVal("secret2")})}),
		"auth": cty.SetVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"token": cty.StringVal("secret3"), "user": cty.StringVal("u")})}),
	})
	got := tfplugin.StripWriteOnly(b, v)
	s := got.GoString()
	if strings.Contains(s, "secret") || !strings.Contains(s, `"n"`) || !strings.Contains(s, `"u"`) {
		t.Fatal(s)
	}
	if !got.Type().Equals(v.Type()) {
		t.Fatal("type changed")
	}
	if !tfplugin.StripWriteOnly(&tfplugin.Block{}, v).RawEquals(v) {
		t.Fatal("no write-only: unchanged")
	}
	if err := checkWriteOnly(map[string]any{"auth": []any{map[string]any{"token": "lit"}}}, b, ""); err == nil || !strings.Contains(err.Error(), "auth.token") {
		t.Fatal(err)
	}
	if err := checkWriteOnly(map[string]any{"pw": "${var.p}", "obj": []any{map[string]any{"key": "${secret.k}"}}}, b, ""); err != nil {
		t.Fatal(err)
	}
}
