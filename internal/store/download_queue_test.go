package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func setAhead(t *testing.T, db *DB, uid model.UserID, want int, choices ...DownloadChoice) {
	t.Helper()
	if n, _, err := db.SetDownloadAhead(t.Context(), uid, choices); err != nil || n != want {
		t.Fatalf("ahead = %d, %v, want %d", n, err, want)
	}
}

func TestDownloadAheadSharedWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	first := DownloadChoice{Chapter: a}
	second := DownloadChoice{Chapter: b}
	setAhead(t, f.db, f.alice, 1, first, first)
	setAhead(t, f.db, f.bob, 0, DownloadChoice{Chapter: b, Alternatives: []model.ChapterID{a}})
	setAhead(t, f.db, f.alice, 1, second)
	if n, _, err := f.db.SetDownloadAhead(ctx, f.alice, []DownloadChoice{first, {Chapter: 999}}); n != 0 || !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("invalid window = %d, %v", n, err)
	}
	if got := downloadStates(t, f.db); len(got) != 2 || got[a] != DownloadQueued || got[b] != DownloadQueued {
		t.Fatal(got)
	}
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var path string
	if err := f.db.r.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db := openAt(t, path)
	if err := db.RequeueInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	setAhead(t, db, f.bob, 0)
	if got := downloadStates(t, db); len(got) != 1 || got[b] != DownloadQueued {
		t.Fatal(got)
	}
	if ok, err := db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if tr, err := db.FailDownload(ctx, b, "failed", time.Time{}); tr != DownloadUpdated || err != nil {
		t.Fatal(tr, err)
	}
	setAhead(t, db, f.alice, 1, second)
	if d, err := db.Download(ctx, b); err != nil || d.State != DownloadQueued || d.Tries != 0 {
		t.Fatal(d, err)
	}
	if err := db.DeleteUser(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if got := downloadStates(t, db); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestDownloadAheadPromotion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{a}); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := f.db.EnqueueAutomatic(ctx, []DownloadChoice{{Chapter: b}}); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	setAhead(t, f.db, f.alice, 0)
	if got := downloadStates(t, f.db); len(got) != 2 {
		t.Fatal(got)
	}
}

func TestDownloadAheadReleaseRunning(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	for _, id := range f.chapters {
		if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	setAhead(t, f.db, f.alice, 0)
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 1, 1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if tr, err := f.db.FailDownload(ctx, b, "failed", time.Time{}); tr != DownloadRemoved || err != nil {
		t.Fatal(tr, err)
	}
	if tr, err := f.db.FailDownload(ctx, b, "failed", time.Time{}); tr != DownloadUnchanged || err != nil {
		t.Fatal(tr, err)
	}
	if got := downloadStates(t, f.db); len(got) != 1 || got[a] != DownloadDone {
		t.Fatal(got)
	}

	// Returning a released download-ahead chapter via requeue, postpone, or
	// retryable failure also reports DownloadRemoved.
	again := time.Now().Add(time.Minute)
	cases := []struct {
		name string
		fn   func() (DownloadTransition, error)
	}{
		{"requeue", func() (DownloadTransition, error) { return f.db.RequeueDownload(ctx, b) }},
		{"postpone", func() (DownloadTransition, error) { return f.db.PostponeDownload(ctx, b, "disk full", again) }},
		{"fail_retry", func() (DownloadTransition, error) { return f.db.FailDownload(ctx, b, "HTTP 503", again) }},
	}
	for _, tc := range cases {
		setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
		if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
			t.Fatalf("%s start: %v, %v", tc.name, ok, err)
		}
		setAhead(t, f.db, f.alice, 0)
		if tr, err := tc.fn(); tr != DownloadRemoved || err != nil {
			t.Fatalf("%s after release = %v, %v, want DownloadRemoved", tc.name, tr, err)
		}
		if _, err := f.db.Download(ctx, b); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("%s download still exists: %v", tc.name, err)
		}
	}

	// While another user still holds a download_ahead reference, all three
	// transitions keep the row and report DownloadUpdated.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
	setAhead(t, f.db, f.bob, 0, DownloadChoice{Chapter: b})
	setAhead(t, f.db, f.alice, 0)
	for _, tc := range cases {
		if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
			t.Fatalf("shared %s start: %v, %v", tc.name, ok, err)
		}
		if tr, err := tc.fn(); tr != DownloadUpdated || err != nil {
			t.Fatalf("shared %s = %v, %v, want DownloadUpdated", tc.name, tr, err)
		}
		if d, err := f.db.Download(ctx, b); err != nil || d.State != DownloadQueued {
			t.Fatalf("shared %s download = %+v, %v", tc.name, d, err)
		}
	}
	setAhead(t, f.db, f.bob, 0)
	if got := downloadStates(t, f.db); len(got) != 1 || got[a] != DownloadDone {
		t.Fatal(got)
	}
}

