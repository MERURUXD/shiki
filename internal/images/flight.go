package images

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStopped is returned for a call that could not start because the
// owner of the Flight is shutting down.
var ErrStopped = errors.New("images: shutting down")

// Flight runs one function per key at a time; callers that arrive while it
// runs share its result. The reader, prefetch and downloads ask for the
// same images, and each should reach the site once. The call runs on its
// own goroutine with its own context, so any caller, the first included,
// may give up through its context while the call goes on for the others.
//
// A caller that keeps the call (the reader, whose page fills the cache for
// its next visit) lets it run to the end after leaving, up to MaxDetached
// concurrent detached calls and DetachedTimeout per detached period. A call
// that only callers who do not keep it ever waited for (downloads, which a
// pause cancels) is cancelled once the last of them leaves.
type Flight[T any] struct {
	// Go starts a call; it reports false when calls may no longer start.
	// The default is a plain go statement. Set it before the first Do.
	Go func(func()) bool
	// Context is the parent of every call's context, so that calls end
	// with their owner. The default is context.Background. Set it before
	// the first Do.
	Context context.Context
	// MaxDetached bounds how many kept calls may keep running after their
	// last caller leaves. Zero means unlimited. Set it before the first Do.
	MaxDetached int
	// DetachedTimeout, when positive, bounds how long a kept call may keep
	// running after its last caller leaves before it is cancelled. Set it
	// before the first Do.
	DetachedTimeout time.Duration

	mu       sync.Mutex
	calls    map[string]*flightCall[T]
	detached int
}

type flightCall[T any] struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiting     int         // callers still waiting
	kept        atomic.Bool // some caller asked for the call to finish regardless
	detached    bool        // currently occupying a detached slot (waiting == 0)
	detachGen   uint64      // generation counter to ignore stale timeout callbacks
	detachTimer *time.Timer // grace timeout while detached
	finished    bool        // set once the background call finishes
	v           T
	err         error
}

type keptKey struct{}

// Kept reports whether a caller kept the Flight call running under ctx,
// so far: a result some caller keeps is worth caching for later.
func Kept(ctx context.Context) bool {
	k, _ := ctx.Value(keptKey{}).(*atomic.Bool)
	return k != nil && k.Load()
}

// Do returns the result of fn for key, running it unless a call for key is
// in progress. fn gets the call's context; see Flight for when it ends.
func (g *Flight[T]) Do(ctx context.Context, key string, keep bool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[string]*flightCall[T]{}
	}
	c, ok := g.calls[key]
	if !ok {
		parent := g.Context
		if parent == nil {
			parent = context.Background()
		}
		c = &flightCall[T]{done: make(chan struct{})}
		callCtx, cancel := context.WithCancel(context.WithValue(parent, keptKey{}, &c.kept))
		c.cancel = cancel
		// Joined before it starts, so fn sees whether this caller keeps it.
		c.join(keep)
		run := func() {
			c.v, c.err = fn(callCtx)
			cancel()
			g.mu.Lock()
			c.finished = true
			g.releaseDetachedLocked(c)
			g.forget(key, c)
			g.mu.Unlock()
			close(c.done)
		}
		if g.Go == nil {
			go run()
		} else if !g.Go(run) {
			g.mu.Unlock()
			cancel()
			return zero, ErrStopped
		}
		g.calls[key] = c
	} else {
		if c.detached {
			g.releaseDetachedLocked(c)
		}
		c.join(keep)
	}
	g.mu.Unlock()
	select {
	case <-c.done:
		return c.v, c.err
	case <-ctx.Done():
		g.mu.Lock()
		c.waiting--
		if !c.finished && c.waiting == 0 {
			if !c.kept.Load() || (g.MaxDetached > 0 && g.detached >= g.MaxDetached) {
				c.cancel()
				g.forget(key, c) // later callers start afresh, not on a dying call
			} else {
				c.detached = true
				c.detachGen++
				gen := c.detachGen
				g.detached++
				if g.DetachedTimeout > 0 {
					c.detachTimer = time.AfterFunc(g.DetachedTimeout, func() {
						g.mu.Lock()
						defer g.mu.Unlock()
						if !c.detached || c.detachGen != gen || c.finished {
							return
						}
						g.releaseDetachedLocked(c)
						c.cancel()
						g.forget(key, c)
					})
				}
			}
		}
		g.mu.Unlock()
		return zero, ctx.Err()
	}
}

// Waiting reports how many callers wait for key's call. Tests use it to hold
// a call open until every caller has joined.
func (g *Flight[T]) Waiting(key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.calls[key]; c != nil {
		return c.waiting
	}
	return 0
}

// join counts a caller in; g.mu must be held.
func (c *flightCall[T]) join(keep bool) {
	c.waiting++
	if keep {
		c.kept.Store(true)
	}
}

// releaseDetachedLocked returns a detached call's slot and stops its grace
// timer; g.mu must be held.
func (g *Flight[T]) releaseDetachedLocked(c *flightCall[T]) {
	if !c.detached {
		return
	}
	c.detached = false
	g.detached--
	if c.detachTimer != nil {
		c.detachTimer.Stop()
		c.detachTimer = nil
	}
}

func (g *Flight[T]) forget(key string, c *flightCall[T]) {
	if g.calls[key] == c {
		delete(g.calls, key)
	}
}
