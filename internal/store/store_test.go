package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.ModulesOf, s.MigrateSpec = fakeModules, fakeMigrate
	return s
}

// testModules stands in for the engine's spec parser in store tests,
// which may not import the engine: specs registered here use the listed
// modules, any other spec uses none.
var (
	testModulesMu sync.Mutex
	testModules   = map[string][]string{}
)

func usesSpec(mods ...string) string {
	spec := "uses:" + strings.Join(mods, ",")
	testModulesMu.Lock()
	testModules[spec] = mods
	testModulesMu.Unlock()
	return spec
}

// fakeMigrate stands in for engine.MigrateSpec: "old:X" was saved by an
// older parser and is rewritten as X; "unreadable" can't be migrated.
func fakeMigrate(spec string) (string, bool, error) {
	if spec == "unreadable" {
		return "", false, errors.New("plan spec: unreadable")
	}
	if x, ok := strings.CutPrefix(spec, "old:"); ok {
		return x, true, nil
	}
	return spec, false, nil
}

func fakeModules(spec string) ([]string, error) {
	if spec == "unreadable" {
		return nil, errors.New("plan spec: unreadable")
	}
	testModulesMu.Lock()
	defer testModulesMu.Unlock()
	return testModules[spec], nil
}

func TestPlugins(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	p := Plugin{Name: "local", Kind: KindTerraform, Source: "hashicorp/terraform-provider-local", Version: "v2.5.0",
		Path: "/x", Args: []string{"-a"}, Env: map[string]string{"K": "secret:k"}, Config: map[string]any{"x": "y"}, Enabled: true}
	if err := s.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPlugin(ctx, Plugin{Name: "gh", Kind: KindMCP, URL: "http://x"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPlugin(ctx, "local")
	if err != nil || got.Env["K"] != "secret:k" || got.Args[0] != "-a" || got.Config["x"] != "y" || !got.Enabled || got.InstalledAt.IsZero() {
		t.Fatalf("got %+v, %v", got, err)
	}
	p.Version = "v2.6.0"
	if err := s.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetPlugin(ctx, "local"); got.Version != "v2.6.0" {
		t.Fatalf("update lost: %+v", got)
	}
	all, _ := s.ListPlugins(ctx, "", "")
	tf, _ := s.ListPlugins(ctx, KindTerraform, "")
	q, _ := s.ListPlugins(ctx, "", "hashicorp")
	pct, _ := s.ListPlugins(ctx, "", "%")
	if len(all) != 2 || len(tf) != 1 || len(q) != 1 || len(pct) != 0 {
		t.Fatalf("list: %d %d %d %d", len(all), len(tf), len(q), len(pct))
	}
	if err := s.PutSecret(ctx, "local", "tok", []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePlugin(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SealedSecret(ctx, "local", "tok"); !errors.Is(err, ErrNotFound) {
		t.Fatal("scoped secret survived plugin delete")
	}
	if _, err := s.GetPlugin(ctx, "local"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.DeletePlugin(ctx, "local"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSecrets(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.PutSecret(ctx, "", "a", []byte("1"), "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(ctx, "", "a", []byte("2"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(ctx, "p", "b", []byte("3"), ""); err != nil {
		t.Fatal(err)
	}
	v, err := s.SealedSecret(ctx, "", "a")
	if err != nil || string(v) != "2" {
		t.Fatalf("got %q %v", v, err)
	}
	g, _ := s.ListSecrets(ctx, "", false)
	all, _ := s.ListSecrets(ctx, "", true)
	if len(g) != 1 || g[0].Description != "first" || g[0].Value != nil || len(all) != 2 {
		t.Fatalf("list: %+v %d", g, len(all))
	}
	if err := s.DeleteSecret(ctx, "p", "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSecret(ctx, "p", "b"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestPlansResourcesRunsChanges(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "web", Description: "site", Spec: `{"resources":[]}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePlan(ctx, Plan{Name: "web", Spec: "{}"}); err == nil {
		t.Fatal("duplicate plan accepted")
	}
	if err := s.UpdatePlan(ctx, Plan{Name: "web", Description: "new", Spec: `{"x":1}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePlan(ctx, Plan{Name: "nope"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.SetPlanStatus(ctx, "web", StatusApplied); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlanOutputs(ctx, "web", map[string]any{"url": "http://x"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetPlan(ctx, "web")
	if err != nil || p.Status != StatusApplied || p.Description != "new" || p.Outputs["url"] != "http://x" {
		t.Fatalf("got %+v %v", p, err)
	}
	if out, _ := s.PlanOutputs(ctx, "web"); out["url"] != "http://x" {
		t.Fatal("outputs")
	}
	if hits, _ := s.SearchPlans(ctx, "x", ""); len(hits) != 1 {
		t.Fatal("search")
	}
	if hits, _ := s.SearchPlans(ctx, "", StatusDraft); len(hits) != 0 {
		t.Fatal("status filter")
	}

	r := Resource{Plan: "web", Address: "local_file.a", Plugin: "local", Type: "local_file", State: `{"id":"1"}`}
	if err := s.PutResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.State = `{"id":"2"}`
	if err := s.PutResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	rs, _ := s.Resources(ctx, "web")
	if len(rs) != 1 || rs[0].State != `{"id":"2"}` {
		t.Fatalf("resources %+v", rs)
	}

	id, err := s.StartRun(ctx, "web", "apply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChange(ctx, Change{Run: id, Plan: "web", Address: "local_file.a", Action: ActionCreate, Status: "ok",
		After: JSON(`{"id":"2"}`), Output: "created"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, id, "ok", "1 created", "log", `{"_.k":{"version":1}}`); err != nil {
		t.Fatal(err)
	}
	run, err := s.GetRun(ctx, id)
	if err != nil || run.Status != "ok" || run.FinishedAt.IsZero() {
		t.Fatalf("run %+v %v", run, err)
	}
	runs, _ := s.Runs(ctx, "web", 0)
	cs, _ := s.Changes(ctx, ChangeFilter{Plan: "web", Run: id, Address: "local_file.a"})
	if len(runs) != 1 || len(cs) != 1 || string(cs[0].Before) != "null" || string(cs[0].After) != `{"id":"2"}` {
		t.Fatalf("runs %+v changes %+v", runs, cs)
	}

	if err := s.DeleteResource(ctx, "web", "local_file.a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteResource(ctx, "web", "local_file.a"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.DeletePlan(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if cs, _ := s.Changes(ctx, ChangeFilter{Plan: "web"}); len(cs) != 0 {
		t.Fatal("changes survived plan delete")
	}
	if _, err := s.GetPlan(ctx, "web"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.GetRun(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, 999, "", "", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestOpenTwice(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.db")
	a, err := Open(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := a.PutSecret(context.Background(), "", "x", []byte("1"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SealedSecret(context.Background(), "", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), filepath.Join(t.TempDir(), "no", "dir", "x.db")); err == nil {
		t.Fatal("expected error for missing dir")
	}
}

func TestDialect(t *testing.T) {
	if _, err := Open(context.Background(), "sqlite://"+filepath.Join(t.TempDir(), "u.db")); err != nil {
		t.Fatal(err)
	}
	_, err := Open(context.Background(), "postgres://u:pw@host/db")
	if err == nil || strings.Contains(err.Error(), "pw") {
		t.Fatalf("want redacted unsupported error, got %v", err)
	}
	if redact("plain.db") != "plain.db" {
		t.Fatal("redact changed a path")
	}
}

func TestCommitAndLock(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	r := &Resource{Plan: "p", Address: "resource.a", Kind: NodeResource, Plugin: "x", Type: "t", State: `{"s":1}`, View: `{"s":1}`, DependsOn: []string{"data.b"}}
	if err := s.Commit(ctx, "p", "resource.a", r, Change{Plan: "p", Address: "resource.a", Action: ActionCreate, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetResource(ctx, "p", "resource.a")
	if err != nil || got.DependsOn[0] != "data.b" || got.View != `{"s":1}` {
		t.Fatalf("%+v %v", got, err)
	}
	if err := s.Commit(ctx, "p", "resource.a", nil, Change{Plan: "p", Address: "resource.a", Action: ActionDelete, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetResource(ctx, "p", "resource.a"); !errors.Is(err, ErrNotFound) {
		t.Fatal("not deleted")
	}
	if cs, _ := s.Changes(ctx, ChangeFilter{Plan: "p"}); len(cs) != 2 {
		t.Fatal("changes")
	}
	if err := s.LockPlan(ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", 2); err == nil || !strings.Contains(err.Error(), "locked by run 1") {
		t.Fatalf("second lock: %v", err)
	}
	if err := s.UnlockPlan(ctx, "p", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", 2); err == nil {
		t.Fatal("wrong run unlocked")
	}
	if err := s.UnlockPlan(ctx, "p", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", 3); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "none", 3); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestEdgesWalk(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	// c -> b -> a, d -> a
	err := s.SetEdges(ctx, "p", []Edge{
		{From: "resource.b", To: "resource.a", Kind: EdgeReference},
		{From: "resource.c", To: "resource.b", Kind: EdgeDependsOn},
		{From: "data.d", To: "resource.a", Kind: EdgeReference},
	})
	if err != nil {
		t.Fatal(err)
	}
	down, err := s.Walk(ctx, "p", "resource.a", true)
	if err != nil || strings.Join(down, ",") != "data.d,resource.b,resource.c" {
		t.Fatalf("downstream %v %v", down, err)
	}
	up, err := s.Walk(ctx, "p", "resource.c", false)
	if err != nil || strings.Join(up, ",") != "resource.a,resource.b" {
		t.Fatalf("upstream %v %v", up, err)
	}
	es, _ := s.Edges(ctx, "p")
	if len(es) != 3 || es[0].Plan != "p" {
		t.Fatalf("edges %+v", es)
	}
	if err := s.SetEdges(ctx, "p", nil); err != nil {
		t.Fatal(err)
	}
	if es, _ := s.Edges(ctx, "p"); len(es) != 0 {
		t.Fatal("edges not cleared")
	}
}

func TestContextEntries(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	e, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"us-east-1"`, Description: "default", Author: "agent"}, PutOptions{IfVersion: -1})
	if err != nil || e.Version != 1 {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"x"`}, PutOptions{IfVersion: -1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("create-only: %v", err)
	}
	if _, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"x"`}, PutOptions{IfVersion: 7}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	e, err = s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"eu-west-1"`}, PutOptions{IfVersion: 1})
	if err != nil || e.Version != 2 || e.Description != "default" {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := s.PutEntry(ctx, Entry{Key: "owner", Value: `{"team":"ops"}`}, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GetEntry(ctx, "", "owner"); err != nil || g.Scope != GlobalScope {
		t.Fatalf("%+v %v", g, err)
	}
	all, _ := s.ListEntries(ctx, "", "")
	aws, _ := s.ListEntries(ctx, "aws", "")
	ops, _ := s.ListEntries(ctx, "", "ops")
	if len(all) != 2 || len(aws) != 1 || len(ops) != 1 {
		t.Fatalf("%d %d %d", len(all), len(aws), len(ops))
	}

	// Locking.
	lock := true
	if _, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"eu-west-1"`}, PutOptions{Lock: &lock}); err == nil {
		t.Fatal("agent locked an entry")
	}
	if _, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"eu-west-1"`, Author: "cli"}, PutOptions{Human: true, Lock: &lock}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"x"`}, PutOptions{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("locked write: %v", err)
	}
	if err := s.DeleteEntry(ctx, "aws", "region", "agent", false); !errors.Is(err, ErrLocked) {
		t.Fatalf("locked delete: %v", err)
	}
	if e, err := s.PutEntry(ctx, Entry{Scope: "aws", Key: "region", Value: `"y"`}, PutOptions{Human: true}); err != nil || !e.Locked {
		t.Fatalf("human write should keep lock: %+v %v", e, err)
	}

	// Hygiene.
	if _, err := s.PutEntry(ctx, Entry{Key: "k", Value: `"AKIAABCDEFGHIJKLMNOP"`}, PutOptions{}); err == nil {
		t.Fatal("credential accepted")
	}
	if _, err := s.PutEntry(ctx, Entry{Key: "k", Value: JSON(`"` + strings.Repeat("a", MaxEntrySize) + `"`)}, PutOptions{}); err == nil {
		t.Fatal("oversized value accepted")
	}

	// History.
	if err := s.DeleteEntry(ctx, "", "owner", "agent", false); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEntry(ctx, "", "owner", "agent", false); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	h, _ := s.EntryHistory(ctx, "aws", "region", 0)
	if len(h) != 4 || h[0].Version != 4 || string(h[len(h)-1].Value) != `"us-east-1"` || h[len(h)-1].Author != "agent" {
		t.Fatalf("history %+v", h)
	}
	if h, _ := s.EntryHistory(ctx, "", "owner", 0); len(h) != 2 || h[0].Value != "null" {
		t.Fatalf("delete history %+v", h)
	}
}

func TestPruneAndViews(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for i := 0; i < 5; i++ {
		id, err := s.StartRun(ctx, "p", "apply")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddChange(ctx, Change{Run: id, Plan: "p", Address: "resource.a", Action: ActionCreate, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, id, "ok", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutEntry(ctx, Entry{Key: "k", Value: JSON(fmt.Sprint(i))}, PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.StartRun(ctx, "q", "apply"); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	runs, _ := s.Runs(ctx, "p", 0)
	cs, _ := s.Changes(ctx, ChangeFilter{Plan: "p"})
	q, _ := s.Runs(ctx, "q", 0)
	h, _ := s.EntryHistory(ctx, "", "k", 0)
	if len(runs) != 2 || len(cs) != 2 || len(q) != 1 || len(h) != 2 || runs[0].ID < runs[1].ID {
		t.Fatalf("runs %d changes %d q %d history %d", len(runs), len(cs), len(q), len(h))
	}
	if err := s.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutResource(ctx, Resource{Plan: "p", Address: "resource.a", Plugin: "x", Type: "t", State: `{"big":1}`, View: `{"v":1}`, Private: []byte("p")}); err != nil {
		t.Fatal(err)
	}
	vs, err := s.Views(ctx, "p")
	if err != nil || len(vs) != 1 || vs[0].State != "" || vs[0].Private != nil || vs[0].View != `{"v":1}` {
		t.Fatalf("views %+v %v", vs, err)
	}
}

// Daemon startup reclaims runs whose process is gone, and leaves runs
// that other live processes own alone.
func TestInterruptedOnlyDeadRuns(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, n := range []string{"live", "dead", "stale"} {
		if err := s.CreatePlan(ctx, Plan{Name: n, Spec: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	live, _ := s.StartRun(ctx, "live", "apply") // this process: alive
	dead, _ := s.StartRun(ctx, "dead", "apply")
	stale, _ := s.StartRun(ctx, "stale", "apply")
	for p, r := range map[string]int64{"live": live, "dead": dead, "stale": stale} {
		if err := s.LockPlan(ctx, p, r); err != nil {
			t.Fatal(err)
		}
	}
	// A process that has exited.
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	s.with(ctx).Model(&Run{}).Where("id = ?", dead).Update("pid", cmd.Process.Pid)
	// Another host's run that stopped sending heartbeats.
	s.with(ctx).Model(&Run{}).Where("id = ?", stale).Updates(map[string]any{"host": "elsewhere", "heartbeat_at": time.Now().Add(-time.Hour)})

	n, err := s.Interrupted(ctx)
	if err != nil || n != 2 {
		t.Fatalf("interrupted %d %v", n, err)
	}
	for p, want := range map[string]int64{"live": live, "dead": 0, "stale": 0} {
		if got, _ := s.GetPlan(ctx, p); got.LockedBy != want {
			t.Errorf("%s locked by %d, want %d", p, got.LockedBy, want)
		}
	}
	if r, _ := s.GetRun(ctx, live); r.Status != "running" {
		t.Fatalf("live run %s", r.Status)
	}
	if err := s.Heartbeat(ctx, live); err != nil {
		t.Fatal(err)
	}
	// A live local run with a stale heartbeat (suspended) is not reclaimed.
	s.with(ctx).Model(&Run{}).Where("id = ?", live).Update("heartbeat_at", time.Now().Add(-time.Hour))
	if n, _ := s.Interrupted(ctx); n != 0 {
		t.Fatalf("suspended local run reclaimed")
	}
	// A reclaimed run learns it from its heartbeat, and finishing keeps
	// the interrupted status.
	if err := s.Heartbeat(ctx, stale); !errors.Is(err, ErrRunLost) {
		t.Fatalf("heartbeat of a reclaimed run: %v", err)
	}
	if err := s.FinishRun(ctx, stale, "ok", "done", "", ""); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, stale); r.Status != "interrupted" {
		t.Fatalf("finish overwrote interrupted: %s", r.Status)
	}
}

// Changes outside runs (host operations) are pruned per object too.
func TestPruneAudit(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for i := 0; i < 3*AuditPerRun; i++ {
		for _, addr := range []string{"resource.web", "resource.db"} {
			if _, err := s.AddChange(ctx, Change{Plan: "hosts", Address: addr, Action: "exec", Status: "ok", Output: fmt.Sprint(i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Prune(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"resource.web", "resource.db"} {
		cs, _ := s.Changes(ctx, ChangeFilter{Plan: "hosts", Address: addr})
		if len(cs) != AuditPerRun {
			t.Fatalf("%s: %d changes kept", addr, len(cs))
		}
		for _, c := range cs {
			if c.Output == "0" {
				t.Fatal("oldest kept, newest dropped")
			}
		}
	}
}

// A placeholder plan is deleted only while it is still an unused
// placeholder.
func TestDeletePlaceholder(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for name, prep := range map[string]func(){
		"locked": func() { s.LockPlan(ctx, "locked", 1) },
		"filled": func() { s.UpdatePlan(ctx, Plan{Name: "filled", Spec: `{"resources":{}}`}) },
		"used": func() {
			s.PutResource(ctx, Resource{Plan: "used", Address: "resource.a", Plugin: "x", Type: "t", State: "{}"})
		},
		"free": func() {},
	} {
		if err := s.CreatePlan(ctx, Plan{Name: name, Spec: "{}"}); err != nil {
			t.Fatal(err)
		}
		prep()
		if err := s.DeletePlaceholder(ctx, name); err != nil {
			t.Fatal(err)
		}
		_, err := s.GetPlan(ctx, name)
		if gone := err != nil; gone != (name == "free") {
			t.Errorf("%s: deleted=%v", name, gone)
		}
	}
}

// A PID alone does not identify a run's process: reuse, other PID
// namespaces and reboots are told apart.
func TestInterruptedProcessIdentity(t *testing.T) {
	if self.Boot == "" || self.PidNS == "" || self.Start == 0 {
		t.Skip("no /proc process identity here")
	}
	s := open(t)
	ctx := context.Background()
	cases := map[string]struct {
		set  map[string]any
		gone bool
	}{
		// A previous incarnation with this process's PID (container PID 1).
		"reused": {map[string]any{"proc_start": self.Start - 1}, true},
		// A live CLI in another PID namespace: no PID here, fresh heartbeat.
		"otherns": {map[string]any{"pid_ns": "pid:[1]", "pid": 999999}, false},
		// The machine rebooted since the run started.
		"rebooted": {map[string]any{"boot": "another-boot"}, true},
		// This very process: alive.
		"self": {map[string]any{}, false},
	}
	ids := map[string]int64{}
	for name, c := range cases {
		if err := s.CreatePlan(ctx, Plan{Name: name, Spec: "{}"}); err != nil {
			t.Fatal(err)
		}
		id, _ := s.StartRun(ctx, name, "apply")
		_ = s.LockPlan(ctx, name, id)
		s.with(ctx).Model(&Run{}).Where("id = ?", id).Updates(c.set)
		ids[name] = id
	}
	if _, err := s.Interrupted(ctx); err != nil {
		t.Fatal(err)
	}
	for name, c := range cases {
		r, _ := s.GetRun(ctx, ids[name])
		if gone := r.Status == "interrupted"; gone != c.gone {
			t.Errorf("%s: interrupted=%v, want %v", name, gone, c.gone)
		}
	}
}

// Without a boot id (no /proc), a run whose PID no longer exists is
// dead; one whose PID exists is left to the heartbeat.
func TestLivenessWithoutProc(t *testing.T) {
	saved := self
	self = procID{}
	defer func() { self = saved }()
	host := hostname()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Skip("no true(1)")
	}
	if alive, known := liveness(Run{Host: host, PID: gone.Process.Pid}, host); alive || !known {
		t.Fatalf("exited PID: alive %v known %v", alive, known)
	}
	if alive, known := liveness(Run{Host: host, PID: os.Getpid()}, host); alive || known {
		t.Fatalf("existing PID: alive %v known %v", alive, known)
	}
}

// Only "no such process" means gone: access denied (a live elevated or
// other user's process on Windows) leaves it to the heartbeat.
func TestNoProcessClassification(t *testing.T) {
	denied := &os.SyscallError{Syscall: "OpenProcess", Err: syscall.Errno(5)} // ERROR_ACCESS_DENIED
	if noProcess(denied) || noProcess(syscall.EPERM) || noProcess(nil) {
		t.Fatal("a live process counted as gone")
	}
	if !noProcess(&os.SyscallError{Syscall: "OpenProcess", Err: errNoSuchProcess.(syscall.Errno)}) || !noProcess(os.ErrProcessDone) {
		t.Fatal("a missing process not counted as gone")
	}
}

// The database and its side files are owner-only, whatever the umask, and
// an existing looser file is tightened.
func TestDatabasePrivate(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	dir := t.TempDir()
	path := dir + "/mcpd.db"
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.ModulesOf = fakeModules
	if err := s.CreatePlan(context.Background(), Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o007 != 0 {
			t.Fatalf("%s is %o", p, fi.Mode().Perm())
		}
	}
	s.Close()

	// A new database is owner-only.
	fresh := dir + "/fresh.db"
	fs, err := Open(context.Background(), fresh)
	if err != nil {
		t.Fatal(err)
	}
	fs.Close()
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o600 {
		t.Fatalf("new database is %o", fi.Mode().Perm())
	}
	// A group-shared database keeps its group access.
	shared := dir + "/shared.db"
	if err := os.WriteFile(shared, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(shared, 0o660)
	ss, err := Open(context.Background(), shared)
	if err != nil {
		t.Fatal(err)
	}
	ss.Close()
	if fi, _ := os.Stat(shared); fi.Mode().Perm() != 0o660 {
		t.Fatalf("shared database is %o", fi.Mode().Perm())
	}
}

// A database on a read-only file opens (read-only), as before.
func TestDatabaseReadOnlyFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	path := t.TempDir() + "/ro.db"
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, p := range []string{path + "-wal", path + "-shm"} {
		_ = os.Remove(p)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := private(path); err != nil {
		t.Fatalf("read-only database refused: %v", err)
	}
}

// Paths with URI characters open the file named, and a query in the dsn
// is kept alongside mcpd's own settings.
func TestDatabasePathEscaping(t *testing.T) {
	// A plain path keeps every character, '?' included.
	odd := t.TempDir() + "/C#/100%25 x?y"
	if err := os.MkdirAll(odd, 0o700); err != nil {
		t.Fatal(err)
	}
	ps, err := Open(context.Background(), odd+"/mcpd.db")
	if err != nil {
		t.Fatal(err)
	}
	ps.Close()
	if _, err := os.Stat(odd + "/mcpd.db"); err != nil {
		t.Fatalf("plain path: %v", err)
	}
	dir := t.TempDir() + "/C#/100%25 x"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := dir + "/mcpd.db"
	s, err := Open(context.Background(), "sqlite://"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	s.db.Raw("PRAGMA journal_mode").Scan(&mode)
	var fk int
	s.db.Raw("PRAGMA foreign_keys").Scan(&fk)
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not at the path given: %v", err)
	}
	if mode != "wal" || fk != 1 {
		t.Fatalf("journal_mode %q foreign_keys %d", mode, fk)
	}
}

// History keeps the latest changes, in time order, and says when older
// ones were left out.
func TestHistoryLatest(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.CreatePlan(ctx, Plan{Name: "h", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := s.AddChange(ctx, Change{Plan: "h", Run: int64(i), Address: "resource.a", Action: "update", Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	cs, more, err := s.History(ctx, ChangeFilter{Plan: "h", Limit: 3})
	if err != nil || !more || len(cs) != 3 || cs[0].Run != 3 || cs[2].Run != 5 {
		t.Fatalf("%v more=%v %+v", err, more, cs)
	}
	if _, more, _ := s.History(ctx, ChangeFilter{Plan: "h", Limit: 5}); more {
		t.Fatal("more with everything shown")
	}
}

// Changes returns the latest changes, not the oldest.
func TestChangesLatest(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.CreatePlan(ctx, Plan{Name: "h", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		_, _ = s.AddChange(ctx, Change{Plan: "h", Run: int64(i), Address: "resource.a", Action: "update", Status: "ok"})
	}
	if cs, err := s.Changes(ctx, ChangeFilter{Plan: "h", Limit: 2}); err != nil || len(cs) != 2 || cs[1].Run != 5 {
		t.Fatalf("%v %+v", err, cs)
	}
}

// Every secret and plugin change bumps the settings counter, which other
// processes read to notice it.
func TestSettingsEpoch(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	last, err := s.SettingsEpoch(ctx)
	if err != nil || last != 0 {
		t.Fatal(last, err)
	}
	step := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		e, err := s.SettingsEpoch(ctx)
		if err != nil || e <= last {
			t.Fatalf("%s did not bump the counter: %d -> %d %v", what, last, e, err)
		}
		last = e
	}
	step("put secret", s.PutSecret(ctx, "", "a", []byte("x"), ""))
	step("rotate secret", s.PutSecret(ctx, "", "a", []byte("y"), ""))
	step("delete secret", s.DeleteSecret(ctx, "", "a"))
	step("put plugin", s.PutPlugin(ctx, Plugin{Name: "p", Kind: KindMCP}))
	step("delete plugin", s.DeletePlugin(ctx, "p"))
	// A failed delete changes nothing.
	if err := s.DeleteSecret(ctx, "", "a"); err == nil {
		t.Fatal("deleted twice")
	}
	if e, _ := s.SettingsEpoch(ctx); e != last {
		t.Fatal("failed delete bumped the counter")
	}
}

// A plan being run cannot be deleted, and state is never recorded for a
// plan that is gone; the managed count and the delete are one step.
func TestDeletePlanRespectsLock(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePlan(ctx, "p"); !errors.Is(err, ErrPlanLocked) {
		t.Fatalf("deleted a locked plan: %v", err)
	}
	if _, err := s.DeleteUnmanagedPlan(ctx, "p", true); !errors.Is(err, ErrPlanLocked) {
		t.Fatalf("force-deleted a locked plan: %v", err)
	}
	put := &Resource{Plan: "p", Address: "resource.a", Kind: NodeResource, Type: "t", State: "{}"}
	if err := s.Commit(ctx, "p", "resource.a", put, Change{Plan: "p", Address: "resource.a", Action: ActionCreate}); err != nil {
		t.Fatal(err)
	}
	if err := s.UnlockPlan(ctx, "p", 7); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteUnmanagedPlan(ctx, "p", false); !errors.Is(err, ErrPlanManages) || n != 1 {
		t.Fatalf("deleted a plan managing resources: %d %v", n, err)
	}
	if n, err := s.DeleteUnmanagedPlan(ctx, "p", true); err != nil || n != 1 {
		t.Fatalf("force delete: %d %v", n, err)
	}
	if err := s.Commit(ctx, "p", "resource.b", &Resource{Plan: "p", Address: "resource.b", Kind: NodeResource, Type: "t", State: "{}"},
		Change{Plan: "p", Address: "resource.b", Action: ActionCreate}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("committed state for a deleted plan: %v", err)
	}
	if res, _ := s.Resources(ctx, "p"); len(res) != 0 {
		t.Fatal("stray rows")
	}
}

// Every spec write bumps the version, so if_version catches a resource
// change that swapped the spec in between.
func TestSpecSwapsBumpVersion(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: `{"a":1}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.SwapSpec(ctx, "p", `{"a":1}`, `{"a":2}`); err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.SwapSpecLocked(ctx, "p", 7, `{"a":2}`, `{"a":3}`); err != nil {
		t.Fatal(err)
	}
	s.UnlockPlan(ctx, "p", 7)
	if p, _ := s.GetPlan(ctx, "p"); p.Version != 3 {
		t.Fatalf("version %d after two swaps", p.Version)
	}
	if err := s.UpdatePlanIf(ctx, Plan{Name: "p", Spec: `{"a":"stale"}`}, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save after swaps: %v", err)
	}
}

// plan unlock refuses a live run's lock unless forced, and then marks
// that run interrupted so its heartbeat stops it; a dead run's lock is
// taken back by the next LockPlan.
func TestUnlockLiveness(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: `{}`}); err != nil {
		t.Fatal(err)
	}
	live, err := s.StartRun(ctx, "p", "apply")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", live); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Unlock(ctx, "p", false); !errors.Is(err, ErrRunAlive) {
		t.Fatalf("live lock released: %v", err)
	}
	other, _ := s.StartRun(ctx, "p", "apply")
	if err := s.LockPlan(ctx, "p", other); !errors.Is(err, ErrPlanLocked) {
		t.Fatalf("live lock taken: %v", err)
	}
	if run, err := s.Unlock(ctx, "p", true); err != nil || run != live {
		t.Fatalf("force: %d %v", run, err)
	}
	if err := s.Heartbeat(ctx, live); !errors.Is(err, ErrRunLost) {
		t.Fatalf("forced-out run not told to stop: %v", err)
	}

	// A run whose process is gone (another host, no heartbeat): its lock
	// is taken back by the next LockPlan, and it is marked interrupted.
	dead, _ := s.StartRun(ctx, "p", "apply")
	if err := s.LockPlan(ctx, "p", dead); err != nil {
		t.Fatal(err)
	}
	s.db.Model(&Run{}).Where("id = ?", dead).Updates(map[string]any{"host": "gone.example", "heartbeat_at": time.Now().Add(-time.Hour)})
	if err := s.LockPlan(ctx, "p", other); err != nil {
		t.Fatalf("dead lock not reclaimed: %v", err)
	}
	if r, _ := s.GetRun(ctx, dead); r.Status != "interrupted" {
		t.Fatalf("dead run status %q", r.Status)
	}
}

// RenamePlugin writes the secret copies, the new record and the removal
// of the old one together: when any part fails, none of it is written.
func TestRenamePluginAtomic(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, n := range []string{"a", "b"} {
		if err := s.PutPlugin(ctx, Plugin{Name: n, Kind: KindMCP, URL: "https://" + n + ".example/mcp"}); err != nil {
			t.Fatal(err)
		}
	}
	err := s.RenamePlugin(ctx, "a", Plugin{Kind: KindMCP, URL: "https://a.example/mcp"}, "b", []Secret{{Name: "tok", Value: []byte("sealed")}})
	if err == nil {
		t.Fatal("rename onto an existing record succeeded")
	}
	if secs, _ := s.ListSecrets(ctx, "b", false); len(secs) != 0 {
		t.Fatalf("secret copies left after a failed rename: %v", secs)
	}
	if _, err := s.GetPlugin(ctx, "a"); err != nil {
		t.Fatalf("old record gone after a failed rename: %v", err)
	}
	if err := s.RenamePlugin(ctx, "a", Plugin{Kind: KindMCP, URL: "https://a.example/mcp"}, "c", []Secret{{Name: "tok", Value: []byte("sealed")}}); err != nil {
		t.Fatal(err)
	}
	if secs, _ := s.ListSecrets(ctx, "c", false); len(secs) != 1 {
		t.Fatalf("copies: %v", secs)
	}
}

// A caller's limit is capped: one request cannot load every change or
// run ever recorded.
func TestListLimitsCapped(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	defer func(h, r int) { maxHistory, maxRuns = h, r }(maxHistory, maxRuns)
	maxHistory, maxRuns = 3, 3
	for i := 0; i < 5; i++ {
		id, err := s.StartRun(ctx, "p", "apply")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddChange(ctx, Change{Run: id, Plan: "p", Address: "resource.a", Action: ActionCreate, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if cs, more, err := s.History(ctx, ChangeFilter{Plan: "p", Limit: 1 << 30}); err != nil || len(cs) != 3 || !more {
		t.Fatalf("history: %d changes, more %v, %v", len(cs), more, err)
	}
	if rs, err := s.FindRuns(ctx, "p", "", 1<<30); err != nil || len(rs) != 3 {
		t.Fatalf("find runs: %d, %v", len(rs), err)
	}
	if rs, err := s.Runs(ctx, "p", 1<<30); err != nil || len(rs) != 3 {
		t.Fatalf("runs: %d, %v", len(rs), err)
	}
}

// Entry names are checked when an entry is created: one saved before the
// check, with a space in its key, can still be locked and unlocked.
func TestOldEntryNamesStayUsable(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.with(ctx).Create(&Entry{Scope: "_", Key: "old key", Value: JSON(`"v"`), Version: 1}).Error; err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	for _, lock := range []*bool{&yes, &no} {
		if _, err := s.PutEntry(ctx, Entry{Scope: "_", Key: "old key", Value: JSON(`"v"`)}, PutOptions{Human: true, Lock: lock}); err != nil {
			t.Fatalf("lock %v on an existing entry: %v", *lock, err)
		}
	}
	if _, err := s.PutEntry(ctx, Entry{Scope: "_", Key: "new key", Value: JSON(`"v"`)}, PutOptions{Human: true}); err == nil {
		t.Fatal("new entry with a space in its key accepted")
	}
}

// Prune never removes a run in progress or the one holding its plan's
// lock, however many newer runs (attempts the lock turned away) there
// are: the long run keeps its record, changes and heartbeat.
func TestPruneSparesLiveRun(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if err := s.CreatePlan(ctx, Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	long, err := s.StartRun(ctx, "p", "apply")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LockPlan(ctx, "p", long); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChange(ctx, Change{Run: long, Plan: "p", Address: "resource.a", Action: ActionCreate, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ { // retries the lock turns away
		id, err := s.StartRun(ctx, "p", "apply")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, id, "failed", "locked", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRun(ctx, long); err != nil {
		t.Fatalf("live run pruned: %v", err)
	}
	if cs, err := s.Changes(ctx, ChangeFilter{Run: long}); err != nil || len(cs) != 1 {
		t.Fatalf("live run's changes: %d %v", len(cs), err)
	}
	if err := s.Heartbeat(ctx, long); err != nil {
		t.Fatalf("heartbeat after prune: %v", err)
	}
	if rs, _ := s.Runs(ctx, "p", 100); len(rs) != 3 { // the live one and the 2 newest finished
		t.Fatalf("runs kept: %d", len(rs))
	}
}
