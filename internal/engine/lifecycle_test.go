package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/zclconf/go-cty/cty"
)

func lcSpec(t *testing.T, res map[string]map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"resources": res})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func file(name, content string, lc map[string]any) map[string]any {
	n := map[string]any{"type": "mcpdtest_file", "config": map[string]any{"filename": name, "content": content}}
	if lc != nil {
		n["lifecycle"] = lc
	}
	return n
}

func mustApply(t *testing.T, e *Engine, plan string) *Report {
	t.Helper()
	rep, err := e.Execute(context.Background(), plan, Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("apply %s: %v %+v", plan, err, rep)
	}
	return rep
}

func mustFail(t *testing.T, e *Engine, plan, action, want string) *Report {
	t.Helper()
	rep, err := e.Execute(context.Background(), plan, Options{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	var errs []string
	for _, n := range rep.Nodes {
		errs = append(errs, n.Error)
	}
	if rep.Status != StatusFailed || !strings.Contains(strings.Join(errs, "\n"), want) {
		t.Fatalf("%s %s should fail with %q: %+v", action, plan, want, rep)
	}
	return rep
}

func TestPreventDestroy(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	a, a2 := filepath.Join(dir, "a"), filepath.Join(dir, "a2")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "1", map[string]any{"prevent_destroy": true})}))
	mustApply(t, e, "p")
	if r, _ := st.GetResource(ctx, "p", "resource.a"); !r.Protected {
		t.Fatal("not protected in state")
	}
	// In-place updates are fine; replacement and deletion are refused,
	// in plan and apply alike.
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "2", map[string]any{"prevent_destroy": true})}))
	mustApply(t, e, "p")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a2, "2", map[string]any{"prevent_destroy": true})}))
	mustFail(t, e, "p", ActionPlan, "protected")
	mustFail(t, e, "p", ActionApply, "protected")
	mustFail(t, e, "p", ActionDestroy, "protected")
	// Dropping it from the plan does not lift the protection.
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "2", nil)}))
	mustApply(t, e, "p")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{}))
	mustFail(t, e, "p", ActionApply, "protected")
	if _, err := os.Stat(a); err != nil {
		t.Fatal("protected file deleted")
	}
	// Unprotect: refused while the plan says prevent_destroy.
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "2", map[string]any{"prevent_destroy": true})}))
	if err := e.Protect(ctx, "p", "resource.a", false); err == nil || !strings.Contains(err.Error(), "change the plan") {
		t.Fatalf("unprotect: %v", err)
	}
	put(t, st, "p", lcSpec(t, map[string]map[string]any{}))
	if err := e.Protect(ctx, "p", "resource.a", false); err != nil {
		t.Fatal(err)
	}
	mustApply(t, e, "p")
	if _, err := os.Stat(a); err == nil {
		t.Fatal("unprotected file kept")
	}
	if err := e.Protect(ctx, "p", "resource.nope", true); err == nil {
		t.Fatal("protect missing")
	}

	// A plan that adds prevent_destroy to an unchanged resource protects it.
	put(t, st, "q", lcSpec(t, map[string]map[string]any{"b": file(filepath.Join(dir, "b"), "x", nil)}))
	mustApply(t, e, "q")
	put(t, st, "q", lcSpec(t, map[string]map[string]any{"b": file(filepath.Join(dir, "b"), "x", map[string]any{"prevent_destroy": true})}))
	mustApply(t, e, "q")
	if r, _ := st.GetResource(ctx, "q", "resource.b"); !r.Protected {
		t.Fatal("no-op did not protect")
	}

	// Imports start protected.
	c := filepath.Join(dir, "c")
	os.WriteFile(c, []byte("imported"), 0o644)
	put(t, st, "i", lcSpec(t, map[string]map[string]any{"c": file(c, "imported", nil)}))
	if rep, err := e.Import(ctx, "i", "c", c, nil); err != nil || rep.Status != StatusOK {
		t.Fatalf("import: %v %+v", err, rep)
	}
	if r, _ := st.GetResource(ctx, "i", "resource.c"); !r.Protected {
		t.Fatal("import not protected")
	}
}

func TestIgnoreChanges(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	mk := func(content string, tags map[string]any, ignore ...string) map[string]map[string]any {
		n := file(f, content, map[string]any{"ignore_changes": ignore})
		n["config"].(map[string]any)["tags"] = tags
		return map[string]map[string]any{"f": n}
	}
	put(t, st, "g", lcSpec(t, mk("one", map[string]any{"Env": "prod", "Owner": "a"}, "content", "tags.Owner")))
	mustApply(t, e, "g")
	put(t, st, "g", lcSpec(t, mk("two", map[string]any{"Env": "prod", "Owner": "b"}, "content", "tags.Owner")))
	rep := mustApply(t, e, "g")
	if n := node(rep, "resource.f"); n.Action != store.ActionNoop {
		t.Fatalf("ignored changes planned: %+v", n)
	}
	if got := read(t, f); got != "one" {
		t.Fatalf("content changed: %q", got)
	}
	// Other attributes still change.
	put(t, st, "g", lcSpec(t, mk("two", map[string]any{"Env": "dev", "Owner": "b"}, "content", "tags.Owner")))
	mustApply(t, e, "g")
	r, _ := st.GetResource(ctx, "g", "resource.f")
	if !strings.Contains(r.View, `"Env":"dev"`) || !strings.Contains(r.View, `"Owner":"a"`) || !strings.Contains(r.View, `"content":"one"`) {
		t.Fatalf("view: %s", r.View)
	}
	// all
	put(t, st, "g", lcSpec(t, mk("three", map[string]any{"Env": "x"}, "all")))
	if n := node(mustApply(t, e, "g"), "resource.f"); n.Action != store.ActionNoop {
		t.Fatalf("all: %+v", n)
	}
	// Bad paths are spec errors.
	if _, err := Parse([]byte(lcSpec(t, mk("x", nil, ".x")))); err == nil || !strings.Contains(err.Error(), "ignore_changes") {
		t.Fatalf("bad path: %v", err)
	}
}