func TestDownloadAutomaticConcurrent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	type result struct {
		n   int
		err error
	}
	results := make(chan result, 2)
	for _, choice := range []DownloadChoice{{a, []model.ChapterID{b}}, {b, []model.ChapterID{a}}} {
		go func() {
			n, err := f.db.EnqueueAutomatic(ctx, []DownloadChoice{choice})
			results <- result{n, err}
		}()
	}
	one, two := <-results, <-results
	if one.err != nil || two.err != nil || one.n+two.n != 1 || len(downloadStates(t, f.db)) != 1 {
		t.Fatal(one, two)
	}
}

func TestDownloadAheadMergeProtection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, scenario := range []string{"transfer window", "keep completed", "keep dropped"} {
		f := newFixture(t)
		a, b := f.chapters[0], f.chapters[1]
		done, other := a, b
		if scenario == "transfer window" {
			done, other = b, a
		}
		setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: done})
		if ok, err := f.db.StartDownload(ctx, done); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := f.db.FinishDownload(ctx, done, "a.cbz", 1, 1); !ok || err != nil {
			t.Fatal(ok, err)
		}
		setAhead(t, f.db, f.bob, 1, DownloadChoice{Chapter: other})
		if scenario == "keep dropped" {
			if n, err := f.db.EnqueueKeptDownloads(ctx, []model.ChapterID{other}); n != 0 || err != nil {
				t.Fatal(n, err)
			}
		}
		if err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, int64(a), int64(b)) }); err != nil {
			t.Fatal(err)
		}
		for _, u := range []model.UserID{f.alice, f.bob} {
			if err := f.db.ReplaceUserSettings(ctx, u, map[string]string{"deleteAfterRead": "true"}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.PatchChapterStates(ctx, u, []model.ChapterID{b}, StatePatch{Read: ptr(true)}); err != nil {
				t.Fatal(err)
			}
		}
		check := func(want int) {
			t.Helper()
			if gone, err := f.db.DeleteReadDownloads(ctx, f.alice, []model.ChapterID{b}, "deleteAfterRead"); err != nil || len(gone) != want {
				t.Fatalf("deleted %v, %v, want %d", gone, err, want)
			}
		}
		check(0)
		setAhead(t, f.db, f.bob, 0)
		if scenario == "keep completed" {
			if n, err := f.db.EnqueueKeptDownloads(ctx, []model.ChapterID{b}); n != 0 || err != nil {
				t.Fatal(n, err)
			}
		}
		if scenario == "transfer window" {
			check(1)
			continue
		}
		check(0)
		if _, err := f.db.RemoveDownloads(ctx, []model.ChapterID{b}, true); err != nil {
			t.Fatal(err)
		}
		setAhead(t, f.db, f.bob, 1, DownloadChoice{Chapter: b})
		setAhead(t, f.db, f.bob, 0)
		if got := downloadStates(t, f.db); len(got) != 0 {
			t.Fatal(got)
		}
	}
}

func TestDownloadAheadPrefersFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	choice := DownloadChoice{Chapter: a, Alternatives: []model.ChapterID{b}}
	if n, selected, err := f.db.SetDownloadAhead(ctx, f.bob, []DownloadChoice{choice}); err != nil || n != 0 || len(selected) != 1 || selected[0] != b {
		t.Fatalf("expected readable alternative %d, got %v (%d queued): %v", b, selected, n, err)
	}
	if n, err := f.db.EnqueueAutomatic(ctx, []DownloadChoice{choice}); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	setAhead(t, f.db, f.alice, 0)
	if got := downloadStates(t, f.db); len(got) != 1 || got[b] != DownloadDone {
		t.Fatal(got)
	}
}

func TestDownloadAheadFailedAndRemoved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	if ok, err := f.db.StartDownload(ctx, a); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if tr, err := f.db.FailDownload(ctx, a, "failed", time.Time{}); tr != DownloadUpdated || err != nil {
		t.Fatal(tr, err)
	}
	if removed, err := f.db.RemoveDownloads(ctx, []model.ChapterID{b}, false); len(removed) != 1 || err != nil {
		t.Fatal(removed, err)
	}
	setAhead(t, f.db, f.bob, 1, DownloadChoice{Chapter: b})
	setAhead(t, f.db, f.bob, 0)
	if got := downloadStates(t, f.db); len(got) != 1 || got[a] != DownloadFailed {
		t.Fatal(got)
	}
	setAhead(t, f.db, f.alice, 0)
	if got := downloadStates(t, f.db); len(got) != 0 {
		t.Fatal(got)
	}
}
