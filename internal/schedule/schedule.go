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

// Loop runs one task on a period.
type Loop struct {
	last func() (time.Time, bool)
	run  func(ctx context.Context) error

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
	ctx, cancel := context.WithCancel(context.Background())
	l := &Loop{last: last, run: run, every: every, retime: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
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
		var due <-chan time.Time
		stop := func() bool { return false }
		if every > 0 {
			var wait time.Duration
			if last, ok := l.last(); ok {
				wait = time.Until(last.Add(every))
			}
			if !failed.IsZero() {
				wait = max(wait, time.Until(failed.Add(min(every, maxRetryWait))))
			}
			t := time.NewTimer(max(wait, 0))
			due, stop = t.C, t.Stop
		}
		select {
		case <-ctx.Done():
			stop()
			return
		case <-l.retime:
			stop()
			continue
		case <-due:
		}
		if err := l.run(ctx); err != nil {
			failed = time.Now()
		} else {
			failed = time.Time{}
		}
	}
}