func TestCreateBeforeDestroyAndTriggers(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	a, b, b2 := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "b2")
	// create_before_destroy only when the replacement has its own name:
	// with the same name, deleting the old object would remove the new one.
	spec := func(aContent, bName string) string {
		lc := map[string]any{"replace_triggered_by": []string{"resource.a.content"}}
		if bName != b {
			lc["create_before_destroy"] = true
		}
		return lcSpec(t, map[string]map[string]any{"a": file(a, aContent, nil), "b": file(bName, "b", lc)})
	}
	put(t, st, "c", spec("1", b))
	mustApply(t, e, "c")
	if r, _ := st.GetResource(ctx, "c", "resource.b"); len(r.DependsOn) != 1 || r.DependsOn[0] != "resource.a" {
		t.Fatalf("trigger is a dependency: %v", r.DependsOn)
	}

	// a's content changes: b is replaced though its own config did not.
	put(t, st, "c", spec("2", b))
	rep := mustApply(t, e, "c")
	if n := node(rep, "resource.b"); n.Action != store.ActionReplace || !strings.Contains(n.Diagnostics, "replace_triggered_by") {
		t.Fatalf("trigger: %+v", n)
	}
	// A plan run shows it too, from a's planned change.
	put(t, st, "c", spec("3", b))
	plan, _ := e.Execute(ctx, "c", Options{Action: ActionPlan})
	if n := node(plan, "resource.b"); n.Action != store.ActionReplace {
		t.Fatalf("planned trigger: %+v", n)
	}
	mustApply(t, e, "c")

	// create_before_destroy: the new file exists before the old one goes.
	put(t, st, "c", spec("3", b2))
	rep = mustApply(t, e, "c")
	if n := node(rep, "resource.b"); n.Action != store.ActionReplace {
		t.Fatalf("cbd: %+v", n)
	}
	if _, err := os.Stat(b); err == nil {
		t.Fatal("old object kept")
	}
	if read(t, b2) != "b" {
		t.Fatal("new object missing")
	}
	h, _ := st.Changes(ctx, store.ChangeFilter{Plan: "c", Address: "resource.b"})
	if len(h) == 0 || h[len(h)-1].Action != store.ActionReplace || h[len(h)-1].Status != StatusOK {
		t.Fatalf("history: %+v", h)
	}

	// A bad trigger is a spec error.
	if _, err := Parse([]byte(lcSpec(t, map[string]map[string]any{"x": file(a, "1", map[string]any{"replace_triggered_by": []string{"var.x"}})}))); err == nil || !strings.Contains(err.Error(), "replace_triggered_by") {
		t.Fatalf("bad trigger: %v", err)
	}
}

// A plan must change nothing, even when a node moves to another provider.
func TestPlanProviderChangeDeletesNothing(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	a := filepath.Join(t.TempDir(), "a")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "1", nil)}))
	mustApply(t, e, "p")
	n := file(a, "1", nil)
	n["provider"] = "alt"
	b, _ := json.Marshal(map[string]any{"providers": map[string]any{"alt": map[string]any{"plugin": "mcpdtest"}}, "resources": map[string]any{"a": n}})
	put(t, st, "p", string(b))
	rep, err := e.Execute(ctx, "p", Options{Action: ActionPlan})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("plan: %v %+v", err, rep)
	}
	if got := rep.Nodes[0]; got.Action != store.ActionReplace || !strings.Contains(got.Diagnostics, "changed from") {
		t.Fatalf("planned %+v", got)
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("plan deleted the object")
	}
	if r, err := st.GetResource(ctx, "p", "resource.a"); err != nil || r.Plugin != "mcpdtest" {
		t.Fatalf("plan changed state: %v %+v", err, r)
	}
	mustApply(t, e, "p")
	if r, _ := st.GetResource(ctx, "p", "resource.a"); r.Plugin != "alt" {
		t.Fatalf("apply: %+v", r)
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("apply should recreate the file")
	}
}

// replace_triggered_by fires on a sensitive attribute's change, which
// views hide.
func TestReplaceTriggeredBySensitive(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	spec := func(content string) string {
		return fmt.Sprintf(`{"resources": {
		  "a": {"type": "mcpdtest_file", "config": {"filename": "%s/a", "content": %q}},
		  "b": {"type": "mcpdtest_file", "config": {"filename": "%s/b", "content": "b"}, "lifecycle": {"replace_triggered_by": ["resource.a.content"]}}
		}}`, dir, content, dir)
	}
	put(t, st, "t", spec("${secret.token}"))
	if rep, err := e.Execute(ctx, "t", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "t", spec("${secret.token}-2"))
	rep, err := e.Execute(ctx, "t", Options{Action: ActionPlan})
	if err != nil || node(rep, "resource.a").Action != store.ActionUpdate || node(rep, "resource.b").Action != store.ActionReplace {
		t.Fatalf("%v a=%s b=%s", err, node(rep, "resource.a").Action, node(rep, "resource.b").Action)
	}
}

