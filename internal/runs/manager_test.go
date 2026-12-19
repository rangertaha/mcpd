package runs

import (
	"strings"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/engine"
)

type fakeExec struct {
	mu      sync.Mutex
	running map[string]int
	maxPer  int
	cur     atomic.Int32
	max     atomic.Int32
	order   []string
	delay   time.Duration
	runID   atomic.Int64
}

func (f *fakeExec) Execute(ctx context.Context, plan string, o engine.Options) (*engine.Report, error) {
	id := f.runID.Add(1)
	if o.OnStart != nil {
		o.OnStart(id)
	}
	n := f.cur.Add(1)
	for {
		m := f.max.Load()
		if n <= m || f.max.CompareAndSwap(m, n) {
			break
		}
	}
	f.mu.Lock()
	f.running[plan]++
	if f.running[plan] > f.maxPer {
		f.maxPer = f.running[plan]
	}
	f.order = append(f.order, plan+":"+o.Action)
	f.mu.Unlock()
	defer func() {
		f.cur.Add(-1)
		f.mu.Lock()
		f.running[plan]--
		f.mu.Unlock()
	}()
	select {
	case <-time.After(f.delay):
		return &engine.Report{Run: id, Plan: plan, Action: o.Action, Status: engine.StatusOK}, nil
	case <-ctx.Done():
		return &engine.Report{Run: id, Plan: plan, Action: o.Action, Status: engine.StatusCancelled}, nil
	}
}

func TestConcurrentPlansAndPerPlanQueue(t *testing.T) {
	f := &fakeExec{running: map[string]int{}, delay: 50 * time.Millisecond}
	m := New(f, Limits{Runs: 3})
	defer m.Close()
	var jobs []Job
	for _, p := range []string{"a", "b", "c", "d", "a", "a"} {
		j, err := m.Submit(p, engine.Options{Action: "apply"}, true)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	for _, j := range jobs {
		rep, err := m.Wait(context.Background(), j.ID)
		if err != nil || rep.Status != engine.StatusOK {
			t.Fatalf("%s: %v %+v", j.ID, err, rep)
		}
	}
	if f.max.Load() > 3 || f.max.Load() < 2 {
		t.Fatalf("max concurrent runs %d, want 2..3", f.max.Load())
	}
	if f.maxPer != 1 {
		t.Fatalf("runs of one plan overlapped: %d", f.maxPer)
	}
	if got := m.List(); len(got) != 6 || got[0].State != Done || got[0].Run == 0 {
		t.Fatalf("list %+v", got)
	}
}

func TestNoQueueCancelAndLookup(t *testing.T) {
	f := &fakeExec{running: map[string]int{}, delay: 5 * time.Second}
	m := New(f, Limits{Runs: 1, Keep: time.Millisecond})
	j1, err := m.Submit("a", engine.Options{Action: "apply"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if s, _, _ := m.Get(j1.ID); s.State == Running {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Submit("a", engine.Options{Action: "apply"}, false); !errors.Is(err, ErrBusy) {
		t.Fatalf("want busy, got %v", err)
	}
	j2, _ := m.Submit("b", engine.Options{Action: "plan"}, true) // queued behind the run limit
	time.Sleep(20 * time.Millisecond)
	if s, _, _ := m.Get(j2.ID); s.State != Queued {
		t.Fatalf("j2 state %s", s.State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	if _, err := m.Wait(ctx, j1.ID); err == nil {
		t.Fatal("wait should time out")
	}
	cancel()
	if err := m.Cancel(j2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Wait(context.Background(), j2.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued cancel: %v", err)
	}
	s, _, err := m.Get("1") // by run id
	if err != nil || s.ID != j1.ID {
		t.Fatalf("lookup by run: %+v %v", s, err)
	}
	if err := m.Cancel(j1.ID); err != nil {
		t.Fatal(err)
	}
	rep, err := m.Wait(context.Background(), j1.ID)
	if err != nil || rep.Status != engine.StatusCancelled {
		t.Fatalf("cancel running: %v %+v", err, rep)
	}
	// Finished: cancelling again says nothing was cancelled. Run ids take
	// the r prefix, as run_get does.
	if s, _, err := m.Get("r1"); err != nil || s.ID != j1.ID {
		t.Fatalf("lookup by r1: %+v %v", s, err)
	}
	if err := m.Cancel("r1"); err == nil || !strings.Contains(err.Error(), "already finished") {
		t.Fatalf("cancel finished: %v", err)
	}
	if _, _, err := m.Get("1x"); err == nil {
		t.Fatal("1x read as run 1")
	}
	if _, _, err := m.Get("zzz"); err == nil {
		t.Fatal("unknown job")
	}
	time.Sleep(5 * time.Millisecond)
	m.gc()
	if len(m.List()) != 0 {
		t.Fatal("finished jobs not collected")
	}
	f.delay = 0
	if rep, err := m.Run(context.Background(), "c", engine.Options{Action: "plan"}, true); err != nil || rep.Status != engine.StatusOK {
		t.Fatalf("run: %v", err)
	}
	m.Close()
	if _, err := m.Submit("x", engine.Options{}, true); err == nil {
		t.Fatal("submit after close")
	}
}

// A job queued behind another run of its plan stops at once when
// cancelled, instead of waiting for that run to end.
func TestCancelQueuedBehindSamePlan(t *testing.T) {
	f := &fakeExec{running: map[string]int{}, delay: 5 * time.Second}
	m := New(f, Limits{Runs: 4})
	defer m.Close()
	j1, _ := m.Submit("a", engine.Options{Action: "apply"}, true)
	for i := 0; i < 200; i++ {
		if s, _, _ := m.Get(j1.ID); s.State == Running {
			break
		}
		time.Sleep(time.Millisecond)
	}
	j2, _ := m.Submit("a", engine.Options{Action: "apply"}, true)
	time.Sleep(20 * time.Millisecond)
	if err := m.Cancel(j2.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.Wait(ctx, j2.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued job still waiting: %v", err)
	}
	_ = m.Cancel(j1.ID)
}
