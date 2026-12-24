package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func read(t *testing.T, c *Cache, key string) (*Image, []byte) {
	t.Helper()
	im, err := c.Get(key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer im.Close()
	b, err := io.ReadAll(im.Body)
	if err != nil {
		t.Fatal(err)
	}
	return im, b
}

func TestPutGet(t *testing.T) {
	t.Parallel()
	c, err := Open(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get("a"); !errors.Is(err, ErrMiss) {
		t.Fatalf("empty cache: %v", err)
	}
	data := []byte("\x89PNG fictional image bytes")
	if err := c.Put("a", "image/png", data); err != nil {
		t.Fatal(err)
	}
	im, got := read(t, c, "a")
	if !bytes.Equal(got, data) || im.ContentType != "image/png" || im.ETag != ETag(data) || im.Size != int64(len(data)) {
		t.Fatalf("got %+v %q", im, got)
	}
	if ETag(data) == ETag([]byte("other")) || ETag(data)[0] != '"' {
		t.Fatalf("etag %s", ETag(data))
	}
	// Replacing an entry keeps the size accounting right.
	if err := c.Put("a", "image/png", data[:5]); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(c.path("a")); c.Size() != info.Size() {
		t.Fatalf("size %d, file %d", c.Size(), info.Size())
	}
	if err := c.Put("b", "bad type", data); err == nil {
		t.Fatal("content type with a space")
	}
}

func TestLongContentTypeSurvivesCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, declared, want string
	}{
		{"long", "image/" + strings.Repeat("x", 600), "image/" + strings.Repeat("x", 600)},
		{"oversized", "image/" + strings.Repeat("x", 5000), "application/octet-stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, err := Open(dir, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			data := []byte{0, 1, 2, 3}
			fresh := FromBytes(tc.declared, data, time.Now())
			if err := c.Put("cover", tc.declared, data); err != nil {
				t.Fatal(err)
			}
			cached, body := read(t, c, "cover")
			if fresh.ContentType != tc.want || cached.ContentType != tc.want {
				t.Fatalf("Content-Type mismatch: fresh length %d, cached length %d, want type of length %d",
					len(fresh.ContentType), len(cached.ContentType), len(tc.want))
			}
			if cached.ETag != fresh.ETag || cached.Size != fresh.Size || !bytes.Equal(body, data) {
				t.Fatal("cache changed the ETag, size, or body")
			}
			c, err = Open(dir, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			cached, body = read(t, c, "cover")
			if cached.ContentType != tc.want || cached.ETag != fresh.ETag || !bytes.Equal(body, data) {
				t.Fatal("reopened cache changed the Content-Type, ETag, or body")
			}
		})
	}
}

func TestLegacyContentTypeHeaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte{0, 1, 2, 3}
	longType := "image/" + strings.Repeat("a", 600)
	for key, contentType := range map[string]string{"long": longType, "oversized": "image/" + strings.Repeat("a", 5000)} {
		p := c.path(key)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		entry := fmt.Appendf(nil, "shiki-image-1 %s %s %d\n", contentType, ETag(data), len(data))
		if err := os.WriteFile(p, append(entry, data...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c, err = Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if im, got := read(t, c, "long"); im.ContentType != longType || !bytes.Equal(got, data) {
		t.Fatal("legacy long entry changed")
	}
	if im, err := c.Get("oversized"); !errors.Is(err, ErrMiss) {
		if im != nil {
			im.Close()
		}
		t.Fatalf("oversized legacy header: %v", err)
	}
	if c.Has("oversized") {
		t.Fatal("unreadable legacy entry was kept")
	}
	if err := c.Put("oversized", "image/"+strings.Repeat("a", 5000), data); err != nil {
		t.Fatal(err)
	}
	if im, got := read(t, c, "oversized"); im.ContentType != "application/octet-stream" || !bytes.Equal(got, data) {
		t.Fatal("replacement did not survive")
	}
}

func TestDamagedEntriesAreMisses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, _ := Open(dir, 1<<20)
	if err := c.Put("a", "image/jpeg", []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	p := c.path("a")
	if err := os.Truncate(p, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get("a"); !errors.Is(err, ErrMiss) {
		t.Fatalf("truncated entry: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("truncated entry was kept")
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("not an entry\n"), 0o644)
	if _, err := c.Get("a"); !errors.Is(err, ErrMiss) {
		t.Fatalf("foreign file: %v", err)
	}
}

// TestOpenSkipsUnreadableDirectories: a directory in the cache that cannot be
// read does not keep the cache, and the server with it, from opening.
func TestOpenSkipsUnreadableDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put("a", "image/png", []byte("fictional image")); err != nil {
		t.Fatal(err)
	}
	size := c.Size()
	// It sorts before the entries, so stopping at it would miss them.
	locked := filepath.Join(dir, "!locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user or system reads directories whatever their mode")
	}
	if c, err = Open(dir, 1<<20); err != nil {
		t.Fatal(err)
	}
	if c.Size() != size {
		t.Fatalf("size = %d, want %d", c.Size(), size)
	}
	read(t, c, "a")
}

func TestDamagedEntryCleanupKeepsReplacement(t *testing.T) {
	t.Parallel()
	// Keep the previous file at a different path so the same replacement
	// state can be tested on filesystems that refuse to rename open files.
	previous := filepath.Join(t.TempDir(), "previous")
	if err := os.WriteFile(previous, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	damaged, err := os.Open(previous)
	if err != nil {
		t.Fatal(err)
	}
	defer damaged.Close()
	c, err := Open(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put("cover", "image/png", []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	size := c.Size()
	c.remove(c.path("cover"), damaged)
	if _, err := damaged.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read after cleanup = %v, want a closed file", err)
	}
	if _, got := read(t, c, "cover"); string(got) != "replacement" || c.Size() != size {
		t.Fatalf("replacement = %q, cache size = %d, want %d", got, c.Size(), size)
	}
}

func TestEvictionDropsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	img := bytes.Repeat([]byte{1}, 1000)
	c, _ := Open(dir, 3500)
	old := time.Now().Add(-time.Hour)
	for i, k := range []string{"old", "used", "new"} {
		if err := c.Put(k, "image/webp", img); err != nil {
			t.Fatal(err)
		}
		at := old.Add(time.Duration(i) * time.Minute)
		os.Chtimes(c.path(k), at, at)
	}
	// A hit on an entry that has not been touched lately makes it recent.
	if im, err := c.Get("used"); err != nil {
		t.Fatal(err)
	} else {
		since := im.ModTime
		im.Close()
		if got, _ := read(t, c, "used"); since.IsZero() || !got.ModTime.Equal(since) || !since.After(old.Add(time.Minute)) {
			t.Fatalf("eviction touch changed representation timestamp: first %v, next %v", since, got.ModTime)
		}
	}
	if err := c.Put("newest", "image/webp", img); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]bool{"old": false, "new": false, "used": true, "newest": true} {
		_, err := os.Stat(c.path(k))
		if (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", k, err == nil, want)
		}
	}
	if c.Size() > 3500/10*9 {
		t.Fatalf("size %d after eviction", c.Size())
	}

	// Reopening counts what is there and clears interrupted writes.
	os.WriteFile(filepath.Join(dir, ".tmp-123"), []byte("x"), 0o644)
	again, err := Open(dir, 3500)
	if err != nil || again.Size() != c.Size() {
		t.Fatalf("reopened size %d, want %d (%v)", again.Size(), c.Size(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".tmp-123")); !os.IsNotExist(err) {
		t.Fatal("temporary file left")
	}

	// A lower cap evicts at once, oldest first. ("used" and "newest" were
	// both touched just now; on coarse clocks their times may tie.)
	os.Chtimes(again.path("used"), old, old)
	again.SetMax(2000)
	if again.Size() > 2000/10*9 {
		t.Fatalf("size %d after lowering the cap", again.Size())
	}
	if _, err := os.Stat(again.path("newest")); err != nil {
		t.Fatal("lowering the cap dropped the newest entry")
	}
}

func TestEvictionAccountsForConcurrentWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const max = 64 << 10
	c, err := Open(dir, max)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{1}, 480)
	for i := range 80 {
		if err := c.Put(fmt.Sprintf("old-%d", i), "image/webp", data); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			<-start
			for i := range 16 {
				key := fmt.Sprintf("new-%d-%d", worker, i)
				if err := c.Put(key, "image/webp", data); err != nil {
					t.Errorf("put %s: %v", key, err)
					return
				}
				if i%2 == 0 {
					c.Delete(key)
				}
			}
		})
	}
	const loweredMax = max / 2
	wg.Go(func() {
		<-start
		c.SetMax(loweredMax)
	})
	close(start)
	wg.Wait()

	reopened, err := Open(dir, loweredMax)
	if err != nil {
		t.Fatal(err)
	}
	if got, onDisk := c.Size(), reopened.Size(); got != onDisk || onDisk > loweredMax {
		t.Fatalf("cache reports %d bytes, disk contains %d, cap %d", got, onDisk, loweredMax)
	}
}