// An apply with a preview refuses an action the preview did not show.
func TestApplyExpect(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "x", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "a"}}}}`)
	rep, _ := e.Execute(ctx, "x", Options{Action: ActionApply, Expect: map[string]string{"resource.f": store.ActionUpdate}})
	if rep == nil || rep.Status == StatusOK || !strings.Contains(node(rep, "resource.f").Error, "preview showed update") {
		t.Fatalf("unexpected create ran: %+v", rep)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("file created")
	}
	if rep, _ := e.Execute(ctx, "x", Options{Action: ActionApply, Expect: map[string]string{"resource.f": store.ActionCreate}}); rep.Status != StatusOK {
		t.Fatalf("expected create refused: %+v", rep)
	}
}

// A create-before-destroy replacement that fails part way is cleaned up,
// or, if it cannot be, recorded tainted: no object goes untracked.
func TestCreateBeforeDestroyPartialFailure(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	spec := func(name, content string) string {
		return `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "` + dir + `/` + name + `", "content": "` + content + `"},
		  "lifecycle": {"create_before_destroy": true}}}}`
	}
	put(t, st, "c", spec("old", "v1"))
	if rep, err := e.Execute(ctx, "c", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	// The replacement fails part way and can be deleted: the old object
	// stays recorded and the partial one is gone.
	put(t, st, "c", spec("new", "partial-fail"))
	if rep, _ := e.Execute(ctx, "c", Options{Action: ActionApply}); rep.Status == StatusOK {
		t.Fatal("failed create reported ok")
	}
	if r, _ := st.GetResource(ctx, "c", "resource.f"); !strings.Contains(r.State, dir+"/old") {
		t.Fatalf("old object not kept: %s", r.State)
	}
	if _, err := os.Stat(filepath.Join(dir, "new")); err == nil {
		t.Fatal("partial replacement left behind")
	}
	// It cannot be deleted: it is recorded, tainted.
	put(t, st, "c", spec("new2", "partial-fail sticky"))
	rep, _ := e.Execute(ctx, "c", Options{Action: ActionApply})
	if rep.Status == StatusOK || !strings.Contains(node(rep, "resource.f").Error, "old object") {
		t.Fatalf("%+v", node(rep, "resource.f"))
	}
	if r, _ := st.GetResource(ctx, "c", "resource.f"); !r.Tainted || !strings.Contains(r.State, dir+"/new2") {
		t.Fatalf("partial replacement not tracked: tainted=%v %s", r.Tainted, r.State)
	}
}

// A create that fails part way keeps the object it made, tainted.
func TestPartialCreateTracked(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "p", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "partial-fail"}}}}`)
	if rep, _ := e.Execute(ctx, "p", Options{Action: ActionApply}); rep.Status == StatusOK {
		t.Fatal("failed create reported ok")
	}
	if r, err := st.GetResource(ctx, "p", "resource.f"); err != nil || !r.Tainted {
		t.Fatalf("partly created object untracked: %v %+v", err, r)
	}
}

