package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

var testProvider string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcpd-engine")
	if err != nil {
		panic(err)
	}
	testProvider = filepath.Join(dir, "terraform-provider-mcpdtest")
	if out, err := exec.Command("go", "build", "-o", testProvider, "../testprovider").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// source starts real provider processes, once per plugin and config.
type source struct {
	mu     sync.Mutex
	starts int
	provs  []tfplugin.Interface
}

func (s *source) Acquire(ctx context.Context, plugin string, config func(*tfplugin.ProviderSchema) (cty.Value, error)) (tfplugin.Interface, store.Plugin, func(), error) {
	if plugin != "mcpdtest" {
		return nil, store.Plugin{}, nil, errors.New("no plugin " + plugin)
	}
	p, err := tfplugin.Start(ctx, testProvider, tfplugin.Options{})
	if err != nil {
		return nil, store.Plugin{}, nil, err
	}
	cfg, err := config(p.Schema())
	if err != nil {
		p.Close()
		return nil, store.Plugin{}, nil, err
	}
	if _, err := p.Validate(ctx, tfplugin.ValidateProvider, "", cfg); err != nil {
		p.Close()
		return nil, store.Plugin{}, nil, err
	}
	if _, err := p.Configure(ctx, cfg); err != nil {
		p.Close()
		return nil, store.Plugin{}, nil, err
	}
	s.mu.Lock()
	s.starts++
	s.provs = append(s.provs, p)
	s.mu.Unlock()
	return p, store.Plugin{Name: plugin}, func() {}, nil
}

func (s *source) close() {
	for _, p := range s.provs {
		p.Close()
	}
}

func setup(t *testing.T) (*Engine, *store.Store, *source) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.ModulesOf = ModulesOf
	src := &source{}
	t.Cleanup(func() { src.close(); st.Close() })
	secrets := map[string]string{"mcpdtest/prefix": "# ", "token": "s3cret"}
	e := &Engine{Store: st, Providers: src, Parallelism: 4, HistoryRuns: 50,
		Secret: func(_ context.Context, plugin, ref string) (string, error) {
			if v, ok := secrets[plugin+"/"+ref]; ok {
				return v, nil
			}
			if v, ok := secrets[ref]; ok {
				return v, nil
			}
			return "", errors.New("no secret " + ref)
		}}
	return e, st, src
}

