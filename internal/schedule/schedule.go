// Package schedule runs a task periodically. The next run is timed from
// when the task last ran, as the task itself reports it, so restarting the
// server neither runs it early nor pushes it back; the period can change
// while the loop waits.
package schedule

import (
	"context"
	"sync"
	"time"
)

// maxRetryWait caps the wait after a failed run, so a long period does not
// leave a failure unretried for days.
const maxRetryWait = time.Hour

// recheck is how often a waiting loop looks at the clock. Timers stand still
// while the machine sleeps, so one set for the whole wait would run the task
// late by as long as the machine slept.
const recheck = time.Minute

// Loop runs one task on a period.
type Loop struct {
	last func() (time.Time, bool)
	run  func(ctx context.Context) error
	// now is the wall clock, with no monotonic reading, which stands still
	// during sleep as timers do.
	now func() time.Time

	mu    sync.Mutex
	every time.Duration

	retime chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
}

// Start runs run whenever it last ran every ago; last reports when that
// was, false if never, in which case run starts at once. A zero every
// pauses the loop until SetEvery. A failed run is retried after every or an
// hour, whichever is shorter.
func Start(every time.Duration, last func() (time.Time, bool), run func(ctx context.Context) error) *Loop {
	return start(every, last, run, func() time.Time { return time.Now().Round(0) })
}

func start(every time.Duration, last func() (time.Time, bool), run func(ctx context.Context) error, now func() time.Time) *Loop {
	ctx, cancel := context.WithCancel(context.Background())
	l := &Loop{last: last, run: run, now: now, every: every, retime: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	go l.loop(ctx)
	return l
}

// SetEvery changes the period; zero pauses. A run in progress finishes
// first.
func (l *Loop) SetEvery(every time.Duration) {
	l.mu.Lock()
	l.every = every
	l.mu.Unlock()
	select {
	case l.retime <- struct{}{}:
	default:
	}
}

// Close stops the loop and waits for a run in progress, whose context it
// cancels.
func (l *Loop) Close() {
	l.cancel()
	<-l.done
}

func (l *Loop) loop(ctx context.Context) {
	defer close(l.done)
	var failed time.Time
	for {
		l.mu.Lock()
		every := l.every
		l.mu.Unlock()
		var wait time.Duration
		if every > 0 {
			if last, ok := l.last(); ok {
				wait = last.Add(every).Sub(l.now())
			}
			if !failed.IsZero() {
				wait = max(wait, failed.Add(min(every, maxRetryWait)).Sub(l.now()))
			}
		}
		if !l.sleep(ctx, every > 0, wait) {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if err := l.run(ctx); err != nil {
			failed = l.now()
		} else {
			failed = time.Time{}
		}
	}
}

// sleep waits until the task is due: once wait has passed by the clock or by
// the timers, whichever is first, so a clock set back does not put the task
// off. It reports false when ctx ends or the period changes before that,
// which is all it waits for when due is false.
func (l *Loop) sleep(ctx context.Context, due bool, wait time.Duration) bool {
	timer, clock := time.Now().Add(wait), l.now().Add(wait)
	for {
		var wake <-chan time.Time
		stop := func() bool { return false }
		if due {
			left := min(time.Until(timer), clock.Sub(l.now()))
			t := time.NewTimer(min(max(left, 0), recheck))
			wake, stop = t.C, t.Stop
		}
		select {
		case <-ctx.Done():
			stop()
			return false
		case <-l.retime:
			stop()
			return false
		case <-wake:
			if time.Until(timer) <= 0 || !l.now().Before(clock) {
				return true
			}
		}
	}
}
