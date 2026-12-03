package schedule

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// task records runs and reports the last one as the loop's "last run".
type task struct {
	mu   sync.Mutex
	runs []time.Time
	fail bool
	ran  chan struct{}
}

func newTask() *task { return &task{ran: make(chan struct{}, 100)} }

func (t *task) last() (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.runs) == 0 {
		return time.Time{}, false
	}
	return t.runs[len(t.runs)-1], true
}

func (t *task) run(context.Context) error {
	t.mu.Lock()
	fail := t.fail
	if !fail {
		t.runs = append(t.runs, time.Now())
	}
	t.mu.Unlock()
	t.ran <- struct{}{}
	if fail {
		return errors.New("failed")
	}
	return nil
}

func (t *task) wait(tb testing.TB) {
	tb.Helper()
	select {
	case <-t.ran:
	case <-time.After(5 * time.Second):
		tb.Fatal("task did not run")
	}
}

func (t *task) quiet(tb testing.TB, d time.Duration) {
	tb.Helper()
	select {
	case <-t.ran:
		tb.Fatal("task ran")
	case <-time.After(d):
	}
}

func TestRunsAtOnceWhenNeverRun(t *testing.T) {
	tk := newTask()
	l := Start(time.Hour, tk.last, tk.run)
	defer l.Close()
	tk.wait(t)
	tk.quiet(t, 50*time.Millisecond)
}

func TestWaitsFromTheLastRun(t *testing.T) {
	tk := newTask()
	tk.runs = []time.Time{time.Now()} // as if just before a restart
	l := Start(time.Hour, tk.last, tk.run)
	defer l.Close()
	tk.quiet(t, 50*time.Millisecond)
}

func TestZeroPausesUntilSetEvery(t *testing.T) {
	tk := newTask()
	l := Start(0, tk.last, tk.run)
	defer l.Close()
	tk.quiet(t, 50*time.Millisecond)

	l.SetEvery(20 * time.Millisecond)
	tk.wait(t)
	tk.wait(t)

	l.SetEvery(0)
	for len(tk.ran) > 0 {
		<-tk.ran
	}
	// A run the loop had already begun may still finish; one that kept
	// going would run about five times in this window.
	runs := 0
	for end := time.After(100 * time.Millisecond); ; {
		select {
		case <-tk.ran:
			runs++
			continue
		case <-end:
		}
		break
	}
	if runs > 1 {
		t.Fatalf("%d runs after pausing", runs)
	}
}

func TestShorterPeriodTakesEffectWhileWaiting(t *testing.T) {
	tk := newTask()
	tk.runs = []time.Time{time.Now()}
	l := Start(time.Hour, tk.last, tk.run)
	defer l.Close()
	l.SetEvery(10 * time.Millisecond)
	tk.wait(t)
}

func TestFailureIsRetriedAfterAPeriod(t *testing.T) {
	tk := newTask()
	tk.fail = true
	l := Start(30*time.Millisecond, tk.last, tk.run)
	defer l.Close()
	tk.wait(t)
	start := time.Now()
	tk.wait(t)
	if d := time.Since(start); d < 20*time.Millisecond {
		t.Fatalf("retried after %v", d)
	}
}

func TestCloseCancelsARun(t *testing.T) {
	started := make(chan struct{})
	l := Start(time.Hour, func() (time.Time, bool) { return time.Time{}, false }, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	<-started
	l.Close() // returns only once the run saw the cancellation
}