// A node the preview showed changing that now needs nothing is fine.
func TestApplyExpectAllowsNoop(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "x", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "a"}}}}`)
	if rep, _ := e.Execute(ctx, "x", Options{Action: ActionApply}); rep.Status != StatusOK {
		t.Fatalf("%+v", rep)
	}
	if rep, _ := e.Execute(ctx, "x", Options{Action: ActionApply, Expect: map[string]string{"resource.f": store.ActionUpdate}}); rep.Status != StatusOK {
		t.Fatalf("no-op refused: %+v", rep)
	}
}

// A provider change applied with a preview replaces the object; a preview
// that did not show the replace refuses before deleting anything.
func TestProviderChangeUnderExpect(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	a := filepath.Join(t.TempDir(), "a")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "1", nil)}))
	mustApply(t, e, "p")
	n := file(a, "1", nil)
	n["provider"] = "alt"
	b, _ := json.Marshal(map[string]any{"providers": map[string]any{"alt": map[string]any{"plugin": "mcpdtest"}}, "resources": map[string]any{"a": n}})
	put(t, st, "p", string(b))

	rep, _ := e.Execute(ctx, "p", Options{Action: ActionApply, Expect: map[string]string{"resource.a": store.ActionUpdate}})
	if rep.Status == StatusOK {
		t.Fatal("unseen replace ran")
	}
	if r, err := st.GetResource(ctx, "p", "resource.a"); err != nil || r.Plugin != "mcpdtest" {
		t.Fatalf("old object lost on refusal: %v %+v", err, r)
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("refused apply deleted the file")
	}
	pre, _ := e.Execute(ctx, "p", Options{Action: ActionPlan})
	expect := map[string]string{}
	for _, n := range pre.Nodes {
		expect[n.Address] = n.Action
	}
	rep, _ = e.Execute(ctx, "p", Options{Action: ActionApply, Expect: expect})
	if rep.Status != StatusOK {
		t.Fatalf("previewed replace refused: %+v", rep)
	}
	if r, _ := st.GetResource(ctx, "p", "resource.a"); r.Plugin != "alt" {
		t.Fatalf("not replaced: %+v", r)
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("replacement not created")
	}
}

// SwapFrom saves the spec under the run's lock only if it is unchanged;
// Changed tells whether anything was done.
func TestSwapFromAndChanged(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "s", `{}`)
	spec := `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "` + f + `", "content": "a"}}}}`
	stale := `{"resources": {}}`
	rep, err := e.Execute(ctx, "s", Options{Action: ActionApply, Spec: []byte(spec), SwapFrom: &stale})
	if !errors.Is(err, store.ErrPlanChanged) || rep.Changed {
		t.Fatalf("stale swap: %v %+v", err, rep)
	}
	if p, _ := st.GetPlan(ctx, "s"); p.Spec != "{}" {
		t.Fatalf("spec saved by a refused swap: %s", p.Spec)
	}
	cur := "{}"
	rep, err = e.Execute(ctx, "s", Options{Action: ActionApply, Spec: []byte(spec), SwapFrom: &cur})
	if err != nil || rep.Status != StatusOK || !rep.Changed {
		t.Fatalf("swap: %v %+v", err, rep)
	}
	if p, _ := st.GetPlan(ctx, "s"); p.Spec != spec {
		t.Fatal("spec not saved")
	}
	if rep, _ := e.Execute(ctx, "s", Options{Action: ActionApply}); rep.Changed {
		t.Fatal("no-op apply reported a change")
	}
	// A swapped run that fails having changed nothing puts the old spec
	// back itself, under the lock.
	next := strings.Replace(spec, `"content": "a"`, `"content": "b"`, 1)
	rep, _ = e.Execute(ctx, "s", Options{Action: ActionApply, Spec: []byte(next), SwapFrom: &spec, Expect: map[string]string{"resource.f": store.ActionDelete}})
	if rep.Status == StatusOK || rep.Changed {
		t.Fatalf("refused run: %+v", rep)
	}
	if p, _ := st.GetPlan(ctx, "s"); p.Spec != spec {
		t.Fatalf("failed swapped run kept its spec: %s", p.Spec)
	}
}

// A destroy with a preview deletes only what the preview listed.
func TestDestroyExpect(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	put(t, st, "d", lcSpec(t, map[string]map[string]any{"a": file(dir+"/a", "1", nil), "b": file(dir+"/b", "1", nil)}))
	mustApply(t, e, "d")
	rep, _ := e.Execute(ctx, "d", Options{Action: ActionDestroy, Expect: map[string]string{"resource.a": store.ActionDelete}})
	if rep.Status == StatusOK {
		t.Fatal("unlisted resource deleted without complaint")
	}
	if _, err := os.Stat(dir + "/b"); err != nil {
		t.Fatal("deleted a resource the preview did not list")
	}
	if _, err := os.Stat(dir + "/a"); err == nil {
		t.Fatal("listed resource not deleted")
	}
}

// A run cancelled before it takes the plan's lock is recorded as
// failed, not left running.
func TestCancelBeforeLockFinishesRun(t *testing.T) {
	e, st, _ := setup(t)
	put(t, st, "c", `{}`)
	ctx, cancel := context.WithCancel(context.Background())
	var id int64
	_, err := e.Execute(ctx, "c", Options{Action: ActionApply, OnStart: func(run int64) { id = run; cancel() }})
	if err == nil {
		t.Fatal("cancelled run reported ok")
	}
	r, err := st.GetRun(context.Background(), id)
	if err != nil || r.Status == "running" {
		t.Fatalf("run left %q: %v", r.Status, err)
	}
}

// A type or provider change plans the new object before touching the
// old one, and keeps create_before_destroy.
func TestProviderChangePlansFirst(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	put(t, st, "p", lcSpec(t, map[string]map[string]any{"a": file(a, "1", nil)}))
	mustApply(t, e, "p")
	moved := func(content string, cbd bool) {
		n := file(filepath.Join(dir, "b"), content, nil)
		n["provider"] = "alt"
		if cbd {
			n["lifecycle"] = map[string]any{"create_before_destroy": true}
		}
		b, _ := json.Marshal(map[string]any{"providers": map[string]any{"alt": map[string]any{"plugin": "mcpdtest"}}, "resources": map[string]any{"a": n}})
		put(t, st, "p", string(b))
	}
	// The new object fails to plan: the old one is untouched.
	moved("plan-fail", false)
	if rep, _ := e.Execute(ctx, "p", Options{Action: ActionApply}); rep.Status == StatusOK {
		t.Fatal("failed plan reported ok")
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("old object deleted before the new one planned")
	}
	if r, err := st.GetResource(ctx, "p", "resource.a"); err != nil || r.Plugin != "mcpdtest" {
		t.Fatalf("old state lost: %v %+v", err, r)
	}
	// create_before_destroy: a failed create leaves the old object.
	moved("partial-fail", true)
	if rep, _ := e.Execute(ctx, "p", Options{Action: ActionApply}); rep.Status == StatusOK {
		t.Fatal("failed create reported ok")
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("create_before_destroy deleted the old object before creating")
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); err == nil {
		t.Fatal("partial replacement left behind")
	}
	// And a good change replaces it.
	moved("2", true)
	if rep, _ := e.Execute(ctx, "p", Options{Action: ActionApply}); rep.Status != StatusOK {
		t.Fatalf("%+v", rep)
	}
	if _, err := os.Stat(a); err == nil {
		t.Fatal("old object kept")
	}
	if r, _ := st.GetResource(ctx, "p", "resource.a"); r.Plugin != "alt" {
		t.Fatalf("not replaced: %+v", r)
	}
}

// A data read that depends_on a resource being changed waits for the
// apply in a plan, as Terraform does, so the preview does not fail.
func TestDataDependsOnDeferred(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "x")
	b, _ := json.Marshal(map[string]any{
		"resources": map[string]any{"cfg": file(f, "hello", nil)},
		"data":      map[string]any{"read": map[string]any{"type": "mcpdtest_echo", "depends_on": []string{"resource.cfg"}, "config": map[string]any{"input": "file:" + f}}},
		"outputs":   map[string]any{"got": "${data.read.output}"},
	})
	put(t, st, "d", string(b))
	rep, err := e.Execute(ctx, "d", Options{Action: ActionPlan})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("plan: %v %+v", err, rep)
	}
	for _, n := range rep.Nodes {
		if n.Address == "data.read" && (n.Status != StatusPlanned || !strings.Contains(n.Diagnostics, "deferred")) {
			t.Fatalf("read not deferred: %+v", n)
		}
	}
	rep = mustApply(t, e, "d")
	if fmt.Sprint(rep.Outputs["got"]) != "> hello" && fmt.Sprint(rep.Outputs["got"]) != "hello" {
		t.Fatalf("apply output: %v", rep.Outputs["got"])
	}
	// Nothing changing now: the plan reads at once.
	rep, _ = e.Execute(ctx, "d", Options{Action: ActionPlan})
	for _, n := range rep.Nodes {
		if n.Address == "data.read" && n.Status == StatusPlanned {
			t.Fatalf("read deferred with nothing pending: %+v", n)
		}
	}
}

// A replacement is previewed as apply creates it: the id the provider
// keeps from state (UseStateForUnknown) is unknown, so a node using it is
// planned to change and an apply held to the preview does not stop
// halfway.
func TestReplacePreviewMatchesApply(t *testing.T) {
	e, st, _ := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	spec := func(name string) string {
		return fmt.Sprintf(`{"resources": {
		  "a": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x"}},
		  "b": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "${resource.a.id}"}}}}`,
			filepath.Join(dir, name), filepath.Join(dir, "b"))
	}
	put(t, st, "x", spec("a1"))
	if rep, err := e.Execute(ctx, "x", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("apply: %v %+v", err, rep)
	}
	put(t, st, "x", spec("a2"))
	rep, err := e.Execute(ctx, "x", Options{Action: ActionPlan})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("plan: %v %+v", err, rep)
	}
	expect := map[string]string{}
	for _, n := range rep.Nodes {
		expect[n.Address] = n.Action
	}
	if expect["resource.a"] != store.ActionReplace || expect["resource.b"] != store.ActionUpdate {
		t.Fatalf("preview: %v", expect)
	}
	if rep, err := e.Execute(ctx, "x", Options{Action: ActionApply, Expect: expect}); err != nil || rep.Status != StatusOK {
		t.Fatalf("apply held to the preview: %v %+v", err, rep)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "b")); string(b) != filepath.Join(dir, "a2") {
		t.Fatalf("b has %q", b)
	}
}

// Orphans and tainted objects are refreshed too: one deleted outside
// mcpd is forgotten (orphan) or created afresh (tainted), not sent a
// delete the provider refuses ("sticky" makes the test provider fail
// every delete).
func TestRefreshOrphanAndTainted(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	put(t, st, "o", fmt.Sprintf(`{"resources": {
	  "a": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x"}},
	  "b": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "sticky"}}}}`, a, b))
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	_ = os.Remove(b)
	put(t, st, "o", fmt.Sprintf(`{"resources": {"a": {"type": "mcpdtest_file", "config": {"filename": %q, "content": "x"}}}}`, a))
	rep, err := e.Execute(ctx, "o", Options{Action: ActionPlan})
	if err != nil || rep.Status != StatusOK || node(rep, "resource.b").Action != store.ActionForget {
		t.Fatalf("plan for a gone orphan: %v %+v", err, node(rep, "resource.b"))
	}
	expect := map[string]string{}
	for _, n := range rep.Nodes {
		expect[n.Address] = n.Action
	}
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionApply, Expect: expect}); err != nil || rep.Status != StatusOK {
		t.Fatalf("apply for a gone orphan: %v %+v", err, node(rep, "resource.b"))
	}
	if _, err := st.GetResource(ctx, "o", "resource.b"); err == nil {
		t.Fatal("gone orphan still in state")
	}

	// A tainted object deleted outside mcpd: a plain create.
	f := filepath.Join(dir, "t")
	put(t, st, "t", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "partial-fail sticky"}}}}`)
	if rep, _ := e.Execute(ctx, "t", Options{Action: ActionApply}); rep.Status == StatusOK {
		t.Fatal("failed create reported ok")
	}
	if r, err := st.GetResource(ctx, "t", "resource.f"); err != nil || !r.Tainted {
		t.Fatalf("not tainted: %v %+v", err, r)
	}
	_ = os.Remove(f)
	put(t, st, "t", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "fine"}}}}`)
	if rep, _ := e.Execute(ctx, "t", Options{Action: ActionPlan}); node(rep, "resource.f").Action != store.ActionCreate {
		t.Fatalf("plan for a gone tainted object: %+v", node(rep, "resource.f"))
	}
	if rep, err := e.Execute(ctx, "t", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("apply for a gone tainted object: %v %+v", err, node(rep, "resource.f"))
	}
	if r, err := st.GetResource(ctx, "t", "resource.f"); err != nil || r.Tainted {
		t.Fatalf("after create: %v %+v", err, r)
	}
}

// Importing a resource the plan already manages is refused (checked
// under the plan lock), and the plan is left unlocked.
func TestImportAlreadyManaged(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "m", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}}}`)
	if rep, err := e.Execute(ctx, "m", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if _, err := e.Import(ctx, "m", "f", f, nil); err == nil || !strings.Contains(err.Error(), "already managed") {
		t.Fatalf("import over a managed resource: %v", err)
	}
	if err := st.LockPlan(ctx, "m", 99); err != nil {
		t.Fatalf("plan left locked: %v", err)
	}
}