func put(t *testing.T, st *store.Store, name, spec string) {
	t.Helper()
	if _, err := Parse([]byte(spec)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetPlan(context.Background(), name); err == nil {
		if err := st.UpdatePlan(context.Background(), store.Plan{Name: name, Spec: spec}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := st.CreatePlan(context.Background(), store.Plan{Name: name, Spec: spec}); err != nil {
		t.Fatal(err)
	}
}

func node(rep *Report, addr string) NodeResult {
	for _, n := range rep.Nodes {
		if n.Address == addr {
			return n
		}
	}
	return NodeResult{}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyDAGLifecycle(t *testing.T) {
	ctx := context.Background()
	e, st, src := setup(t)
	dir := t.TempDir()
	if _, err := st.PutEntry(ctx, store.Entry{Scope: "site", Key: "greeting", Value: `{"text":"hello"}`}, store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	spec := `{
	  "variables": {"dir": "` + dir + `"},
	  "providers": {"mcpdtest": {"config": {"prefix": "${secret.prefix}"}}},
	  "data": {"msg": {"type": "mcpdtest_echo", "config": {"input": "${context.site.greeting.text}"}}},
	  "resources": {
	    "a": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/a.txt", "content": "${data.msg.output}"}},
	    "b": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/b.txt", "content": "from ${resource.a.id}", "tags": {"t": "${secret.token}"}}},
	    "c": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/c.txt", "content": "independent"}},
	    "d": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/d.txt", "content": "last"}, "depends_on": ["resource.b", "resource.c"]}
	  },
	  "outputs": {"a_path": "${resource.a.id}", "written": "${resource.a.written}", "tags": "${resource.b.tags}"}
	}`
	put(t, st, "site", spec)

	// Plan: nothing written, data read, resources planned.
	rep, err := e.Execute(ctx, "site", Options{Action: ActionPlan})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("plan: %v %+v", err, rep)
	}
	if n := node(rep, "resource.a"); n.Action != store.ActionCreate || n.Status != StatusPlanned {
		t.Fatalf("plan a: %+v", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("plan wrote a file")
	}
	if rep.Summary != "plan: 4 create, 1 read" {
		t.Fatalf("summary %q", rep.Summary)
	}

	// Apply: one request, whole DAG.
	startsBefore := src.starts
	rep, err = e.Execute(ctx, "site", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("apply: %v %+v", err, rep)
	}
	if got := read(t, filepath.Join(dir, "a.txt")); got != "# echo: hello" {
		t.Fatalf("a.txt %q", got)
	}
	if got := read(t, filepath.Join(dir, "b.txt")); got != "# from "+filepath.Join(dir, "a.txt") {
		t.Fatalf("b.txt %q", got)
	}
	if rep.Outputs["a_path"] != filepath.Join(dir, "a.txt") || rep.Outputs["written"] != "# echo: hello" || rep.Outputs["tags"] != tfplugin.Sensitive {
		t.Fatalf("outputs %v", rep.Outputs)
	}
	if src.starts-startsBefore != 1 {
		t.Fatalf("provider started %d times in one run", src.starts-startsBefore)
	}

	// State is queryable without providers, with secrets redacted.
	views, _ := st.Views(ctx, "site")
	if len(views) != 5 {
		t.Fatalf("views %d", len(views))
	}
	b, _ := st.GetResource(ctx, "site", "resource.b")
	if strings.Contains(b.View, "s3cret") || !strings.Contains(b.View, tfplugin.Sensitive) || b.DependsOn[0] != "resource.a" {
		t.Fatalf("view leaks or deps missing: %s %v", b.View, b.DependsOn)
	}
	p, _ := st.GetPlan(ctx, "site")
	if p.Status != store.StatusApplied || p.Outputs["a_path"] == nil {
		t.Fatalf("plan record %+v", p)
	}
	runs, _ := st.Runs(ctx, "site", 0)
	if len(runs) != 2 || !strings.Contains(string(runs[0].Context), `"site.greeting"`) {
		t.Fatalf("runs %+v", runs)
	}
	if down, _ := st.Walk(ctx, "site", "resource.a", true); strings.Join(down, ",") != "resource.b,resource.d" {
		t.Fatalf("graph %v", down)
	}

	// Re-apply: no changes.
	rep, err = e.Execute(ctx, "site", Options{Action: ActionApply})
	if err != nil || node(rep, "resource.a").Action != store.ActionNoop {
		t.Fatalf("reapply: %v %+v", err, node(rep, "resource.a"))
	}

	// Change content (update), filename of c (replace), drop d (delete).
	spec2 := strings.Replace(spec, `"content": "independent"}`, `"content": "changed"}`, 1)
	spec2 = strings.Replace(spec2, `${var.dir}/c.txt`, `${var.dir}/c2.txt`, 1)
	spec2 = strings.Replace(spec2, `,
	    "d": {"type": "mcpdtest_file", "config": {"filename": "${var.dir}/d.txt", "content": "last"}, "depends_on": ["resource.b", "resource.c"]}`, "", 1)
	put(t, st, "site", spec2)
	rep, err = e.Execute(ctx, "site", Options{Action: ActionPlan})
	if err != nil || node(rep, "resource.c").Action != store.ActionReplace || node(rep, "resource.d").Action != store.ActionDelete {
		t.Fatalf("plan2: %v %+v", err, rep.Nodes)
	}
	rep, err = e.Execute(ctx, "site", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("apply2: %v %+v", err, rep)
	}
	if _, err := os.Stat(filepath.Join(dir, "c.txt")); !os.IsNotExist(err) {
		t.Fatal("old c not removed on replace")
	}
	if read(t, filepath.Join(dir, "c2.txt")) != "# changed" {
		t.Fatal("new c")
	}
	if _, err := os.Stat(filepath.Join(dir, "d.txt")); !os.IsNotExist(err) {
		t.Fatal("orphan d not deleted")
	}

	// Changes record before/after for every CRUD operation.
	cs, _ := st.Changes(ctx, store.ChangeFilter{Plan: "site", Address: "resource.c"})
	var actions []string
	for _, c := range cs {
		actions = append(actions, c.Action+"/"+c.Status)
	}
	if strings.Join(actions, ",") != "create/planned,create/ok,replace/planned,replace/ok" {
		t.Fatalf("c history %v", actions)
	}
	var after map[string]any
	if err := json.Unmarshal([]byte(cs[len(cs)-1].After), &after); err != nil || after["content"] != "changed" {
		t.Fatalf("after %s", cs[len(cs)-1].After)
	}

	// Refresh notices a file removed out of band.
	os.Remove(filepath.Join(dir, "c2.txt"))
	rep, err = e.Execute(ctx, "site", Options{Action: ActionRefresh})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("refresh: %v %+v", err, rep)
	}
	if _, err := st.GetResource(ctx, "site", "resource.c"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("refresh kept a deleted object")
	}

	// Destroy removes everything, dependents first.
	rep, err = e.Execute(ctx, "site", Options{Action: ActionDestroy})
	if err != nil || rep.Status != StatusOK {
		t.Fatalf("destroy: %v %+v", err, rep)
	}
	if left, _ := st.Views(ctx, "site"); len(left) != 0 {
		t.Fatalf("left %d", len(left))
	}
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s not destroyed", f)
		}
	}
	if p, _ := st.GetPlan(ctx, "site"); p.Status != store.StatusDestroyed {
		t.Fatal("status")
	}
}

func TestFailureSkipsOnlyDependents(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	put(t, st, "p", `{
	  "resources": {
	    "bad":   {"type": "mcpdtest_file", "config": {"filename": "/proc/nope/x", "content": "x"}},
	    "child": {"type": "mcpdtest_file", "config": {"filename": "`+dir+`/child", "content": "${resource.bad.id}"}},
	    "ok":    {"type": "mcpdtest_file", "config": {"filename": "`+dir+`/ok", "content": "fine"}}
	  }}`)
	rep, err := e.Execute(ctx, "p", Options{Action: ActionApply})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != StatusFailed || node(rep, "resource.bad").Status != StatusFailed ||
		node(rep, "resource.child").Status != StatusSkipped || node(rep, "resource.ok").Status != StatusOK {
		t.Fatalf("%+v", rep.Nodes)
	}
	if p, _ := st.GetPlan(ctx, "p"); p.Status != store.StatusFailed {
		t.Fatal("plan status")
	}
	cs, _ := st.Changes(ctx, store.ChangeFilter{Plan: "p", Address: "resource.bad"})
	if len(cs) != 1 || cs[0].Status != StatusFailed || cs[0].Error == "" {
		t.Fatalf("failed change %+v", cs)
	}
}

func TestExecuteErrors(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	if _, err := e.Execute(ctx, "none", Options{Action: ActionApply}); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, "none", Options{Action: "explode"}); err == nil {
		t.Fatal("bad action")
	}
	put(t, st, "v", `{"variables": {"a": 1}, "resources": {"x": {"type": "other_thing"}}}`)
	if _, err := e.Execute(ctx, "v", Options{Action: ActionApply, Variables: map[string]any{"zzz": 1}}); err == nil {
		t.Fatal("undeclared variable accepted")
	}
	rep, err := e.Execute(ctx, "v", Options{Action: ActionApply})
	if err != nil || rep.Status != StatusFailed || !strings.Contains(node(rep, "resource.x").Error, "no plugin other") {
		t.Fatalf("missing provider: %v %+v", err, rep)
	}
	if err := st.LockPlan(ctx, "v", 999); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, "v", Options{Action: ActionPlan}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("lock: %v", err)
	}
}

