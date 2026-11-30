package images

import (
	"context"
	"errors"
	"sync"
)

// ErrStopped is returned for a call that could not start because the
// owner of the Flight is shutting down.
var ErrStopped = errors.New("images: shutting down")

// Flight runs one function per key at a time; callers that arrive while it
// runs share its result. The reader, prefetch and downloads ask for the
// same images, and each should reach the site once. The call runs on its
// own goroutine, so any caller, the first included, may give up through
// its context while the call goes on for the others; fn must therefore not
// depend on any one caller's context.
type Flight[T any] struct {
	// Go starts a call; it reports false when calls may no longer start.
	// The default is a plain go statement. Set it before the first Do.
	Go func(func()) bool

	mu    sync.Mutex
	calls map[string]*flightCall[T]
}

type flightCall[T any] struct {
	done chan struct{}
	v    T
	err  error
}

func (g *Flight[T]) Do(ctx context.Context, key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[string]*flightCall[T]{}
	}
	c, ok := g.calls[key]
	if !ok {
		c = &flightCall[T]{done: make(chan struct{})}
		run := func() {
			c.v, c.err = fn()
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(c.done)
		}
		if g.Go == nil {
			go run()
		} else if !g.Go(run) {
			g.mu.Unlock()
			var zero T
			return zero, ErrStopped
		}
		g.calls[key] = c
	}
	g.mu.Unlock()
	select {
	case <-c.done:
		return c.v, c.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