func TestOpenEntrySurvivesReplacement(t *testing.T) {
	t.Parallel()
	c, _ := Open(t.TempDir(), 1<<20)
	c.Put("a", "image/png", []byte("first"))
	im, err := c.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	// Windows refuses to replace an open file; elsewhere the reader keeps
	// the old bytes. Either way the open image still reads whole.
	_ = c.Put("a", "image/png", []byte("second"))
	b, _ := io.ReadAll(im.Body)
	im.Close()
	if string(b) != "first" {
		t.Fatalf("open entry read %q", b)
	}
	if err := c.Put("a", "image/png", []byte("second")); err != nil {
		t.Fatal(err)
	}
	if _, b := read(t, c, "a"); string(b) != "second" {
		t.Fatalf("after close %q", b)
	}
}

func TestFlight(t *testing.T) {
	t.Parallel()
	var g Flight[int]
	var calls atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]int, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], _ = g.Do(context.Background(), "k", true, func(context.Context) (int, error) {
				calls.Add(1)
				<-release
				return 7, nil
			})
		}()
	}
	waitWaiting(t, &g, len(results))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Do(ctx, "k", true, func(context.Context) (int, error) { return 0, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter: %v", err)
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("%d calls", calls.Load())
	}
	for _, r := range results {
		if r != 7 {
			t.Fatalf("results %v", results)
		}
	}
}

// TestFlightLeaderMayLeave: the caller that started a call can give up
// without failing the others waiting for it.
func TestFlightLeaderMayLeave(t *testing.T) {
	t.Parallel()
	var g Flight[int]
	release := make(chan struct{})
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	leader := make(chan error)
	go func() {
		_, err := g.Do(ctx, "k", false, func(context.Context) (int, error) {
			close(started)
			<-release
			return 7, nil
		})
		leader <- err
	}()
	<-started
	waiter := make(chan int)
	go func() {
		v, _ := g.Do(context.Background(), "k", false, func(context.Context) (int, error) { return 0, errors.New("second call") })
		waiter <- v
	}()
	waitWaiting(t, &g, 2)
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader: %v", err)
	}
	close(release)
	if v := <-waiter; v != 7 {
		t.Fatalf("waiter got %d", v)
	}
}