func TestRefreshRecreatesAndRequired(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := t.TempDir()
	put(t, st, "r", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+dir+`/f", "content": "x"}}}}`)
	if rep, err := e.Execute(ctx, "r", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	os.Remove(filepath.Join(dir, "f")) // deleted outside mcpd
	rep, err := e.Execute(ctx, "r", Options{Action: ActionApply})
	if err != nil || node(rep, "resource.f").Action != store.ActionCreate || read(t, filepath.Join(dir, "f")) != "x" {
		t.Fatalf("recreate: %v %+v", err, rep.Nodes)
	}
	// Without refresh the drift goes unnoticed.
	os.Remove(filepath.Join(dir, "f"))
	rep, _ = e.Execute(ctx, "r", Options{Action: ActionPlan, NoRefresh: true})
	if node(rep, "resource.f").Action != store.ActionNoop {
		t.Fatalf("no-refresh plan: %+v", rep.Nodes)
	}

	put(t, st, "req", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"content": "x"}}}}`)
	rep, _ = e.Execute(ctx, "req", Options{Action: ActionPlan})
	if n := node(rep, "resource.f"); n.Status != StatusFailed || !strings.Contains(n.Error, `"filename" is required`) {
		t.Fatalf("required: %+v", n)
	}
}

func TestNeedsReplace(t *testing.T) {
	prior := cty.ObjectVal(map[string]cty.Value{"a": cty.StringVal("x"), "b": cty.StringVal("y")})
	same := tfplugin.PlanResult{Planned: prior, RequiresReplace: [][]string{{"a"}}}
	if needsReplace(prior, same) {
		t.Fatal("unchanged path should not replace")
	}
	changed := tfplugin.PlanResult{Planned: cty.ObjectVal(map[string]cty.Value{"a": cty.StringVal("z"), "b": cty.StringVal("y")}), RequiresReplace: [][]string{{"a"}}}
	if !needsReplace(prior, changed) {
		t.Fatal("changed path should replace")
	}
	if needsReplace(cty.NullVal(prior.Type()), changed) {
		t.Fatal("create is not replace")
	}
	if v, fixed := unknownAsNull(cty.ObjectVal(map[string]cty.Value{"a": cty.UnknownVal(cty.String)})); !fixed || !v.GetAttr("a").IsNull() {
		t.Fatal("unknownAsNull")
	}
}

// When an object deleted outside mcpd cannot be created again, its
// record (and protection) is kept.
func TestRecreateFailureKeepsProtection(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	dir := filepath.Join(t.TempDir(), "d")
	put(t, st, "r", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+dir+`/f", "content": "x"}}}}`)
	if rep, err := e.Execute(ctx, "r", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	if err := st.SetProtected(ctx, "r", "resource.f", true); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "f"))
	os.Chmod(dir, 0o500) // the create will fail
	defer os.Chmod(dir, 0o700)
	if rep, _ := e.Execute(ctx, "r", Options{Action: ActionApply}); rep == nil || rep.Status == StatusOK {
		t.Fatalf("create into a read-only directory succeeded: %+v", rep)
	}
	r, err := st.GetResource(ctx, "r", "resource.f")
	if err != nil || !r.Protected {
		t.Fatalf("record or protection lost: %v %+v", err, r)
	}
}

