package sources_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

type repoIconEnv struct {
	ctx    context.Context
	m      *sources.Manager
	cache  *images.Cache
	repoID int64
	key    string
}

func newRepoIconEnv(t *testing.T, withCache bool, iconSum string, handler http.HandlerFunc) *repoIconEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))

	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	var cache *images.Cache
	if withCache {
		cache, err = images.Open(filepath.Join(dir, "images"), 8<<20)
		if err != nil {
			t.Fatal(err)
		}
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ix := sources.Index{
		Name: "synthetic-icon-repo",
		Plugins: []sources.IndexEntry{{
			ID:      "icon-plugin",
			Version: "1.0.0",
			ABI:     1,
			SHA256:  iconSum,
			Size:    int64(len(minimalPNG)),
			URL:     "plugins/icon-plugin-1.0.0.wasm",
			Icon:    &sources.IndexFile{URL: "icons/icon-plugin.png", SHA256: iconSum},
		}},
	}
	data, sig, err := sources.SignIndex(priv, ix)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repo/index.json":
			_, _ = w.Write(data)
		case "/repo/index.json.sig":
			_, _ = w.Write(sig)
		case "/repo/icons/icon-plugin.png":
			handler(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	m, err := sources.New(sources.Config{
		DB:      db,
		Runtime: rt,
		Dir:     filepath.Join(dir, "plugins"),
		HTTP:    srv.Client(),
		Images:  cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	added, _, err := m.AddRepo(ctx, srv.URL+"/repo/index.json", sources.FormatPublicKey(pub))
	if err != nil {
		t.Fatalf("AddRepo: %v", err)
	}
	return &repoIconEnv{
		ctx:    ctx,
		m:      m,
		cache:  cache,
		repoID: added.ID,
		key:    "repo-icon/" + iconSum,
	}
}

// waitJoined waits until n callers share the icon's fetch. A handler that
// answers only afterwards serves them all with one request, however late the
// scheduler runs some of them.
func (e *repoIconEnv) waitJoined(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "every caller to join the icon fetch", func() bool {
		return sources.FetchWaiting(e.m, e.key) == n
	})
}

func readIconBytes(t *testing.T, im *images.Image) []byte {
	t.Helper()
	defer im.Close()
	b, err := io.ReadAll(im.Body)
	if err != nil {
		t.Fatalf("read icon body: %v", err)
	}
	return b
}

func TestRepoIconSingleflightColdAndHotCache(t *testing.T) {
	t.Parallel()
	const concurrency = 20
	iconSum := sha(minimalPNG)

	var (
		upstreamHits atomic.Int32
		inFlight     atomic.Int32
		maxInFlight  atomic.Int32
	)
	release := make(chan struct{})
	env := newRepoIconEnv(t, true, iconSum, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := maxInFlight.Load(); n > m && !maxInFlight.CompareAndSwap(m, n); m = maxInFlight.Load() {
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(minimalPNG)
	})

	type result struct {
		data        []byte
		contentType string
		modTime     time.Time
		err         error
	}

	// afterStart runs once the callers are released, before runBurst waits for them.
	runBurst := func(afterStart func()) []result {
		start := make(chan struct{})
		res := make([]result, concurrency)
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				im, err := env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
				if err != nil {
					res[idx] = result{err: err}
					return
				}
				res[idx] = result{
					data:        readIconBytes(t, im),
					contentType: im.ContentType,
					modTime:     im.ModTime,
				}
			}(i)
		}
		close(start)
		afterStart()
		wg.Wait()
		return res
	}

	coldStart := time.Now()
	cold := runBurst(func() {
		env.waitJoined(t, concurrency)
		close(release)
	})
	coldElapsed := time.Since(coldStart)

	t.Logf("cold burst concurrency=%d upstreamHits=%d maxInFlight=%d elapsed=%v",
		concurrency, upstreamHits.Load(), maxInFlight.Load(), coldElapsed)

	var firstMod time.Time
	for i, r := range cold {
		if r.err != nil {
			t.Fatalf("cold caller %d failed: %v", i, r.err)
		}
		if !bytes.Equal(r.data, minimalPNG) {
			t.Fatalf("cold caller %d bytes mismatch", i)
		}
		if r.contentType != "image/png" {
			t.Fatalf("cold caller %d ContentType = %q, want image/png", i, r.contentType)
		}
		if r.modTime.IsZero() {
			t.Fatalf("cold caller %d ModTime is zero, want non-zero timestamp", i)
		}
		if i == 0 {
			firstMod = r.modTime.UTC().Truncate(time.Second)
		} else if got := r.modTime.UTC().Truncate(time.Second); !got.Equal(firstMod) {
			t.Fatalf("cold caller %d ModTime = %v, want %v (second precision)", i, got, firstMod)
		}
	}

	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("cold upstreamHits = %d, want 1", got)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("cold maxInFlight = %d, want 1", got)
	}
	if !env.cache.Has(env.key) {
		t.Fatalf("expected cache to hold %q after cold fetch", env.key)
	}

	// Hot cache burst: must trigger 0 additional upstream requests.
	hotStart := time.Now()
	hot := runBurst(func() {})
	hotElapsed := time.Since(hotStart)
	for i, r := range hot {
		if r.err != nil {
			t.Fatalf("hot caller %d failed: %v", i, r.err)
		}
		if !bytes.Equal(r.data, minimalPNG) {
			t.Fatalf("hot caller %d bytes mismatch", i)
		}
		if r.contentType != "image/png" {
			t.Fatalf("hot caller %d ContentType = %q, want image/png", i, r.contentType)
		}
		if r.modTime.IsZero() {
			t.Fatalf("hot caller %d ModTime is zero", i)
		}
	}
	t.Logf("hot burst concurrency=%d upstreamHits=%d elapsed=%v",
		concurrency, upstreamHits.Load(), hotElapsed)
	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("hot upstreamHits = %d, want 1 (0 new upstream requests)", got)
	}
}

