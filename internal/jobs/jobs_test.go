package jobs

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type recorder struct {
	mu   sync.Mutex
	seen []Job
	done chan Job
}

func newManager(t *testing.T) (*Manager, *recorder) {
	m := NewManager()
	rec := &recorder{done: make(chan Job, 16)}
	m.OnChange = func(j Job) {
		rec.mu.Lock()
		rec.seen = append(rec.seen, j)
		rec.mu.Unlock()
		if j.State != Running {
			rec.done <- j
		}
	}
	t.Cleanup(m.Close)
	return m, rec
}

func (r *recorder) wait(t *testing.T) Job {
	t.Helper()
	select {
	case j := <-r.done:
		return j
	case <-time.After(5 * time.Second):
		t.Fatal("job did not finish")
		return Job{}
	}
}

func TestJobLifecycle(t *testing.T) {
	m, rec := newManager(t)
	m.ProgressInterval = 0
	release := make(chan struct{})
	j, err := m.Start(1, "k", func(ctx context.Context, progress func(int, int)) (any, error) {
		progress(1, 2)
		<-release
		progress(2, 2)
		return "result", nil
	})
	if err != nil || j.State != Running {
		t.Fatalf("start = %+v, %v", j, err)
	}
	if _, err := m.Start(1, "k", nil); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("second job of a kind: %v", err)
	}
	other, err := m.Start(2, "k", func(context.Context, func(int, int)) (any, error) { return nil, nil })
	if err != nil {
		t.Fatalf("another user's job refused: %v", err)
	}
	rec.wait(t) // the other user's job
	if _, err := m.Get(2, j.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("job visible to another user: %v", err)
	}
	if got := m.List(1); len(got) != 1 || got[0].ID != j.ID {
		t.Fatalf("list = %+v", got)
	}

	close(release)
	end := rec.wait(t)
	if end.ID != j.ID || end.State != Succeeded || end.Result != "result" || end.Done != 2 || end.Finished.IsZero() {
		t.Fatalf("end = %+v", end)
	}
	got, err := m.Get(1, j.ID)
	if err != nil || got.State != Succeeded {
		t.Fatalf("get = %+v, %v", got, err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var progressed bool
	for _, s := range rec.seen {
		progressed = progressed || (s.ID == j.ID && s.State == Running && s.Done == 1)
	}
	if !progressed {
		t.Fatalf("no progress event: %+v", rec.seen)
	}
	if _, err := m.Get(1, other.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("job visible to the wrong owner")
	}
}

func TestJobFailureAndPanic(t *testing.T) {
	m, rec := newManager(t)
	m.Start(1, "fail", func(context.Context, func(int, int)) (any, error) { return nil, errors.New("boom") })
	if j := rec.wait(t); j.State != Failed || j.Err != "boom" {
		t.Fatalf("failed job = %+v", j)
	}
	m.Start(1, "panic", func(context.Context, func(int, int)) (any, error) { panic("oops") })
	if j := rec.wait(t); j.State != Failed || j.Err == "" {
		t.Fatalf("panicked job = %+v", j)
	}
	// A finished job no longer blocks a new one of its kind.
	if _, err := m.Start(1, "fail", func(context.Context, func(int, int)) (any, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	rec.wait(t)
}

func TestProgressThrottled(t *testing.T) {
	m, rec := newManager(t)
	m.ProgressInterval = time.Hour
	m.Start(1, "k", func(_ context.Context, progress func(int, int)) (any, error) {
		for i := range 1000 {
			progress(i+1, 1000)
		}
		return nil, nil
	})
	if j := rec.wait(t); j.Done != 1000 {
		t.Fatalf("final = %+v", j)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.seen) > 3 { // start, first progress, end
		t.Fatalf("%d notifications for 1000 progress calls", len(rec.seen))
	}
}

func TestCloseCancelsAndWaits(t *testing.T) {
	m := NewManager()
	stopped := make(chan struct{})
	started := make(chan struct{})
	m.Start(1, "k", func(ctx context.Context, _ func(int, int)) (any, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	<-started
	m.Close()
	select {
	case <-stopped:
	default:
		t.Fatal("Close returned before the job stopped")
	}
	if _, err := m.Start(1, "k", nil); err == nil {
		t.Fatal("closed manager started a job")
	}
}

func TestPrune(t *testing.T) {
	m, rec := newManager(t)
	m.Keep = 0
	j, _ := m.Start(1, "k", func(context.Context, func(int, int)) (any, error) { return nil, nil })
	rec.wait(t)
	if _, err := m.Get(1, j.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("expired job %s still retrievable: %v", j.ID, err)
	}
	if got := m.List(1); len(got) != 0 {
		t.Fatalf("expired job %s still listed: %+v", j.ID, got)
	}
}

// TestFinishedJobsBounded: an owner keeps only the latest finished jobs of
// a kind, however many end within Keep.
func TestFinishedJobsBounded(t *testing.T) {
	m, rec := newManager(t)
	var last Job
	for range 3 * keepFinished {
		last, _ = m.Start(1, "k", func(context.Context, func(int, int)) (any, error) { return nil, nil })
		rec.wait(t)
	}
	m.Start(1, "other", func(context.Context, func(int, int)) (any, error) { return nil, nil })
	rec.wait(t)
	got := m.List(1)
	if len(got) != keepFinished+1 {
		t.Fatalf("%d jobs kept, want %d", len(got), keepFinished+1)
	}
	if _, err := m.Get(1, last.ID); err != nil {
		t.Fatalf("latest job dropped: %v", err)
	}
}

// TestSharedJobs: a job of Everyone is every user's to see, and runs in
// the caller's goroutine, returning how it ended.
func TestSharedJobs(t *testing.T) {
	m, _ := newManager(t)
	release := make(chan struct{})
	ended := make(chan Job)
	go func() {
		j, err := m.Run(context.Background(), Everyone, "k", func(_ context.Context, progress func(int, int)) (any, error) {
			progress(1, 1)
			<-release
			return "result", nil
		})
		if err != nil {
			t.Error(err)
		}
		ended <- j
	}()
	var shared Job
	for deadline := time.Now().Add(5 * time.Second); shared.ID == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("shared job not listed")
		}
		if l := m.List(1); len(l) == 1 {
			shared = l[0]
		}
	}
	if l := m.List(2); len(l) != 1 || l[0].ID != shared.ID {
		t.Fatalf("another user's list = %+v", l)
	}
	if _, err := m.Get(2, shared.ID); err != nil {
		t.Fatalf("get shared: %v", err)
	}
	if _, err := m.Run(context.Background(), Everyone, "k", nil); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("second shared job of a kind: %v", err)
	}
	// A user's own job of the kind runs beside the shared one.
	if _, err := m.Start(1, "k", func(context.Context, func(int, int)) (any, error) { return nil, nil }); err != nil {
		t.Fatalf("own job beside the shared one: %v", err)
	}
	close(release)
	if j := <-ended; j.ID != shared.ID || j.State != Succeeded || j.Result != "result" || j.Finished.IsZero() {
		t.Fatalf("run = %+v", j)
	}
}

func TestRunStopsWithItsContextAndTheManager(t *testing.T) {
	m := NewManager()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wait := func(ctx context.Context, _ func(int, int)) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if j, err := m.Run(ctx, 1, "k", wait); err != nil || j.State != Failed {
		t.Fatalf("cancelled run = %+v, %v", j, err)
	}

	started := make(chan struct{})
	ended := make(chan Job)
	go func() {
		j, _ := m.Run(context.Background(), 1, "k", func(ctx context.Context, p func(int, int)) (any, error) {
			close(started)
			return wait(ctx, p)
		})
		ended <- j
	}()
	<-started
	m.Close()
	select {
	case j := <-ended:
		if j.State != Failed {
			t.Fatalf("run after close = %+v", j)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the run")
	}
}

func TestCancelOwner(t *testing.T) {
	m, rec := newManager(t)
	m.ProgressInterval = 0

	// Finished job for owner 1.
	finished, err := m.Start(1, "done", func(context.Context, func(int, int)) (any, error) { return "ok", nil })
	if err != nil {
		t.Fatal(err)
	}
	rec.wait(t)

	// Running Start job for owner 1 that reports progress after cancellation to ensure no post-cancel notifications.
	started := make(chan struct{})
	exited := make(chan struct{})
	releaseExit := make(chan struct{})
	running, err := m.Start(1, "running", func(ctx context.Context, progress func(int, int)) (any, error) {
		close(started)
		<-ctx.Done()
		<-releaseExit
		progress(1, 2)
		close(exited)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started

	// Running Run job for owner 1.
	runStarted := make(chan struct{})
	runResult := make(chan Job, 1)
	go func() {
		j, err := m.Run(context.Background(), 1, "sync", func(ctx context.Context, _ func(int, int)) (any, error) {
			close(runStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if err != nil {
			t.Error(err)
		}
		runResult <- j
	}()
	<-runStarted

	// Running jobs for owner 2 and Everyone that must remain untouched.
	otherRelease := make(chan struct{})
	otherStarted := make(chan struct{})
	otherJob, err := m.Start(2, "running", func(ctx context.Context, _ func(int, int)) (any, error) {
		close(otherStarted)
		select {
		case <-otherRelease:
			return "other", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-otherStarted
	defer close(otherRelease)

	sharedRelease := make(chan struct{})
	sharedStarted := make(chan struct{})
	sharedResult := make(chan Job, 1)
	go func() {
		j, err := m.Run(context.Background(), Everyone, "shared", func(ctx context.Context, _ func(int, int)) (any, error) {
			close(sharedStarted)
			select {
			case <-sharedRelease:
				return "shared", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		if err != nil {
			t.Error(err)
		}
		sharedResult <- j
	}()
	<-sharedStarted
	defer close(sharedRelease)

	// CancelOwner(Everyone) must be a no-op.
	m.CancelOwner(Everyone)

	// CancelOwner(1) must return immediately without blocking on releaseExit.
	m.CancelOwner(1)

	// Owner 1's Run job exits with Failed.
	select {
	case j := <-runResult:
		if j.State != Failed {
			t.Fatalf("cancelled Run job = %+v, want Failed", j)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CancelOwner did not cancel Run job")
	}

	// Owner 1's records are immediately gone from Get and List.
	for _, id := range []string{finished.ID, running.ID} {
		if _, err := m.Get(1, id); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("owner 1 job %s still retrievable: %v", id, err)
		}
	}
	for _, j := range m.List(1) {
		if j.Owner == 1 {
			t.Fatalf("owner 1 job still listed: %+v", j)
		}
	}

	// Let the cancelled Start job finish winding down and verify it does not reappear or emit completion.
	close(releaseExit)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled Start job did not exit")
	}

	// Wait briefly to ensure run's post-call lock section has completed.
	m.mu.Lock()
	_, runningStillInMap := m.jobs[running.ID]
	_, cancelStillInMap := m.cancels[running.ID]
	m.mu.Unlock()
	if runningStillInMap || cancelStillInMap {
		t.Fatalf("cancelled job reappeared in manager maps: jobs=%v cancels=%v", runningStillInMap, cancelStillInMap)
	}
	if _, err := m.Get(1, running.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("cancelled job retrievable after exit: %v", err)
	}
	rec.mu.Lock()
	for _, s := range rec.seen {
		if s.ID == running.ID && (s.State != Running || s.Done != 0) {
			rec.mu.Unlock()
			t.Fatalf("unexpected notification after CancelOwner: %+v", s)
		}
	}
	rec.mu.Unlock()

	// Owner 2 and Everyone jobs are still running.
	if got, err := m.Get(2, otherJob.ID); err != nil || got.State != Running {
		t.Fatalf("owner 2 job affected: got=%+v err=%v", got, err)
	}
	var sharedFound bool
	for _, j := range m.List(2) {
		if j.Owner == Everyone && j.State == Running {
			sharedFound = true
		}
	}
	if !sharedFound {
		t.Fatal("Everyone job affected by CancelOwner")
	}
}

func TestAdminsScope(t *testing.T) {
	m, rec := newManager(t)
	release := make(chan struct{})
	started := make(chan struct{})
	j, err := m.Start(Admins, "maint", func(ctx context.Context, progress func(int, int)) (any, error) {
		close(started)
		progress(1, 2)
		select {
		case <-release:
			return "verified", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil || j.Owner != Admins || j.State != Running {
		t.Fatalf("Start(Admins) = %+v, %v", j, err)
	}
	<-started

	// Duplicate Admins job of the same kind returns ErrConflict.
	if _, err := m.Start(Admins, "maint", nil); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate Admins job err = %v, want ErrConflict", err)
	}

	// CancelOwner(Admins) and CancelOwner(user) must leave the Admins job running.
	m.CancelOwner(Admins)
	m.CancelOwner(1)

	// Admins see it via GetFor/ListFor; non-admins do not see it via Get/List/GetFor/ListFor.
	if got, err := m.GetFor(1, true, j.ID); err != nil || got.ID != j.ID {
		t.Fatalf("admin1 GetFor = %+v, %v", got, err)
	}
	if got, err := m.GetFor(2, true, j.ID); err != nil || got.ID != j.ID {
		t.Fatalf("admin2 GetFor = %+v, %v", got, err)
	}
	if got := m.ListFor(2, true); len(got) != 1 || got[0].ID != j.ID {
		t.Fatalf("admin2 ListFor = %+v", got)
	}
	if _, err := m.GetFor(3, false, j.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("non-admin GetFor err = %v, want ErrNotFound", err)
	}
	if _, err := m.Get(3, j.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("non-admin Get err = %v, want ErrNotFound", err)
	}
	if got := m.ListFor(3, false); len(got) != 0 {
		t.Fatalf("non-admin ListFor = %+v, want empty", got)
	}
	if got := m.List(3); len(got) != 0 {
		t.Fatalf("non-admin List = %+v, want empty", got)
	}

	close(release)
	end := rec.wait(t)
	if end.ID != j.ID || end.State != Succeeded || end.Result != "verified" {
		t.Fatalf("end = %+v", end)
	}

	// After finishing, a new Admins job of the same kind can start.
	next, err := m.Start(Admins, "maint", func(context.Context, func(int, int)) (any, error) { return "again", nil })
	if err != nil {
		t.Fatalf("second Admins job after finish: %v", err)
	}
	rec.wait(t)
	if got, err := m.GetFor(2, true, next.ID); err != nil || got.State != Succeeded {
		t.Fatalf("second Admins job GetFor = %+v, %v", got, err)
	}
}

func TestAdminsScopeBoundedPrunedAndClosed(t *testing.T) {
	// keepFinished trimming for Admins jobs.
	m, rec := newManager(t)
	var last Job
	for range 3 * keepFinished {
		var err error
		last, err = m.Start(Admins, "maint", func(context.Context, func(int, int)) (any, error) { return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		rec.wait(t)
	}
	if got := m.ListFor(1, true); len(got) != keepFinished {
		t.Fatalf("%d Admins jobs kept, want %d", len(got), keepFinished)
	}
	if _, err := m.GetFor(1, true, last.ID); err != nil {
		t.Fatalf("latest Admins job dropped: %v", err)
	}

	// Keep expiry pruning for Admins jobs.
	m.Keep = 0
	if _, err := m.GetFor(1, true, last.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("expired Admins job still retrievable: %v", err)
	}
	if got := m.ListFor(1, true); len(got) != 0 {
		t.Fatalf("expired Admins jobs still listed: %+v", got)
	}

	// Manager.Close cancels running Admins jobs and waits for them to exit.
	m2 := NewManager()
	started := make(chan struct{})
	stopped := make(chan struct{})
	if _, err := m2.Start(Admins, "maint", func(ctx context.Context, _ func(int, int)) (any, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	<-started
	m2.Close()
	select {
	case <-stopped:
	default:
		t.Fatal("Close returned before Admins job stopped")
	}
	if _, err := m2.Start(Admins, "maint", nil); err == nil {
		t.Fatal("closed manager started an Admins job")
	}
}

func TestCancelOwnerNoGhostNotifications(t *testing.T) {
	const rounds = 200
	m := NewManager()
	m.ProgressInterval = 0
	t.Cleanup(m.Close)

	var (
		cancelled atomic.Bool
		ghostMu   sync.Mutex
		ghosts    []Job
	)
	m.OnChange = func(j Job) {
		if j.Owner != 1 {
			return
		}
		if cancelled.Load() {
			ghostMu.Lock()
			ghosts = append(ghosts, j)
			ghostMu.Unlock()
		}
		runtime.Gosched()
		if cancelled.Load() {
			ghostMu.Lock()
			ghosts = append(ghosts, j)
			ghostMu.Unlock()
		}
	}

	for round := range rounds {
		cancelled.Store(false)
		started := make(chan struct{})
		releaseExit := make(chan struct{})
		exited := make(chan struct{})

		_, err := m.Start(1, "stress", func(ctx context.Context, progress func(int, int)) (any, error) {
			close(started)
			for i := 1; ctx.Err() == nil; i++ {
				progress(i, 1000)
				if i%4 == 0 {
					runtime.Gosched()
				}
			}
			<-releaseExit
			close(exited)
			return nil, ctx.Err()
		})
		if err != nil {
			t.Fatalf("round %d: Start failed: %v", round, err)
		}
		<-started

		cancelDone := make(chan struct{})
		go func() {
			m.CancelOwner(1)
			cancelled.Store(true)
			close(cancelDone)
		}()

		select {
		case <-cancelDone:
		case <-time.After(2 * time.Second):
			close(releaseExit)
			t.Fatalf("round %d: CancelOwner blocked on unexited job func", round)
		}

		// Allow any racing notification goroutine to run before releasing exit.
		close(releaseExit)
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: cancelled job did not exit", round)
		}
	}

	ghostMu.Lock()
	defer ghostMu.Unlock()
	if len(ghosts) != 0 {
		t.Fatalf("received %d ghost OnChange notifications after CancelOwner returned (first=%+v)", len(ghosts), ghosts[0])
	}

	m.mu.Lock()
	remainingLocks := len(m.notifyMu)
	m.mu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("notifyMu still has %d entries after all notifications and cancellations finished", remainingLocks)
	}
}

func TestStartGuarded(t *testing.T) {
	t.Run("check_error_aborts_without_notifying", func(t *testing.T) {
		m, rec := newManager(t)
		sentinel := errors.New("revoked")
		var fnCalled atomic.Bool
		_, err := m.StartGuarded(1, "import", func(context.Context) error {
			return sentinel
		}, func(context.Context, func(int, int)) (any, error) {
			fnCalled.Store(true)
			return nil, nil
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("StartGuarded err = %v, want %v", err, sentinel)
		}
		if fnCalled.Load() {
			t.Fatal("job func ran despite failed check")
		}
		if got := m.List(1); len(got) != 0 {
			t.Fatalf("aborted job still listed: %+v", got)
		}
		rec.mu.Lock()
		seen := len(rec.seen)
		rec.mu.Unlock()
		if seen != 0 {
			t.Fatalf("aborted job emitted %d OnChange notifications, want 0", seen)
		}
	})

	t.Run("cancel_owner_during_check_returns_err_cancelled", func(t *testing.T) {
		m, rec := newManager(t)
		inCheck := make(chan struct{})
		releaseCheck := make(chan struct{})
		var fnCalled atomic.Bool

		errCh := make(chan error, 1)
		go func() {
			_, err := m.StartGuarded(1, "import", func(ctx context.Context) error {
				close(inCheck)
				<-releaseCheck
				// Simulate a check that completed just as CancelOwner ran.
				return nil
			}, func(context.Context, func(int, int)) (any, error) {
				fnCalled.Store(true)
				return nil, nil
			})
			errCh <- err
		}()

		<-inCheck
		m.CancelOwner(1)
		close(releaseCheck)

		select {
		case err := <-errCh:
			if !errors.Is(err, ErrCancelled) {
				t.Fatalf("StartGuarded err = %v, want ErrCancelled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartGuarded")
		}
		if fnCalled.Load() {
			t.Fatal("job func ran after CancelOwner during check")
		}
		if got := m.List(1); len(got) != 0 {
			t.Fatalf("cancelled job still listed: %+v", got)
		}
		rec.mu.Lock()
		seen := len(rec.seen)
		rec.mu.Unlock()
		if seen != 0 {
			t.Fatalf("cancelled job emitted %d OnChange notifications, want 0", seen)
		}
	})
}
