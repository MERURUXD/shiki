package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func TestDamagedEntriesAreMisses(t *testing.T) {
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

func TestEvictionDropsLeastRecentlyUsed(t *testing.T) {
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
		im.Close()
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

	// A lower cap evicts at once, oldest first.
	again.SetMax(2000)
	if again.Size() > 2000/10*9 {
		t.Fatalf("size %d after lowering the cap", again.Size())
	}
	if _, err := os.Stat(again.path("newest")); err != nil {
		t.Fatal("lowering the cap dropped the newest entry")
	}
}

func TestOpenEntrySurvivesReplacement(t *testing.T) {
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
	var g Flight[int]
	var calls atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	var started atomic.Int32
	results := make([]int, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			started.Add(1)
			results[i], _ = g.Do(context.Background(), "k", func() (int, error) {
				calls.Add(1)
				<-release
				return 7, nil
			})
		}()
	}
	for calls.Load() == 0 || started.Load() < 5 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the last starters reach Do
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Do(ctx, "k", func() (int, error) { return 0, nil }); !errors.Is(err, context.Canceled) {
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
	var g Flight[int]
	release := make(chan struct{})
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	leader := make(chan error)
	go func() {
		_, err := g.Do(ctx, "k", func() (int, error) {
			close(started)
			<-release
			return 7, nil
		})
		leader <- err
	}()
	<-started
	waiter := make(chan int)
	go func() {
		v, _ := g.Do(context.Background(), "k", func() (int, error) { return 0, errors.New("second call") })
		waiter <- v
	}()
	time.Sleep(20 * time.Millisecond) // let the waiter join the call
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader: %v", err)
	}
	close(release)
	if v := <-waiter; v != 7 {
		t.Fatalf("waiter got %d", v)
	}
}

func TestFlightStopped(t *testing.T) {
	g := Flight[int]{Go: func(func()) bool { return false }}
	if _, err := g.Do(context.Background(), "k", func() (int, error) { return 1, nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v", err)
	}
}

// TestCapLoweredDuringEvictionIsMet: an eviction already under way may aim
// at the old cap, so a lower one set meanwhile gets another pass.
func TestCapLoweredDuringEvictionIsMet(t *testing.T) {
	c, _ := Open(t.TempDir(), 10000)
	for i := range 5 {
		if err := c.Put(fmt.Sprint(i), "image/webp", bytes.Repeat([]byte{1}, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	c.evicting = true // as if a Put were evicting right now
	c.mu.Unlock()
	c.SetMax(2000)
	c.evict() // that eviction going on
	if c.Size() > 2000 {
		t.Fatalf("size %d after the cap dropped to 2000", c.Size())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evicting || c.lowered {
		t.Fatal("eviction state left set")
	}
}