// TestFlightCancelsAbandonedCalls: a call that no caller keeps ends when
// its last caller leaves, and the next caller starts a new one; a call any
// caller kept runs on.
func TestFlightCancelsAbandonedCalls(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		keep       [2]bool
		wantCancel bool
	}{
		{"none kept", [2]bool{false, false}, true},
		{"first kept", [2]bool{true, false}, false},
		{"joiner kept", [2]bool{false, true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g Flight[int]
			started, release := make(chan struct{}), make(chan struct{})
			ended := make(chan error, 1)
			fn := func(ctx context.Context) (int, error) {
				close(started)
				select {
				case <-ctx.Done():
					ended <- ctx.Err()
				case <-release:
					ended <- nil
				}
				return 7, nil
			}
			var wg sync.WaitGroup
			var cancels []context.CancelFunc
			for i, keep := range tc.keep {
				ctx, cancel := context.WithCancel(context.Background())
				cancels = append(cancels, cancel)
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := g.Do(ctx, "k", keep, fn); !errors.Is(err, context.Canceled) {
						t.Errorf("caller %d: %v", i, err)
					}
				}()
				if i == 0 {
					<-started
				}
			}
			waitWaiting(t, &g, 2)
			cancels[0]()
			select {
			case err := <-ended:
				t.Fatalf("call ended with a caller still waiting: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			cancels[1]()
			wg.Wait()
			if !tc.wantCancel {
				close(release)
			}
			if err := <-ended; (err != nil) != tc.wantCancel {
				t.Fatalf("call ended with %v", err)
			}
			if tc.wantCancel {
				// The abandoned call is forgotten at once: a new caller runs anew.
				v, err := g.Do(context.Background(), "k", false, func(context.Context) (int, error) { return 8, nil })
				if v != 8 || err != nil {
					t.Fatalf("after cancel = %d, %v", v, err)
				}
			}
		})
	}
}

// waitWaiting waits until n callers wait for the call of key "k".
func waitWaiting(t *testing.T, g *Flight[int], n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if g.Waiting("k") == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not %d callers waiting", n)
		}
	}
}

// TestFlightLeaderKeepsFromTheStart: fn sees the first caller's keep even
// when it looks before Do has returned from starting it.
func TestFlightLeaderKeepsFromTheStart(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{true, false} {
		looked := make(chan bool, 1)
		var seen bool
		// Start the call and wait until fn has looked, all before Do goes on.
		g := Flight[int]{Go: func(run func()) bool {
			go run()
			seen = <-looked
			return true
		}}
		fn := func(ctx context.Context) (int, error) {
			looked <- Kept(ctx)
			return 0, nil
		}
		if _, err := g.Do(context.Background(), "k", keep, fn); err != nil || seen != keep {
			t.Fatalf("keep %v: fn saw %v, %v", keep, seen, err)
		}
	}
}

func TestFlightStopped(t *testing.T) {
	t.Parallel()
	g := Flight[int]{Go: func(func()) bool { return false }}
	if _, err := g.Do(context.Background(), "k", true, func(context.Context) (int, error) { return 1, nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v", err)
	}
}

func TestFlightMaxDetached(t *testing.T) {
	t.Parallel()
	g := Flight[int]{MaxDetached: 2}
	release := make(chan struct{})
	canceled := make(chan string, 4)
	started := make(chan string, 4)

	startAndCancel := func(key string) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := g.Do(ctx, key, true, func(callCtx context.Context) (int, error) {
				started <- key
				select {
				case <-callCtx.Done():
					canceled <- key
					return 0, callCtx.Err()
				case <-release:
					return 1, nil
				}
			})
			done <- err
		}()
		<-started
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: caller err = %v, want context.Canceled", key, err)
		}
	}

	// First two calls occupy the two detached slots and keep running.
	startAndCancel("k1")
	startAndCancel("k2")
	select {
	case k := <-canceled:
		t.Fatalf("detached call %s was cancelled while within MaxDetached", k)
	case <-time.After(20 * time.Millisecond):
	}

	// Third call exceeds MaxDetached and must cancel immediately.
	startAndCancel("k3")
	select {
	case k := <-canceled:
		if k != "k3" {
			t.Fatalf("cancelled %s, want k3", k)
		}
	case <-time.After(time.Second):
		t.Fatal("excess kept call k3 was not cancelled")
	}

	// k3 was forgotten immediately, so a new caller runs a fresh call.
	v, err := g.Do(context.Background(), "k3", true, func(context.Context) (int, error) { return 42, nil })
	if err != nil || v != 42 {
		t.Fatalf("fresh k3 = %d, %v, want 42, nil", v, err)
	}

	close(release)
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		g.mu.Lock()
		d := g.detached
		g.mu.Unlock()
		if d == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached slots leaked: %d", d)
		}
	}
}