// A successful destroy clears the plan's outputs.
func TestDestroyClearsOutputs(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "o", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}},
	  "outputs": {"id": {"value": "${resource.f.id}"}}}`)
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if p, _ := st.GetPlan(ctx, "o"); !strings.Contains(fmt.Sprint(p.Outputs), f) {
		t.Fatalf("outputs not saved: %s", p.Outputs)
	}
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionDestroy}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if p, _ := st.GetPlan(ctx, "o"); strings.Contains(fmt.Sprint(p.Outputs), f) {
		t.Fatalf("outputs kept after destroy: %s", p.Outputs)
	}
}

// An object already tracked at another address is not imported again:
// the next apply would delete it along with the old entry.
func TestImportRefusesTrackedID(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	cfg := `{"type": "mcpdtest_file", "config": {"filename": "` + f + `", "content": "x"}}`
	put(t, st, "r", `{"resources": {"web": `+cfg+`}}`)
	if rep, err := e.Execute(ctx, "r", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "r", `{"resources": {"site": `+cfg+`}}`)
	if _, err := e.Import(ctx, "r", "site", f, nil); err == nil || !strings.Contains(err.Error(), "resource.web") {
		t.Fatalf("import of a tracked object: %v", err)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("object gone")
	}
}

// The same id under another provider instance is a different object: its
// import is allowed. A module rename keeps the instance: refused.
func TestImportTrackedIDProviderInstance(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	provs := `"providers": {"prod": {"plugin": "mcpdtest", "config": {"prefix": "P"}}, "stage": {"plugin": "mcpdtest", "config": {"prefix": "S"}}}`
	res := func(name, prov string) string {
		return fmt.Sprintf(`%q: {"type": "mcpdtest_file", "provider": %q, "config": {"filename": %q, "content": "x"}}`, name, prov, f)
	}
	put(t, st, "i", `{`+provs+`, "resources": {`+res("a", "prod")+`}}`)
	if rep, err := e.Execute(ctx, "i", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "i", `{`+provs+`, "resources": {`+res("a", "prod")+`, `+res("b", "stage")+`}}`)
	if rep, err := e.Import(ctx, "i", "b", f, nil); err != nil || rep.Status != StatusOK {
		t.Fatalf("import under another provider instance refused: %v %+v", err, rep)
	}

	// A module renamed web → site: the same provider instance.
	g := filepath.Join(t.TempDir(), "g")
	put(t, st, "blk", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+g+`", "content": "x"}}}}`)
	put(t, st, "o", `{"modules": {"web": {"plan": "blk"}}}`)
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "o", `{"modules": {"site": {"plan": "blk"}}}`)
	if _, err := e.Import(ctx, "o", "site/f", g, nil); err == nil || !strings.Contains(err.Error(), "resource.web/f") {
		t.Fatalf("import after a module rename: %v", err)
	}
}

