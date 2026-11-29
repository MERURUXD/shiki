// Package jobs runs per-user background tasks and reports their progress.
// Jobs live in memory; a restart forgets them.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type State string

const (
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
)

// Job is a snapshot of one task.
type Job struct {
	ID       string
	Owner    model.UserID
	Kind     string
	State    State
	Done     int
	Total    int
	Err      string
	Result   any
	Started  time.Time
	Finished time.Time
}

// Func does the work of a job. It calls progress as it goes, from its own
// goroutine, and should stop when ctx is cancelled.
type Func func(ctx context.Context, progress func(done, total int)) (result any, err error)

// Manager owns all jobs of a server.
type Manager struct {
	// OnChange receives a snapshot whenever a job starts, progresses or ends.
	// Progress reports are throttled to one per ProgressInterval per job.
	OnChange         func(Job)
	ProgressInterval time.Duration
	// Keep is how long finished jobs stay queryable.
	Keep time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	jobs   map[string]*Job
}

func NewManager() *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{ctx: ctx, cancel: cancel, jobs: map[string]*Job{}, ProgressInterval: 250 * time.Millisecond, Keep: time.Hour}
}

// Start runs fn in the background. A user runs at most one job of a kind at
// a time; a second one is refused with model.ErrConflict.
func (m *Manager) Start(owner model.UserID, kind string, fn Func) (Job, error) {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return Job{}, fmt.Errorf("jobs: manager closed")
	}
	m.prune()
	for _, j := range m.jobs {
		if j.Owner == owner && j.Kind == kind && j.State == Running {
			m.mu.Unlock()
			return Job{}, fmt.Errorf("%w: a %s job is already running", model.ErrConflict, kind)
		}
	}
	b := make([]byte, 8)
	rand.Read(b)
	j := &Job{ID: hex.EncodeToString(b), Owner: owner, Kind: kind, State: Running, Started: time.Now()}
	m.jobs[j.ID] = j
	snap := *j
	m.wg.Add(1)
	m.mu.Unlock()

	m.notify(snap)
	go m.run(j, fn)
	return snap, nil
}

func (m *Manager) run(j *Job, fn Func) {
	defer m.wg.Done()
	var last time.Time
	progress := func(done, total int) {
		m.mu.Lock()
		j.Done, j.Total = done, total
		snap := *j
		m.mu.Unlock()
		if now := time.Now(); now.Sub(last) >= m.ProgressInterval {
			last = now
			m.notify(snap)
		}
	}
	result, err := m.call(fn, progress)

	m.mu.Lock()
	j.Finished = time.Now()
	if err != nil {
		j.State, j.Err = Failed, err.Error()
	} else {
		j.State, j.Result = Succeeded, result
	}
	snap := *j
	m.mu.Unlock()
	m.notify(snap)
}

// call turns a panic in fn into a failed job instead of a crashed server.
func (m *Manager) call(fn Func, progress func(done, total int)) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("job panicked: %v", p)
		}
	}()
	return fn(m.ctx, progress)
}

func (m *Manager) notify(j Job) {
	if m.OnChange != nil {
		m.OnChange(j)
	}
}

// prune drops finished jobs older than Keep. m.mu must be held.
func (m *Manager) prune() {
	cutoff := time.Now().Add(-m.Keep)
	for id, j := range m.jobs {
		if j.State != Running && !j.Finished.After(cutoff) {
			delete(m.jobs, id)
		}
	}
}

// Get returns one of the owner's jobs; other users' jobs are not found.
func (m *Manager) Get(owner model.UserID, id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.Owner != owner {
		return Job{}, fmt.Errorf("%w: job %s", model.ErrNotFound, id)
	}
	return *j, nil
}

// List returns the owner's jobs, newest first.
func (m *Manager) List(owner model.UserID) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune()
	var out []Job
	for _, j := range m.jobs {
		if j.Owner == owner {
			out = append(out, *j)
		}
	}
	slices.SortFunc(out, func(a, b Job) int { return b.Started.Compare(a.Started) })
	return out
}

// Close cancels running jobs and waits for them to return.
func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}
