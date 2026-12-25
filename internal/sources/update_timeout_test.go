package sources_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// timeoutSite times out requests to its hosts as script says: script gets
// the URL without its scheme and how many details requests its host has
// seen, this one included.
type timeoutSite struct {
	site   http.RoundTripper
	script func(url string, n int) (timeout bool)
	mu     sync.Mutex
	seen   map[string]int
}

func (s *timeoutSite) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/chapters") {
		return s.site.RoundTrip(r)
	}
	s.mu.Lock()
	s.seen[r.URL.Host]++
	n := s.seen[r.URL.Host]
	s.mu.Unlock()
	if s.script(r.URL.Host+r.URL.Path, n) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	}
	return s.site.RoundTrip(r)
}

// newTimeoutEnv installs a source at each of hosts, with n manga each.
func newTimeoutEnv(t *testing.T, script func(string, int) bool, n int, hosts ...string) (*env, *timeoutSite, []model.MangaID) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := &timeoutSite{script: script, seen: map[string]int{}, site: plugintest.Site(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/chapters"):
			fmt.Fprint(w, `{"chapters":[{"id":"c1","name":"第1话"}]}`)
		case strings.HasPrefix(r.URL.Path, "/manga/"):
			fmt.Fprint(w, `{"id":"1","title":"甲"}`)
		default:
			http.NotFound(w, r)
		}
	}))}
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: site})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Downloads: filepath.Join(dir, "downloads")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	e := &env{ctx: ctx, db: db, rt: rt, m: m, dir: dir}
	var ids []model.MangaID
	for _, h := range hosts {
		key, _, _ := strings.Cut(h, ".")
		if _, err := m.InstallFile(ctx, plugintest.Fiction(t, map[string]string{"pluginID": key, "sourceKey": key, "api": "https://" + h, "hosts": h})); err != nil {
			t.Fatal(err)
		}
		var infos []model.MangaInfo
		for i := range n {
			infos = append(infos, model.MangaInfo{URL: fmt.Sprintf("/m/%d", i+1), Title: fmt.Sprintf("%s %d", key, i+1)})
		}
		list, err := db.AddBrowsedManga(ctx, e.sourceID(t, key), infos)
		if err != nil {
			t.Fatal(err)
		}
		for _, mg := range list {
			ids = append(ids, mg.ID)
		}
	}
	return e, site, ids
}

// TestUpdateSkipsSourceThatKeepsTimingOut: three timeouts in a row give up
// on a source for this update; its other manga are reported, not asked
// for, and other sources are updated in full.
func TestUpdateSkipsSourceThatKeepsTimingOut(t *testing.T) {
	t.Parallel()
	down := true
	e, site, ids := newTimeoutEnv(t, func(url string, _ int) bool { return down && strings.HasPrefix(url, "dead.test/") }, 8, "dead.test", "alive.test")
	var last [2]int
	rep, err := e.m.UpdateManga(e.ctx, ids, func(done, total int) { last = [2]int{done, total} })
	if err != nil {
		t.Fatal(err)
	}
	if n := site.seen["dead.test"]; n != 3 {
		t.Errorf("the unresponsive source was asked for %d manga, want 3", n)
	}
	if rep.Refreshed != 8 || len(rep.Failed) != 8 {
		t.Fatalf("report = %+v", rep)
	}
	skipped := map[model.MangaID]bool{}
	for _, f := range rep.Failed {
		if f.Skipped {
			skipped[f.Manga.ID] = true
			if f.Err == "" {
				t.Error("a skipped manga has no reason")
			}
		}
	}
	if len(skipped) != 5 {
		t.Errorf("%d manga skipped, want 5", len(skipped))
	}
	if last != [2]int{16, 16} {
		t.Errorf("progress ended at %v", last)
	}

	// Nothing carries over: the next update asks the source again.
	down = false
	if rep, err := e.m.UpdateManga(e.ctx, ids, nil); err != nil || rep.Refreshed != 16 {
		t.Fatalf("update once the source is back = %+v, %v", rep, err)
	}
}

// TestUpdateSkipNeedsTimeoutsInARow: an answer in between starts the count
// over.
func TestUpdateSkipNeedsTimeoutsInARow(t *testing.T) {
	t.Parallel()
	e, _, ids := newTimeoutEnv(t, func(_ string, n int) bool { return n%3 != 0 }, 9, "flaky.test")
	rep, err := e.m.UpdateManga(e.ctx, ids, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Refreshed != 3 || len(rep.Failed) != 6 {
		t.Fatalf("report = %+v", rep)
	}
}

// TestUpdateGetsPastMangaThatAlwaysTimeOut: a few manga that time out every
// time, first in the library, do not keep the rest of their source from ever
// being updated.
func TestUpdateGetsPastMangaThatAlwaysTimeOut(t *testing.T) {
	t.Parallel()
	e, _, ids := newTimeoutEnv(t, func(path string, _ int) bool {
		return path == "stuck.test/manga/1" || path == "stuck.test/manga/2" || path == "stuck.test/manga/3"
	}, 8, "stuck.test")
	refreshed := func() (n int) {
		for _, id := range ids {
			if mg, err := e.db.Manga(e.ctx, id); err != nil {
				t.Fatal(err)
			} else if !mg.FetchedAt.IsZero() {
				n++
			}
		}
		return n
	}
	// One order in 56 has the three first; 40 such in a row do not happen.
	for range 40 {
		if _, err := e.m.UpdateManga(e.ctx, ids, nil); err != nil {
			t.Fatal(err)
		}
		if refreshed() == 5 {
			return
		}
	}
	t.Fatalf("%d of the 5 manga that answer were ever updated", refreshed())
}
