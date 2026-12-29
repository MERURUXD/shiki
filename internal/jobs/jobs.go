// Package jobs runs per-user background tasks and reports their progress.
// Jobs live in memory; a restart forgets them.
package jobs

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// ErrCancelled is returned by StartGuarded when a job is cancelled before
// admission completes.
var ErrCancelled = errors.New("jobs: cancelled")

type State string

const (
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
)

// Everyone owns the jobs the server runs for all users, such as the
// scheduled library update: every user sees them.
const Everyone model.UserID = 0

// Admins owns shared maintenance jobs that every admin sees, while ordinary
// users do not.
const Admins model.UserID = -1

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

type notifyLock struct {
	mu   sync.Mutex
	refs int
}

// Manager owns all jobs of a server.
type Manager struct {
	// OnChange receives a snapshot whenever a job starts, progresses or ends.
	// Progress reports are throttled to one per ProgressInterval per job.
	OnChange         func(Job)
	ProgressInterval time.Duration
	// Keep is how long finished jobs stay queryable.
	Keep time.Duration

	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	jobs     map[string]*Job
	cancels  map[string]context.CancelFunc
	notifyMu map[model.UserID]*notifyLock
	ended    uint64
}

func NewManager() *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		ctx:              ctx,
		cancel:           cancel,
		jobs:             map[string]*Job{},
		cancels:          map[string]context.CancelFunc{},
		notifyMu:         map[model.UserID]*notifyLock{},
		ProgressInterval: 250 * time.Millisecond,
		Keep:             time.Hour,
	}
}

// Start runs fn in the background. An owner runs at most one job of a kind
// at a time; a second one is refused with model.ErrConflict.
func (m *Manager) Start(owner model.UserID, kind string, fn Func) (Job, error) {
	j, snap, jobCtx, jobCancel, err := m.begin(m.ctx, owner, kind)
	if err != nil {
		return Job{}, err
	}
	go m.run(jobCtx, jobCancel, j, fn)
	return snap, nil
}

// StartGuarded registers a running job so concurrent CancelOwner calls can
// observe and cancel it, runs check before emitting the start notification or
// launching fn, and aborts the registration without notifying if check fails
// or the job was cancelled while check ran.
func (m *Manager) StartGuarded(owner model.UserID, kind string, check func(context.Context) error, fn Func) (Job, error) {
	j, snap, jobCtx, jobCancel, err := m.reserve(m.ctx, owner, kind)
	if err != nil {
		return Job{}, err
	}
	if check != nil {
		if err := check(jobCtx); err != nil {
			m.abort(j, jobCancel)
			if m.ctx.Err() != nil {
				return Job{}, fmt.Errorf("jobs: manager closed")
			}
			if jobCtx.Err() != nil && errors.Is(err, context.Canceled) {
				return Job{}, ErrCancelled
			}
			return Job{}, err
		}
	}
	m.mu.Lock()
	closed := m.ctx.Err() != nil
	alive := !closed && m.jobs[j.ID] == j && jobCtx.Err() == nil
	if !alive {
		if m.jobs[j.ID] == j {
			delete(m.jobs, j.ID)
		}
		delete(m.cancels, j.ID)
	}
	m.mu.Unlock()
	if !alive {
		jobCancel()
		m.wg.Done()
		if closed {
			return Job{}, fmt.Errorf("jobs: manager closed")
		}
		return Job{}, ErrCancelled
	}
	m.notifyIfAlive(j, snap)
	go m.run(jobCtx, jobCancel, j, fn)
	return snap, nil
}

// Run runs fn as a job in the caller's goroutine and returns how it ended.
// It stops when ctx is cancelled or the manager closes.
func (m *Manager) Run(ctx context.Context, owner model.UserID, kind string, fn Func) (Job, error) {
	j, _, jobCtx, jobCancel, err := m.begin(ctx, owner, kind)
	if err != nil {
		return Job{}, err
	}
	stop := context.AfterFunc(m.ctx, jobCancel)
	defer stop()
	return m.run(jobCtx, jobCancel, j, fn), nil
}

func (m *Manager) begin(parent context.Context, owner model.UserID, kind string) (*Job, Job, context.Context, context.CancelFunc, error) {
	j, snap, jobCtx, jobCancel, err := m.reserve(parent, owner, kind)
	if err != nil {
		return nil, Job{}, nil, nil, err
	}
	m.notifyIfAlive(j, snap)
	return j, snap, jobCtx, jobCancel, nil
}

func (m *Manager) reserve(parent context.Context, owner model.UserID, kind string) (*Job, Job, context.Context, context.CancelFunc, error) {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return nil, Job{}, nil, nil, fmt.Errorf("jobs: manager closed")
	}
	m.prune()
	for _, j := range m.jobs {
		if j.Owner == owner && j.Kind == kind && j.State == Running {
			m.mu.Unlock()
			return nil, Job{}, nil, nil, fmt.Errorf("%w: a %s job is already running", model.ErrConflict, kind)
		}
	}
	b := make([]byte, 8)
	rand.Read(b)
	j := &Job{ID: hex.EncodeToString(b), Owner: owner, Kind: kind, State: Running, Started: time.Now()}
	jobCtx, jobCancel := context.WithCancel(parent)
	m.jobs[j.ID] = j
	m.cancels[j.ID] = jobCancel
	snap := *j
	m.wg.Add(1)
	m.mu.Unlock()
	return j, snap, jobCtx, jobCancel, nil
}