// A refresh that changes only what the provider reads records the old
// and new values.
func TestRefreshHistoryBeforeAfter(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "r", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "x"}}}}`)
	if rep, err := e.Execute(ctx, "r", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	os.WriteFile(f, []byte("changed outside"), 0o644)
	if rep, err := e.Execute(ctx, "r", Options{Action: ActionApply}); err != nil || rep.Status != StatusOK {
		t.Fatalf("%v %+v", err, rep)
	}
	cs, _ := st.Changes(ctx, store.ChangeFilter{Plan: "r", Address: "resource.f"})
	var read *store.Change
	for i := range cs {
		if cs[i].Action == store.ActionRead {
			read = &cs[i]
		}
	}
	if read == nil {
		t.Fatalf("no refresh recorded: %+v", cs)
	}
	if string(read.Before) == string(read.After) || !strings.Contains(string(read.After), "changed outside") {
		t.Fatalf("before %s after %s", read.Before, read.After)
	}
}

// Output types are checked after apply.
func TestOutputType(t *testing.T) {
	ctx := context.Background()
	e, st, _ := setup(t)
	f := filepath.Join(t.TempDir(), "f")
	put(t, st, "o", `{"resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "`+f+`", "content": "12"}}},
	  "outputs": {"n": {"value": "${resource.f.content}", "type": "number"}, "bad": {"value": "${resource.f.id}", "type": "number"}}}`)
	rep, err := e.Execute(ctx, "o", Options{Action: ActionApply})
	if err != nil || rep.Status == StatusOK || !strings.Contains(strings.Join(rep.Errors, " "), "output bad") {
		t.Fatalf("bad output type accepted: %v %+v", err, rep)
	}
	if n, ok := rep.Outputs["n"].(int64); !ok || n != 12 {
		t.Fatalf("number output not converted: %#v", rep.Outputs["n"])
	}
}

// Misspelled or malformed references are reported by validation wherever
// they appear, not found halfway through an apply.
func TestValidateReportsBadRefs(t *testing.T) {
	for name, spec := range map[string]string{
		"provider var":   `{"variables": {"region": "x"}, "providers": {"mcpdtest": {"config": {"prefix": "${var.regoin}"}}}, "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "/tmp/x", "content": "a"}}}}`,
		"provider bad":   `{"providers": {"mcpdtest": {"config": {"prefix": "${nope}"}}}, "resources": {"f": {"type": "mcpdtest_file", "config": {"filename": "/tmp/x", "content": "a"}}}}`,
		"module input":   `{"modules": {"m": {"plan": "child", "inputs": {"x": "${resorce.page.id}"}}}}`,
		"output kind":    `{"resources": {"page": {"type": "mcpdtest_file", "config": {"filename": "/tmp/x", "content": "a"}}}, "outputs": {"id": {"value": "${resorce.page.id}"}}}`,
		"output no attr": `{"outputs": {"id": {"value": "${module.m}"}}}`,
	} {
		s, err := Parse([]byte(spec))
		if err == nil {
			err = s.Validate()
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
