package sources_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
)

type gatedPluginLoad struct {
	*plugin.Runtime
	hash     string
	prepared map[string]*plugin.Plugin
	entered  chan struct{}
	release  chan struct{}
	calls    atomic.Int32
}

func (g *gatedPluginLoad) Load(ctx context.Context, wasm []byte) (*plugin.Plugin, error) {
	hash := sha(wasm)
	if hash == g.hash {
		if g.calls.Add(1) == 1 {
			close(g.entered)
		}
		<-g.release
	}
	if p := g.prepared[hash]; p != nil {
		return p, nil
	}
	return g.Runtime.Load(ctx, wasm)
}

type coldBrowseFixture struct {
	env      *env
	manager  *sources.Manager
	gate     *gatedPluginLoad
	release  func()
	requests sync.WaitGroup
}

func newColdBrowseFixture(t *testing.T, update []byte) *coldBrowseFixture {
	t.Helper()
	e := newEnv(t)
	cold := plugintest.Fiction(t, map[string]string{"pluginID": "cold", "sourceKey": "cold"})
	if _, err := e.m.InstallFile(e.ctx, cold); err != nil {
		t.Fatal(err)
	}
	e.m.Close()

	gate := &gatedPluginLoad{Runtime: e.rt, hash: sha(cold), prepared: map[string]*plugin.Plugin{},
		entered: make(chan struct{}), release: make(chan struct{})}
	// Prepare the modules before starting the gate so the timed assertions
	// measure manager synchronization even under the race detector.
	for _, wasm := range [][]byte{cold, update} {
		if wasm == nil {
			continue
		}
		p, err := e.rt.Load(e.ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		gate.prepared[sha(wasm)] = p
	}
	m, err := sources.New(sources.Config{DB: e.db, Runtime: gate, Dir: e.dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	f := &coldBrowseFixture{env: e, manager: m, gate: gate, release: sync.OnceFunc(func() { close(gate.release) })}
	t.Cleanup(func() {
		f.release()
		f.requests.Wait()
	})
	return f
}

type browseResult struct {
	items []model.Manga
	err   error
}

func (f *coldBrowseFixture) browse(ctx context.Context, id model.SourceID) <-chan browseResult {
	done := make(chan browseResult, 1)
	f.requests.Go(func() {
		items, _, err := f.manager.Browse(ctx, id, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		done <- browseResult{items: items, err: err}
	})
	return done
}

func awaitColdTest[T any](t *testing.T, done <-chan T, operation string) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", operation)
		var zero T
		return zero
	}
}

func assertBrowse(t *testing.T, result browseResult, url string) {
	t.Helper()
	if result.err != nil || len(result.items) != 2 || result.items[0].URL != url {
		t.Fatalf("browse = %+v, %v; want two items starting with %s", result.items, result.err, url)
	}
}

func TestCachedBrowseWhileAnotherPluginLoads(t *testing.T) {
	t.Parallel()
	f := newColdBrowseFixture(t, nil)
	if _, err := f.manager.InstallFile(t.Context(), plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	coldID, warmID := f.env.sourceID(t, "cold"), f.env.sourceID(t, "fiction")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := f.browse(ctx, coldID)
	awaitColdTest(t, f.gate.entered, "cold module entering load")

	assertBrowse(t, awaitColdTest(t, f.browse(t.Context(), warmID), "cached browse"), "/m/1")
	cancel()
	if err := awaitColdTest(t, first, "canceled cold browse").err; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cold browse: %v", err)
	}
	second := f.browse(t.Context(), coldID)
	f.release()
	assertBrowse(t, awaitColdTest(t, second, "remaining cold browse"), "/m/1")
	if got := f.gate.calls.Load(); got != 1 {
		t.Fatalf("loaded the cold module %d times, want 1", got)
	}
}

func TestPluginLifecycleDuringColdLoad(t *testing.T) {
	t.Parallel()
	t.Run("update", func(t *testing.T) {
		update := plugintest.Fiction(t, map[string]string{
			"pluginID": "cold", "sourceKey": "cold", "version": "1.1.0", "mangaPrefix": "/updated/",
		})
		f := newColdBrowseFixture(t, update)
		id := f.env.sourceID(t, "cold")
		pending := f.browse(t.Context(), id)
		awaitColdTest(t, f.gate.entered, "cold module entering load")

		done := make(chan error, 1)
		f.requests.Go(func() {
			_, err := f.manager.InstallFile(t.Context(), update)
			done <- err
		})
		if err := awaitColdTest(t, done, "plugin update"); err != nil {
			t.Fatal(err)
		}
		assertBrowse(t, awaitColdTest(t, f.browse(t.Context(), id), "updated browse"), "/updated/1")
		f.release()
		assertBrowse(t, awaitColdTest(t, pending, "pending browse after update"), "/updated/1")
	})

	t.Run("uninstall", func(t *testing.T) {
		f := newColdBrowseFixture(t, nil)
		id := f.env.sourceID(t, "cold")
		pending := f.browse(t.Context(), id)
		awaitColdTest(t, f.gate.entered, "cold module entering load")

		done := make(chan error, 1)
		f.requests.Go(func() { done <- f.manager.Uninstall(t.Context(), "cold") })
		if err := awaitColdTest(t, done, "plugin uninstall"); err != nil {
			t.Fatal(err)
		}
		f.release()
		if err := awaitColdTest(t, pending, "pending browse after uninstall").err; !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("pending browse after uninstall: %v", err)
		}
	})

	t.Run("close", func(t *testing.T) {
		f := newColdBrowseFixture(t, nil)
		id := f.env.sourceID(t, "cold")
		pending := f.browse(t.Context(), id)
		awaitColdTest(t, f.gate.entered, "cold module entering load")

		done := make(chan struct{})
		f.requests.Go(func() {
			f.manager.Close()
			close(done)
		})
		if err := awaitColdTest(t, pending, "pending browse during close").err; !errors.Is(err, plugin.ErrClosed) {
			t.Fatalf("pending browse during close: %v", err)
		}
		select {
		case <-done:
			t.Fatal("manager closed before plugin load returned")
		default:
		}
		f.release()
		awaitColdTest(t, done, "manager close")
		if err := awaitColdTest(t, f.browse(t.Context(), id), "browse after close").err; !errors.Is(err, plugin.ErrClosed) {
			t.Fatalf("browse after close: %v", err)
		}
	})
}