func (m *Manager) abort(j *Job, cancel context.CancelFunc) {
	m.mu.Lock()
	if m.jobs[j.ID] == j {
		delete(m.jobs, j.ID)
	}
	delete(m.cancels, j.ID)
	m.mu.Unlock()
	cancel()
	m.wg.Done()
}

func (m *Manager) run(ctx context.Context, cancel context.CancelFunc, j *Job, fn Func) Job {
	defer m.wg.Done()
	defer cancel()
	var last time.Time
	progress := func(done, total int) {
		m.mu.Lock()
		j.Done, j.Total = done, total
		alive := m.jobs[j.ID] == j
		snap := *j
		m.mu.Unlock()
		if !alive {
			return
		}
		if now := time.Now(); now.Sub(last) >= m.ProgressInterval {
			last = now
			m.notifyIfAlive(j, snap)
		}
	}
	result, err := call(ctx, fn, progress)

	m.mu.Lock()
	delete(m.cancels, j.ID)
	j.Finished = time.Now()
	if err != nil {
		j.State, j.Err = Failed, err.Error()
	} else {
		j.State, j.Result = Succeeded, result
	}
	alive := m.jobs[j.ID] == j
	if alive {
		m.ended++
		j.ended = m.ended
		m.trim(j.Owner, j.Kind)
	}
	snap := *j
	m.mu.Unlock()
	if alive {
		m.notifyIfAlive(j, snap)
	}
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

func (m *Manager) acquireNotifyLock(owner model.UserID) *notifyLock {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notifyMu == nil {
		m.notifyMu = map[model.UserID]*notifyLock{}
	}
	nl := m.notifyMu[owner]
	if nl == nil {
		nl = &notifyLock{}
		m.notifyMu[owner] = nl
	}
	nl.refs++
	return nl
}

func (m *Manager) releaseNotifyLock(owner model.UserID, nl *notifyLock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	nl.refs--
	if nl.refs == 0 && m.notifyMu[owner] == nl {
		delete(m.notifyMu, owner)
	}
}

// notifyIfAlive serializes OnChange delivery per owner and re-checks job
// liveness under m.mu before invoking OnChange without holding m.mu.
// Lock order is strictly nl.mu -> m.mu.
func (m *Manager) notifyIfAlive(j *Job, snap Job) {
	fn := m.OnChange
	if fn == nil {
		return
	}
	nl := m.acquireNotifyLock(j.Owner)
	defer m.releaseNotifyLock(j.Owner, nl)
	nl.mu.Lock()
	defer nl.mu.Unlock()
	m.mu.Lock()
	alive := m.jobs[j.ID] == j
	m.mu.Unlock()
	if !alive {
		return
	}
	fn(snap)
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

func (j *Job) visibleTo(owner model.UserID, isAdmin bool) bool {
	return j.Owner == owner || j.Owner == Everyone || (isAdmin && j.Owner == Admins)
}

// Get returns one of the owner's jobs or of everyone's; other users' jobs
// and admin-only shared jobs are not found.
func (m *Manager) Get(owner model.UserID, id string) (Job, error) {
	return m.GetFor(owner, false, id)
}

// GetFor returns one of the owner's jobs, everyone's jobs, or (when isAdmin
// is true) shared admin jobs; other jobs are not found.
func (m *Manager) GetFor(owner model.UserID, isAdmin bool, id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || !j.visibleTo(owner, isAdmin) || j.expired(time.Now().Add(-m.Keep)) {
		return Job{}, fmt.Errorf("%w: job %s", model.ErrNotFound, id)
	}
	return *j, nil
}

// List returns the owner's jobs and everyone's, newest first.
func (m *Manager) List(owner model.UserID) []Job {
	return m.ListFor(owner, false)
}

// ListFor returns the owner's jobs, everyone's jobs, and (when isAdmin is
// true) shared admin jobs, newest first.
func (m *Manager) ListFor(owner model.UserID, isAdmin bool) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune()
	var out []Job
	for _, j := range m.jobs {
		if j.visibleTo(owner, isAdmin) {
			out = append(out, *j)
		}
	}
	slices.SortFunc(out, func(a, b Job) int { return b.Started.Compare(a.Started) })
	return out
}

// CancelOwner cancels running jobs owned by owner and removes all of owner's
// job records. Calling it with Everyone or Admins is a no-op so shared jobs
// are left untouched. It waits for any in-flight OnChange callback for owner
// to return, but does not wait for cancelled job functions to exit.
func (m *Manager) CancelOwner(owner model.UserID) {
	if owner == Everyone || owner == Admins {
		return
	}
	m.mu.Lock()
	var cancels []context.CancelFunc
	for id, j := range m.jobs {
		if j.Owner != owner {
			continue
		}
		delete(m.jobs, id)
		if cancel, ok := m.cancels[id]; ok {
			delete(m.cancels, id)
			cancels = append(cancels, cancel)
		}
	}
	nl := m.notifyMu[owner]
	if nl != nil {
		nl.refs++
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if nl != nil {
		nl.mu.Lock()
		nl.mu.Unlock()
		m.releaseNotifyLock(owner, nl)
	}
}

// Close cancels running jobs and waits for them to return.
func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}
