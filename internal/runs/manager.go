// Package runs schedules plan executions: many plans run at once within
// global limits, runs of the same plan queue in order, and any run can be
// waited on or cancelled.
package runs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rangertaha/mcpd/internal/engine"
)

// Job states.
const (
	Queued  = "queued"
	Running = "running"
	Done    = "done"
)

// Executor runs a plan; *engine.Engine implements it.
type Executor interface {
	Execute(ctx context.Context, plan string, o engine.Options) (*engine.Report, error)
}

// Job is one submitted execution.
type Job struct {
	ID       string    `json:"id"`
	Plan     string    `json:"plan"`
	Action   string    `json:"action"`
	State    string    `json:"state"`
	Run      int64     `json:"run,omitempty"`
	Queued   time.Time `json:"queued_at"`
	Started  time.Time `json:"started_at,omitzero"`
	Finished time.Time `json:"finished_at,omitzero"`
	Error    string    `json:"error,omitempty"`

	report *engine.Report
	err    error
	cancel context.CancelFunc
	done   chan struct{}
}

// Manager runs jobs.
type Manager struct {
	exec   Executor
	runs   chan struct{} // concurrent runs
	slots  chan struct{} // provider operations across runs
	keep   time.Duration
	mu     sync.Mutex
	jobs   map[string]*Job
	byRun  map[int64]*Job
	plans  map[string]chan struct{} // one slot per plan: serializes its runs
	seq    int64
	closed bool
	wg     sync.WaitGroup
}

// Limits bounds the manager.
type Limits struct {
	Runs  int           // concurrent runs (default 8)
	Nodes int           // concurrent provider operations across runs (default 32)
	Keep  time.Duration // how long finished jobs stay in memory (default 1h)
}

// New returns a manager.
func New(exec Executor, l Limits) *Manager {
	if l.Runs <= 0 {
		l.Runs = 8
	}
	if l.Nodes <= 0 {
		l.Nodes = 32
	}
	if l.Keep <= 0 {
		l.Keep = time.Hour
	}
	return &Manager{exec: exec, runs: make(chan struct{}, l.Runs), slots: make(chan struct{}, l.Nodes), keep: l.Keep,
		jobs: map[string]*Job{}, byRun: map[int64]*Job{}, plans: map[string]chan struct{}{}}
}

// ErrBusy is returned when a plan already has a job and queueing is off.
var ErrBusy = errors.New("plan has a run in progress")

// Submit starts an execution in the background and returns a snapshot
// of the job. With queue false it fails with ErrBusy if the plan already
// has a queued or running job.
func (m *Manager) Submit(plan string, o engine.Options, queue bool) (Job, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Job{}, errors.New("shutting down")
	}
	if !queue {
		for _, j := range m.jobs {
			if j.Plan == plan && j.State != Done {
				m.mu.Unlock()
				return Job{}, fmt.Errorf("%w: %s (job %s)", ErrBusy, plan, j.ID)
			}
		}
	}
	m.seq++
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{ID: fmt.Sprintf("j%d", m.seq), Plan: plan, Action: o.Action, State: Queued, Queued: time.Now().UTC(), cancel: cancel, done: make(chan struct{})}
	m.jobs[j.ID] = j
	pl, ok := m.plans[plan]
	if !ok {
		pl = make(chan struct{}, 1)
		m.plans[plan] = pl
	}
	m.wg.Add(1)
	snap := snapshot(j)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		defer close(j.done)
		finish := func(rep *engine.Report, err error) {
			m.mu.Lock()
			j.State, j.Finished, j.report, j.err = Done, time.Now().UTC(), rep, err
			if err != nil {
				j.Error = err.Error()
			}
			m.mu.Unlock()
		}
		// Runs of one plan go in submission order; a queued job that is
		// cancelled stops waiting at once.
		select {
		case pl <- struct{}{}:
		case <-ctx.Done():
			finish(nil, ctx.Err())
			return
		}
		defer func() { <-pl }()
		select {
		case m.runs <- struct{}{}:
		case <-ctx.Done():
			finish(nil, ctx.Err())
			return
		}
		defer func() { <-m.runs }()
		if ctx.Err() != nil {
			finish(nil, ctx.Err())
			return
		}
		m.mu.Lock()
		j.State, j.Started = Running, time.Now().UTC()
		m.mu.Unlock()
		o.Slots = m.slots
		o.OnStart = func(run int64) {
			m.mu.Lock()
			j.Run = run
			m.byRun[run] = j
			m.mu.Unlock()
		}
		rep, err := m.exec.Execute(ctx, plan, o)
		finish(rep, err)
	}()
	m.gc()
	return snap, nil
}

// Run submits and waits: the one-request path.
func (m *Manager) Run(ctx context.Context, plan string, o engine.Options, queue bool) (*engine.Report, error) {
	j, err := m.Submit(plan, o, queue)
	if err != nil {
		return nil, err
	}
	return m.Wait(ctx, j.ID)
}

// Wait blocks until job id finishes or ctx ends. If ctx ends, the job
// keeps running.
func (m *Manager) Wait(ctx context.Context, id string) (*engine.Report, error) {
	j, err := m.job(id)
	if err != nil {
		return nil, err
	}
	select {
	case <-j.done:
		m.mu.Lock()
		defer m.mu.Unlock()
		return j.report, j.err
	case <-ctx.Done():
		return nil, fmt.Errorf("job %s still %s: %w", id, m.state(j), ctx.Err())
	}
}

func (m *Manager) state(j *Job) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return j.State
}

func (m *Manager) job(id string) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		return j, nil
	}
	// A run id, as run_get takes it: 34 or r34.
	if run, err := strconv.ParseInt(strings.TrimPrefix(id, "r"), 10, 64); err == nil {
		if j, ok := m.byRun[run]; ok {
			return j, nil
		}
	}
	return nil, fmt.Errorf("no job %q in this daemon (finished runs: use run_get)", id)
}

// Get returns a snapshot of job id (or run id) and its report if done.
func (m *Manager) Get(id string) (Job, *engine.Report, error) {
	j, err := m.job(id)
	if err != nil {
		return Job{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return snapshot(j), j.report, nil
}

func snapshot(j *Job) Job {
	return Job{ID: j.ID, Plan: j.Plan, Action: j.Action, State: j.State, Run: j.Run, Queued: j.Queued, Started: j.Started, Finished: j.Finished, Error: j.Error}
}

// Cancel cancels a queued or running job. A job that has finished is
// not cancelled, and saying so matters: its apply may have committed.
func (m *Manager) Cancel(id string) error {
	j, err := m.job(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	done, status := j.State == Done, ""
	if j.report != nil {
		status = " (" + j.report.Status + ")"
	}
	m.mu.Unlock()
	if done {
		return fmt.Errorf("job %s already finished%s; nothing was cancelled: see run_get", j.ID, status)
	}
	j.cancel()
	return nil
}

// List returns current and recent jobs, newest first.
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, snapshot(j))
	}
	sort.Slice(out, func(i, k int) bool {
		return out[i].Queued.After(out[k].Queued) || out[i].Queued.Equal(out[k].Queued) && out[i].ID > out[k].ID
	})
	return out
}

// gc forgets jobs finished longer ago than keep.
func (m *Manager) gc() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.jobs {
		if j.State == Done && time.Since(j.Finished) > m.keep {
			delete(m.jobs, id)
			delete(m.byRun, j.Run)
		}
	}
}

// Close cancels every job and waits for them to record their results.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, j := range m.jobs {
		j.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}