func TestFlightReentryReleasesDetachedSlotAndTimer(t *testing.T) {
	t.Parallel()
	g := Flight[int]{MaxDetached: 1, DetachedTimeout: 60 * time.Millisecond}
	release1 := make(chan struct{})
	started1 := make(chan struct{})
	var canceled1 atomic.Bool

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		_, err := g.Do(ctx1, "k1", true, func(callCtx context.Context) (int, error) {
			close(started1)
			select {
			case <-callCtx.Done():
				canceled1.Store(true)
				return 0, callCtx.Err()
			case <-release1:
				return 99, nil
			}
		})
		done1 <- err
	}()
	<-started1
	cancel1()
	if err := <-done1; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller err = %v", err)
	}

	// Re-enter k1 while detached: releases its detached slot and stops its timer.
	reentryRes := make(chan int, 1)
	reentryErr := make(chan error, 1)
	go func() {
		v, err := g.Do(context.Background(), "k1", false, func(context.Context) (int, error) {
			return 0, errors.New("should reuse existing call")
		})
		reentryRes <- v
		reentryErr <- err
	}()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		g.mu.Lock()
		c := g.calls["k1"]
		ok := c != nil && c.waiting == 1 && !c.detached && g.detached == 0
		g.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("re-entry did not release detached slot")
		}
	}

	// Because k1 freed the slot, k2 can now detach without being cancelled.
	release2 := make(chan struct{})
	started2 := make(chan struct{})
	canceled2 := make(chan struct{}, 1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		_, err := g.Do(ctx2, "k2", true, func(callCtx context.Context) (int, error) {
			close(started2)
			select {
			case <-callCtx.Done():
				canceled2 <- struct{}{}
				return 0, callCtx.Err()
			case <-release2:
				return 2, nil
			}
		})
		done2 <- err
	}()
	<-started2
	cancel2()
	<-done2

	// Wait past k1's original DetachedTimeout; k1 must still be alive because it has a waiter.
	time.Sleep(100 * time.Millisecond)
	if canceled1.Load() {
		t.Fatal("k1 was cancelled by stale detach timer after re-entry")
	}

	// Meanwhile k2's DetachedTimeout should have expired and cancelled k2.
	select {
	case <-canceled2:
	case <-time.After(time.Second):
		t.Fatal("k2 was not cancelled after DetachedTimeout")
	}

	close(release1)
	if err := <-reentryErr; err != nil {
		t.Fatalf("reentry err = %v", err)
	}
	if v := <-reentryRes; v != 99 {
		t.Fatalf("reentry got %d, want 99", v)
	}
	close(release2)
}

func TestFlightDetachedTimeout(t *testing.T) {
	t.Parallel()
	g := Flight[int]{MaxDetached: 2, DetachedTimeout: 40 * time.Millisecond}
	started := make(chan struct{})
	ended := make(chan error, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := g.Do(ctx, "k", true, func(callCtx context.Context) (int, error) {
			close(started)
			<-callCtx.Done()
			ended <- callCtx.Err()
			return 0, callCtx.Err()
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller err = %v", err)
	}

	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("call ended with %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("detached call did not cancel after DetachedTimeout")
	}

	g.mu.Lock()
	detached, calls := g.detached, len(g.calls)
	g.mu.Unlock()
	if detached != 0 || calls != 0 {
		t.Fatalf("after timeout: detached=%d calls=%d, want 0, 0", detached, calls)
	}
}

// TestCapLoweredDuringEvictionIsMet: an eviction already under way may aim
// at the old cap, so a lower one set meanwhile gets another pass.