func TestRepoIconUncachedCancelAbortsUpstream(t *testing.T) {
	t.Parallel()
	const concurrency = 4
	iconSum := sha(minimalPNG)

	var (
		upstreamHits atomic.Int32
		inFlight     atomic.Int32
		dropped      atomic.Int32
	)
	gate := make(chan struct{})
	var closeGate sync.Once
	t.Cleanup(func() { closeGate.Do(func() { close(gate) }) })

	env := newRepoIconEnv(t, false, iconSum, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		inFlight.Add(1)
		defer inFlight.Add(-1)
		select {
		case <-r.Context().Done():
			dropped.Add(1)
			return
		case <-gate:
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(minimalPNG)
		}
	})

	cancels := make([]context.CancelFunc, concurrency)
	errs := make(chan error, concurrency)
	for i := range concurrency {
		cctx, cancel := context.WithCancel(env.ctx)
		cancels[i] = cancel
		go func() {
			_, err := env.m.RepoIcon(cctx, env.repoID, "icon-plugin")
			errs <- err
		}()
	}

	waitFor(t, "uncached icon request in flight", func() bool {
		return inFlight.Load() >= 1
	})
	env.waitJoined(t, concurrency)

	for _, cancel := range cancels {
		cancel()
	}
	for i := range concurrency {
		select {
		case err := <-errs:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller %d err = %v, want context.Canceled", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for cancelled caller %d", i)
		}
	}

	waitFor(t, "uncached upstream request aborted", func() bool {
		return inFlight.Load() == 0 && dropped.Load() == upstreamHits.Load()
	})
	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("uncached cancel upstreamHits = %d, want 1", got)
	}
	if got := dropped.Load(); got != 1 {
		t.Fatalf("uncached cancel dropped = %d, want 1", got)
	}
}

func TestRepoIconErrorsNotCachedAndRetryable(t *testing.T) {
	t.Run("digest_mismatch", func(t *testing.T) {
		t.Parallel()
		const concurrency = 8
		release := make(chan struct{})
		iconSum := sha(minimalPNG)
		var serveGood atomic.Bool
		var hits atomic.Int32

		env := newRepoIconEnv(t, true, iconSum, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			if serveGood.Load() {
				_, _ = w.Write(minimalPNG)
				return
			}
			_, _ = w.Write(append(bytes.Clone(minimalPNG), 0x00))
		})

		errs := make([]error, concurrency)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
			}(i)
		}
		close(start)
		env.waitJoined(t, concurrency)
		close(release)
		wg.Wait()

		for i, err := range errs {
			var fe *sources.FetchError
			if !errors.As(err, &fe) {
				t.Fatalf("caller %d err = %v, want *sources.FetchError", i, err)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("digest mismatch upstreamHits = %d, want 1", got)
		}
		if env.cache.Has(env.key) {
			t.Fatalf("digest mismatch must not populate cache")
		}

		// Subsequent retry after upstream recovery must succeed and populate cache.
		serveGood.Store(true)
		im, err := env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
		if err != nil {
			t.Fatalf("retry after digest mismatch failed: %v", err)
		}
		if !bytes.Equal(readIconBytes(t, im), minimalPNG) {
			t.Fatalf("retry icon bytes mismatch")
		}
		if !env.cache.Has(env.key) {
			t.Fatalf("expected cache to hold %q after successful retry", env.key)
		}
	})

	t.Run("invalid_format", func(t *testing.T) {
		t.Parallel()
		const concurrency = 8
		release := make(chan struct{})
		badPayload := []byte("<html>not an image</html>")
		badSum := sha(badPayload)
		var hits atomic.Int32

		env := newRepoIconEnv(t, true, badSum, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(badPayload)
		})

		errs := make([]error, concurrency)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
			}(i)
		}
		close(start)
		env.waitJoined(t, concurrency)
		close(release)
		wg.Wait()

		for i, err := range errs {
			var fe *sources.FetchError
			if !errors.As(err, &fe) {
				t.Fatalf("caller %d err = %v, want *sources.FetchError", i, err)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("invalid format upstreamHits = %d, want 1", got)
		}
		if env.cache.Has(env.key) {
			t.Fatalf("invalid icon format must not populate cache")
		}
	})

	t.Run("upstream_http_error", func(t *testing.T) {
		t.Parallel()
		const concurrency = 8
		release := make(chan struct{})
		iconSum := sha(minimalPNG)
		var serveGood atomic.Bool
		var hits atomic.Int32

		env := newRepoIconEnv(t, true, iconSum, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			if serveGood.Load() {
				_, _ = w.Write(minimalPNG)
				return
			}
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		})

		errs := make([]error, concurrency)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
			}(i)
		}
		close(start)
		env.waitJoined(t, concurrency)
		close(release)
		wg.Wait()

		for i, err := range errs {
			if err == nil {
				t.Fatalf("caller %d succeeded on HTTP 500, want error", i)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("upstream 500 upstreamHits = %d, want 1", got)
		}
		if env.cache.Has(env.key) {
			t.Fatalf("upstream 500 must not populate cache")
		}

		serveGood.Store(true)
		im, err := env.m.RepoIcon(env.ctx, env.repoID, "icon-plugin")
		if err != nil {
			t.Fatalf("retry after HTTP 500 failed: %v", err)
		}
		if !bytes.Equal(readIconBytes(t, im), minimalPNG) {
			t.Fatalf("retry icon bytes mismatch")
		}
	})
}
