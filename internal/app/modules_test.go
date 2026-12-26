package app

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/zclconf/go-cty/cty"
	"gorm.io/gorm"

	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/runs"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// A database made before plan_modules has its users filled in when it
// is opened, from the specs as the engine reads them.
func TestOpenBackfillsOldDatabase(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	a := openAt(t, base)
	for name, spec := range map[string]string{
		"c": `{"inputs":{"name":{"type":"string"}}}`,
	} {
		if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: name, Spec: json.RawMessage(spec), Mode: SaveCreate}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.SavePlan(ctx, LocalPerson(), SavePlanRequest{Name: "a", Mode: SaveCreate,
		Spec: json.RawMessage(`{"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`)}); err != nil {
		t.Fatal(err)
	}
	a.Close()

	// Make it an older database: no plan_modules table, no backfill mark.
	db, err := gorm.Open(sqlite.Open(filepath.Join(base, "s", "mcpd.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TABLE plan_modules", "DELETE FROM counters WHERE name = 'plan_specs_v1'"} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if d, err := db.DB(); err == nil {
		d.Close()
	}

	a = openAt(t, base)
	if got, err := a.Store.ModuleUsers(ctx, "c"); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("users after open: %v %v", got, err)
	}
	_, err = a.SavePlan(ctx, DefaultAgent, SavePlanRequest{Name: "c", Spec: json.RawMessage(`{}`), Mode: SaveUpdate})
	if !errors.Is(err, ErrBreaksUsers) {
		t.Fatalf("breaking update after upgrade: %v", err)
	}
}

// A queued background run uses the version its save wrote even though it
// starts later: the plan is held by an earlier run, the job waits in the
// queue, the plan changes meanwhile, and once it may start the job is
// refused instead of running the newer version.
func TestRunPlanBackgroundRefusesLaterVersion(t *testing.T) {
	ctx := context.Background()
	a := open(t)
	started, release := make(chan struct{}), make(chan struct{})
	bin := filepath.Join(t.TempDir(), "terraform-provider-mcpdtest")
	if out, err := exec.Command("go", "build", "-o", bin, "../testprovider").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if _, err := a.Install(ctx, bin, ""); err != nil {
		t.Fatal(err)
	}
	a.Engine.Providers = &heldProviders{ProviderSource: a.Engine.Providers, started: started, release: release}
	// The first run holds the plan while it waits for its provider.
	first, err := a.RunPlan(ctx, LocalPerson(), RunPlanRequest{Name: "p", Action: "apply", Background: true,
		Spec: json.RawMessage(`{"resources":{"h":{"type":"mcpdtest_file","config":{"filename":"` + filepath.Join(t.TempDir(), "h") + `","content":"x"}}}}`)})
	if err != nil || first.Job == nil {
		t.Fatalf("first run: %+v %v", first, err)
	}
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("first run never asked for its provider")
	}
	spec := func(v string) json.RawMessage { return json.RawMessage(`{"outputs":{"o":{"value":"` + v + `"}}}`) }
	res, err := a.RunPlan(ctx, DefaultAgent, RunPlanRequest{Name: "p", Action: "apply", Spec: spec("ours"), Queue: true, Background: true})
	if err != nil || res.Job == nil {
		close(release)
		t.Fatalf("submit: %+v %v", res, err)
	}
	if j, _, err := a.Runs.Get(res.Job.ID); err != nil || j.State != runs.Queued {
		close(release)
		t.Fatalf("job is not waiting in the queue: %+v %v", j, err)
	}
	// While it waits, someone else saves a newer version.
	if err := a.Store.UpdatePlan(ctx, store.Plan{Name: "p", Spec: string(spec("theirs"))}); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if _, err := a.Runs.Wait(ctx, first.Job.ID); err != nil {
		t.Fatalf("first run: %v", err)
	}
	rep, err := a.Runs.Wait(ctx, res.Job.ID)
	if !errors.Is(err, store.ErrPlanChanged) {
		var outs any
		if rep != nil {
			outs = rep.Outputs
		}
		t.Fatalf("queued run after a concurrent update: %v (outputs %v)", err, outs)
	}
}

// heldProviders closes started when a run first asks for a provider, and
// hands none out until release is closed.
type heldProviders struct {
	engine.ProviderSource
	once             sync.Once
	started, release chan struct{}
}

func (h *heldProviders) Acquire(ctx context.Context, plugin string, config func(*tfplugin.ProviderSchema) (cty.Value, error)) (tfplugin.Interface, store.Plugin, func(), error) {
	h.once.Do(func() { close(h.started) })
	<-h.release
	return h.ProviderSource.Acquire(ctx, plugin, config)
}
