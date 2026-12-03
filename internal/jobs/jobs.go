// Package jobs runs per-user background tasks and reports their progress.
// Jobs live in memory; a restart forgets them.
package jobs

import (
	"cmp"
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

// Everyone owns the jobs the server runs for all users, such as the
// scheduled library update: every user sees them.
const Everyone model.UserID = 0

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
	// ended orders finished jobs, whose times the clock may not tell apart.
	ended uint64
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
	ended  uint64
}

func NewManager() *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{ctx: ctx, cancel: cancel, jobs: map[string]*Job{}, ProgressInterval: 250 * time.Millisecond, Keep: time.Hour}
}

// Start runs fn in the background. An owner runs at most one job of a kind
// at a time; a second one is refused with model.ErrConflict.
func (m *Manager) Start(owner model.UserID, kind string, fn Func) (Job, error) {
	j, snap, err := m.begin(owner, kind)
	if err != nil {
		return Job{}, err
	}
	go m.run(m.ctx, j, fn)
	return snap, nil
}

// Run runs fn as a job in the caller's goroutine and returns how it ended.
// It stops when ctx is cancelled or the manager closes.
func (m *Manager) Run(ctx context.Context, owner model.UserID, kind string, fn Func) (Job, error) {
	j, _, err := m.begin(owner, kind)
	if err != nil {
		return Job{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	return m.run(ctx, j, fn), nil
}

func (m *Manager) begin(owner model.UserID, kind string) (*Job, Job, error) {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return nil, Job{}, fmt.Errorf("jobs: manager closed")
	}
	m.prune()
	for _, j := range m.jobs {
		if j.Owner == owner && j.Kind == kind && j.State == Running {
			m.mu.Unlock()
			return nil, Job{}, fmt.Errorf("%w: a %s job is already running", model.ErrConflict, kind)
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
	return j, snap, nil
}

func (m *Manager) run(ctx context.Context, j *Job, fn Func) Job {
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
	result, err := call(ctx, fn, progress)

	m.mu.Lock()
	j.Finished = time.Now()
	m.ended++
	j.ended = m.ended
	if err != nil {
		j.State, j.Err = Failed, err.Error()
	} else {
		j.State, j.Result = Succeeded, result
	}
	snap := *j
	m.trim(j.Owner, j.Kind)
	m.mu.Unlock()
	m.notify(snap)
	return snap
}

// call turns a panic in fn into a failed job instead of a crashed server.
func call(ctx context.Context, fn Func, progress func(done, total int)) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("job panicked: %v", p)
		}
	}()
	return fn(ctx, progress)
}

func (m *Manager) notify(j Job) {
	if m.OnChange != nil {
		m.OnChange(j)
	}
}

// keepFinished is how many finished jobs of a kind an owner keeps, so one
// starting jobs that end at once cannot grow the list Start and List scan.
const keepFinished = 10

// trim drops the owner's oldest finished jobs of a kind past keepFinished.
// m.mu must be held.
func (m *Manager) trim(owner model.UserID, kind string) {
	var done []*Job
	for _, j := range m.jobs {
		if j.Owner == owner && j.Kind == kind && j.State != Running {
			done = append(done, j)
		}
	}
	if len(done) <= keepFinished {
		return
	}
	slices.SortFunc(done, func(a, b *Job) int { return cmp.Compare(b.ended, a.ended) })
	for _, j := range done[keepFinished:] {
		delete(m.jobs, j.ID)
	}
}

// prune drops finished jobs older than Keep. m.mu must be held.
func (m *Manager) prune() {
	cutoff := time.Now().Add(-m.Keep)
	for id, j := range m.jobs {
		if j.expired(cutoff) {
			delete(m.jobs, id)
		}
	}
}

func (j *Job) expired(cutoff time.Time) bool {
	return j.State != Running && !j.Finished.After(cutoff)
}

// Get returns one of the owner's jobs or of everyone's; other users' jobs
// are not found.
func (m *Manager) Get(owner model.UserID, id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || (j.Owner != owner && j.Owner != Everyone) || j.expired(time.Now().Add(-m.Keep)) {
		return Job{}, fmt.Errorf("%w: job %s", model.ErrNotFound, id)
	}
	return *j, nil
}

// List returns the owner's jobs and everyone's, newest first.
func (m *Manager) List(owner model.UserID) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune()
	var out []Job
	for _, j := range m.jobs {
		if j.Owner == owner || j.Owner == Everyone {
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