// An object recorded with settings that no longer match the plan's text
// (written before an upgrade, or before a provider edit that changes
// nothing): after a module rename it must not let the same object in
// under the new address.
func TestImportTrackedIDStaleDecl(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	g := filepath.Join(t.TempDir(), "g")
	put(t, st, "blk", `{"providers": {"mcpdtest": {"config": {"prefix": "p"}}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+g+`", "content": "x"}}}}`)
	put(t, st, "o", `{"modules": {"web": {"plan": "blk"}}}`)
	if rep, err := e.Execute(ctx, "o", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	r, err := st.GetResource(ctx, "o", "resource.web/f")
	if err != nil {
		t.Fatal(err)
	}
	r.ProviderDecl = `{"plugin":"mcpdtest","config":{"prefix":"(sensitive)"}}`
	if err := st.PutResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	put(t, st, "o", `{"modules": {"site": {"plan": "blk"}}}`)
	if _, err := e.Import(ctx, "o", "site/f", g, nil); err == nil || !strings.Contains(err.Error(), "resource.web/f") {
		t.Fatalf("import with a stale recorded provider: %v", err)
	}
}

// A provider that fails an update but returns its state (as Terraform
// providers do) and echoes a secret in the error: the change history
// must not keep the secret, like the report.
func TestFailedUpdateWithStateScrubbed(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	spec := func(content string) string {
		return `{"providers": {"mcpdtest": {"config": {"prefix": "${secret.token}"}}},
		  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "` + f + `", "content": "` + content + `"}}}}`
	}
	put(t, st, "u", spec("one"))
	if rep, err := e.Execute(ctx, "u", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	put(t, st, "u", spec("update-fail"))
	rep, err := e.Execute(ctx, "u", Options{Action: ActionApply})
	if rep == nil || rep.Status != StatusFailed {
		t.Fatalf("update did not fail: %+v", rep)
	}
	// The report's text: errors and diagnostics. (Recorded state is the
	// provider's own; this test provider copies its prefix into the
	// non-sensitive "written" attribute.)
	text := strings.Join(rep.Errors, "\n")
	for _, nr := range rep.Nodes {
		text += nr.Error + nr.Diagnostics
	}
	if strings.Contains(text, "s3cret") || err != nil && strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("secret in report: %s %v", text, err)
	}
	changes, err := st.Changes(ctx, store.ChangeFilter{Plan: "u"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range changes {
		if strings.Contains(c.Error+c.Output, "s3cret") {
			t.Fatalf("secret in history: %+v", c)
		}
		found = found || strings.Contains(c.Error+c.Output, "bad credentials for (sensitive)")
	}
	if !found {
		t.Fatalf("failed update not recorded: %+v", changes)
	}
}

// Every change the engine records goes through runState.addChange or
// runState.commit, which scrub secrets: a direct store call would skip it.
func TestChangesOnlyThroughScrubber(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if !strings.Contains(line, "Store.Commit(") && !strings.Contains(line, "Store.AddChange(") {
				continue
			}
			wrapper := strings.Contains(line, "return r.e.Store.AddChange(context.WithoutCancel(ctx), c)") ||
				strings.Contains(line, "r.e.Store.Commit(context.WithoutCancel(ctx), r.plan, address, put, c)")
			if !wrapper || f != "engine.go" {
				t.Errorf("%s:%d records a change without scrubbing; use r.commit or r.addChange", f, i+1)
			}
		}
	}
}

// An import that fails echoing a secret: neither the report nor the
// returned error carries it.
func TestImportErrorScrubbed(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "i", `{"providers": {"mcpdtest": {"config": {"prefix": "${secret.token}"}}},
	  "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}}}`)
	rep, err := e.Import(ctx, "i", "f", "fail-import", nil)
	if err == nil {
		t.Fatal("import did not fail")
	}
	b, _ := json.Marshal(rep)
	for what, text := range map[string]string{"error": err.Error(), "report": string(b)} {
		if strings.Contains(text, "s3cret") {
			t.Fatalf("secret in %s: %s", what, text)
		}
	}
	if !strings.Contains(err.Error(), "bad credentials for (sensitive)") {
		t.Fatalf("error lost: %v", err)
	}
}

// A whole resource referenced: only its sensitive attributes are hidden
// from error text, not its ids and names.
func TestScrubWholeResourceOnlySensitive(t *testing.T) {
	r := &runState{
		values: map[string]cty.Value{"resource.db": cty.ObjectVal(map[string]cty.Value{
			"region": cty.StringVal("us-east-1"), "password": cty.StringVal("hunter22")})},
		sens:   map[string]map[string]bool{"resource.db": {"password": true}},
		blocks: map[string]*tfplugin.Block{},
	}
	if _, err := r.resolver(context.Background(), "")(Ref{Kind: "resource", Name: "db"}); err != nil {
		t.Fatal(err)
	}
	if got := r.scrub("db in us-east-1 refused hunter22"); got != "db in us-east-1 refused (sensitive)" {
		t.Fatalf("scrubbed: %q", got)
	}
}

// create_before_destroy records the replacement before deleting the old
// object, noting the old one as deposed: when that delete fails (or mcpd
// stops), the next apply deletes it.
func TestCreateBeforeDestroyDeposed(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	f1, f2 := filepath.Join(dir, "f1"), filepath.Join(dir, "f2")
	lc := map[string]any{"create_before_destroy": true}
	put(t, st, "d", lcSpec(t, map[string]map[string]any{"b": file(f1, "sticky", lc)}))
	mustApply(t, e, "d")
	put(t, st, "d", lcSpec(t, map[string]map[string]any{"b": file(f2, "new", lc)}))
	rep, _ := e.Execute(ctx, "d", Options{Action: ActionApply})
	if rep == nil || rep.Status != StatusFailed || !strings.Contains(node(rep, "resource.b").Error, "next apply tries again") {
		t.Fatalf("old delete should fail: %+v", rep)
	}
	r, err := st.GetResource(ctx, "d", "resource.b")
	if err != nil || !strings.Contains(r.State, f2) || !strings.Contains(r.Deposed, f1) {
		t.Fatalf("replacement not recorded with the old one deposed: %v %+v", err, r)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatal("old object gone though its delete failed")
	}
	// A plan says it is pending; once its delete can succeed, the next
	// apply deletes it and forgets it.
	if plan, _ := e.Execute(ctx, "d", Options{Action: ActionPlan}); !strings.Contains(node(plan, "resource.b").Diagnostics, "still to be deleted") {
		t.Fatalf("plan: %+v", node(plan, "resource.b"))
	}
	r.Deposed = strings.ReplaceAll(r.Deposed, "sticky", "loose")
	if err := st.PutResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Changed outside: the refresh before planning records new state with
	// nothing to apply, which must not write the cleared note back.
	if err := os.WriteFile(f2, []byte("new, edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustApply(t, e, "d")
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("deposed object not deleted: %v", err)
	}
	if r, _ := st.GetResource(ctx, "d", "resource.b"); r.Deposed != "" || !strings.Contains(r.State, f2) {
		t.Fatalf("after cleanup: %+v", r)
	}
}

// A refresh that finds the replacement gone keeps the row while it still
// tracks the object create_before_destroy replaced; the next apply
// deletes that object and creates the replacement again.
func TestRefreshKeepsDeposed(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	f1, f2 := filepath.Join(dir, "f1"), filepath.Join(dir, "f2")
	lc := map[string]any{"create_before_destroy": true}
	put(t, st, "d", lcSpec(t, map[string]map[string]any{"b": file(f1, "sticky", lc)}))
	mustApply(t, e, "d")
	put(t, st, "d", lcSpec(t, map[string]map[string]any{"b": file(f2, "new", lc)}))
	if rep, _ := e.Execute(ctx, "d", Options{Action: ActionApply}); rep == nil || rep.Status != StatusFailed {
		t.Fatalf("old delete should fail: %+v", rep)
	}
	if err := os.Remove(f2); err != nil {
		t.Fatal(err)
	}
	if rep, err := e.Execute(ctx, "d", Options{Action: ActionRefresh}); err != nil || rep.Status != StatusOK {
		t.Fatalf("refresh: %v %+v", err, rep)
	}
	r, err := st.GetResource(ctx, "d", "resource.b")
	if err != nil || !strings.Contains(r.Deposed, f1) {
		t.Fatalf("refresh dropped the deposed object: %v %+v", err, r)
	}
	r.Deposed = strings.ReplaceAll(r.Deposed, "sticky", "loose")
	if err := st.PutResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	mustApply(t, e, "d")
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("deposed object not deleted: %v", err)
	}
	if _, err := os.Stat(f2); err != nil {
		t.Fatalf("replacement not created again: %v", err)
	}
}

// A reference to a nested block holding a sensitive attribute is marked
// sensitive, and only that attribute is hidden from error text.
func TestNestedBlockRefSensitive(t *testing.T) {
	blk := &tfplugin.Block{BlockTypes: map[string]*tfplugin.NestedBlock{"conn": {Nesting: tfplugin.NestingSingle, Block: &tfplugin.Block{
		Attributes: map[string]*tfplugin.Attribute{"host": {Type: cty.String}, "password": {Type: cty.String, Sensitive: true}}}}}}
	r := &runState{
		values: map[string]cty.Value{"resource.db": cty.ObjectVal(map[string]cty.Value{"conn": cty.ObjectVal(map[string]cty.Value{
			"host": cty.StringVal("db.internal"), "password": cty.StringVal("hunter22")})})},
		sens:   map[string]map[string]bool{"resource.db": {}},
		blocks: map[string]*tfplugin.Block{"resource.db": blk},
	}
	v, err := r.resolver(context.Background(), "")(Ref{Kind: "resource", Name: "db", Path: []string{"conn"}})
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsMarked() {
		t.Fatal("block with a sensitive attribute not marked sensitive")
	}
	if got := r.scrub("db.internal refused hunter22"); got != "db.internal refused (sensitive)" {
		t.Fatalf("scrubbed: %q", got)
	}
}

// Commits are retried on a busy database, and only then.
func TestCommitBusyClassified(t *testing.T) {
	for msg, want := range map[string]bool{
		"database is locked (5) (SQLITE_BUSY)": true,
		"sqlite: SQLITE_BUSY":                  true,
		`plan "x": not found`:                  false,
		"UNIQUE constraint failed":             false,
	} {
		if got := busy(errors.New(msg)); got != want {
			t.Errorf("%q: busy=%v", msg, got)
		}
	}
}

// A swapped run that fails puts the old spec back; if that fails too
// (the old spec no longer passes the parser), the run says the plan kept
// the new spec instead of hiding it.
func TestSwapRollbackFailureReported(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	old := `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "` + f + `", "content": "a"}}}}`
	put(t, st, "s", old)
	if rep, err := e.Execute(ctx, "s", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("first apply: %v %+v", err, rep)
	}
	// The old spec can be read on the way out, not back in.
	st.ModulesOf = func(spec string) ([]string, error) {
		if spec == old {
			return nil, errors.New("plan spec: no longer readable")
		}
		return ModulesOf(spec)
	}
	next := strings.Replace(old, `"content": "a"`, `"content": "b"`, 1)
	rep, err := e.Execute(ctx, "s", Options{Action: ActionApply, Spec: []byte(next), SwapFrom: &old, Expect: map[string]string{"resource.f": store.ActionDelete}})
	if rep == nil || rep.Status == StatusOK || rep.Changed {
		t.Fatalf("refused run: %+v", rep)
	}
	if err == nil || !strings.Contains(err.Error(), "keeps the new spec") || !strings.Contains(strings.Join(rep.Errors, "\n"), "keeps the new spec") {
		t.Fatalf("rollback failure hidden: %v %+v", err, rep.Errors)
	}
	if p, _ := st.GetPlan(ctx, "s"); p.Spec != next {
		t.Fatalf("stored spec: %s", p.Spec)
	}
}
