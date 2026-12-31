package store

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func setAhead(t *testing.T, db *DB, uid model.UserID, want int, choices ...DownloadChoice) []model.ChapterID {
	t.Helper()
	n, _, released, err := db.SetDownloadAhead(t.Context(), uid, 0, choices)
	if err != nil || n != want {
		t.Fatalf("ahead = %d, %v, want %d", n, err, want)
	}
	return released.Running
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
	if n, _, _, err := f.db.SetDownloadAhead(ctx, f.alice, 0, []DownloadChoice{first, {Chapter: 999}}); n != 0 || !errors.Is(err, model.ErrNotFound) {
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
	if released, err := db.DeleteUser(ctx, f.alice); err != nil || len(released.Running) != 0 || !slices.Equal(released.Removed, []model.ChapterID{b}) {
		t.Fatalf("DeleteUser = %+v, %v, want Running=[] Removed=[%d]", released, err, b)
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
	released := setAhead(t, f.db, f.alice, 0)
	if !slices.Equal(released, []model.ChapterID{a, b}) {
		t.Fatalf("released = %v, want [%d %d]", released, a, b)
	}
	// FinishDownload rejects an unreferenced retention=0 running download and
	// deletes its row so the caller discards the file.
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 1, 1); ok || err != nil {
		t.Fatalf("FinishDownload(unreferenced) = %v, %v, want false, nil", ok, err)
	}
	if _, err := f.db.Download(ctx, a); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unreferenced download a still exists: %v", err)
	}
	if tr, err := f.db.FailDownload(ctx, b, "failed", time.Time{}); tr != DownloadRemoved || err != nil {
		t.Fatal(tr, err)
	}
	if tr, err := f.db.FailDownload(ctx, b, "failed", time.Time{}); tr != DownloadUnchanged || err != nil {
		t.Fatal(tr, err)
	}
	if got := downloadStates(t, f.db); len(got) != 0 {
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
		if rel := setAhead(t, f.db, f.alice, 0); !slices.Equal(rel, []model.ChapterID{b}) {
			t.Fatalf("%s released = %v, want [%d]", tc.name, rel, b)
		}
		if tr, err := tc.fn(); tr != DownloadRemoved || err != nil {
			t.Fatalf("%s after release = %v, %v, want DownloadRemoved", tc.name, tr, err)
		}
		if _, err := f.db.Download(ctx, b); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("%s download still exists: %v", tc.name, err)
		}
	}

	// While another user still holds a download_ahead reference, releasing alice
	// reports no released running chapter, all three transitions keep the row,
	// and FinishDownload succeeds.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
	setAhead(t, f.db, f.bob, 0, DownloadChoice{Chapter: b})
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatalf("shared start: %v, %v", ok, err)
	}
	if rel := setAhead(t, f.db, f.alice, 0); len(rel) != 0 {
		t.Fatalf("shared release = %v, want empty", rel)
	}
	if tr, err := f.db.RequeueDownload(ctx, b); tr != DownloadUpdated || err != nil {
		t.Fatalf("shared requeue = %v, %v", tr, err)
	}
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
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); !ok || err != nil {
		t.Fatalf("FinishDownload(shared) = %v, %v, want true, nil", ok, err)
	}
	setAhead(t, f.db, f.bob, 0)
	if got := downloadStates(t, f.db); len(got) != 1 || got[b] != DownloadDone {
		t.Fatal(got)
	}

	// Promoted (retention >= 1) in-flight chapter is never reported as released
	// and always succeeds in FinishDownload.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: a})
	if ok, err := f.db.StartDownload(ctx, a); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if n, err := f.db.EnqueueKeptDownloads(ctx, []model.ChapterID{a}); n != 0 || err != nil {
		t.Fatalf("promote = %d, %v", n, err)
	}
	if rel := setAhead(t, f.db, f.alice, 0); len(rel) != 0 {
		t.Fatalf("promoted release = %v, want empty", rel)
	}
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 1, 1); !ok || err != nil {
		t.Fatalf("FinishDownload(promoted) = %v, %v, want true, nil", ok, err)
	}
	if got := downloadStates(t, f.db); len(got) != 2 || got[a] != DownloadDone || got[b] != DownloadDone {
		t.Fatal(got)
	}
}

func TestDeleteUserReturnsUnreferencedRunningDownloadAhead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]

	// alice holds a (exclusively) and b (shared with bob), both running.
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	setAhead(t, f.db, f.bob, 0, DownloadChoice{Chapter: b})
	for _, id := range f.chapters {
		if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}

	released, err := f.db.DeleteUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(released.Running, []model.ChapterID{a}) || len(released.Removed) != 0 {
		t.Fatalf("DeleteUser released = %+v, want Running=[%d] Removed=[]", released, a)
	}
	// a lost its last reference: FinishDownload rejects and deletes the row.
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 1, 1); ok || err != nil {
		t.Fatalf("FinishDownload(a) = %v, %v, want false, nil", ok, err)
	}
	// b is still referenced by bob: FinishDownload succeeds.
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); !ok || err != nil {
		t.Fatalf("FinishDownload(b) = %v, %v, want true, nil", ok, err)
	}
	if got := downloadStates(t, f.db); len(got) != 1 || got[b] != DownloadDone {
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
	if n, selected, _, err := f.db.SetDownloadAhead(ctx, f.bob, 0, []DownloadChoice{choice}); err != nil || n != 0 || len(selected) != 1 || selected[0] != b {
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

func TestDownloadAheadPreservesRunningAnchor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]

	// Both a and b are in alice's ahead window and running.
	setAhead(t, f.db, f.alice, 2, exactDownloads(f.chapters)...)
	for _, id := range f.chapters {
		if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}

	// Opening chapter a (anchor = a) with an empty successor window keeps a
	// referenced so it is NOT cancelled, while b (not anchor, left window) IS
	// reported as released.
	n, selected, released, err := f.db.SetDownloadAhead(ctx, f.alice, a, nil)
	if err != nil || n != 0 || len(selected) != 0 {
		t.Fatalf("SetDownloadAhead(anchor=a) = %d, %v, %v", n, selected, err)
	}
	if !slices.Equal(released.Running, []model.ChapterID{b}) || len(released.Removed) != 0 {
		t.Fatalf("released = %+v, want Running=[%d] Removed=[]", released, b)
	}
	// b lost its reference: FinishDownload rejects and deletes b.
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); ok || err != nil {
		t.Fatalf("FinishDownload(b) = %v, %v, want false, nil", ok, err)
	}
	// a is still protected by anchor: FinishDownload succeeds.
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 1, 1); !ok || err != nil {
		t.Fatalf("FinishDownload(a) = %v, %v, want true, nil", ok, err)
	}
	if got := downloadStates(t, f.db); len(got) != 1 || got[a] != DownloadDone {
		t.Fatal(got)
	}

	// Moving the window again (anchor = b) or closing the reader (anchor = 0)
	// releases a previously preserved running anchor.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// Open b while b is downloading: b stays referenced.
	if _, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, b, nil); err != nil || len(rel.Running) != 0 || len(rel.Removed) != 0 {
		t.Fatalf("open b = %+v, %v, want empty", rel, err)
	}
	// Move window to a different anchor (a) while b is still downloading: b is now released.
	if _, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, a, nil); err != nil || !slices.Equal(rel.Running, []model.ChapterID{b}) || len(rel.Removed) != 0 {
		t.Fatalf("move away from b = %+v, %v, want Running=[%d]", rel, err, b)
	}
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); ok || err != nil {
		t.Fatalf("FinishDownload(b after move) = %v, %v, want false, nil", ok, err)
	}

	// Closing the reader (anchor = 0) also releases a preserved running anchor.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, b, nil); err != nil || len(rel.Running) != 0 || len(rel.Removed) != 0 {
		t.Fatalf("open b again = %+v, %v, want empty", rel, err)
	}
	if _, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, 0, nil); err != nil || !slices.Equal(rel.Running, []model.ChapterID{b}) || len(rel.Removed) != 0 {
		t.Fatalf("close reader = %+v, %v, want Running=[%d]", rel, err, b)
	}
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 1, 1); ok || err != nil {
		t.Fatalf("FinishDownload(b after close) = %v, %v, want false, nil", ok, err)
	}

	// A queued (not yet downloading) chapter at anchor is still released as before.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: b})
	if _, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, b, nil); err != nil || len(rel.Running) != 0 || !slices.Equal(rel.Removed, []model.ChapterID{b}) {
		t.Fatalf("open queued b = %+v, %v, want Running=[] Removed=[%d]", rel, err, b)
	}
	if _, err := f.db.Download(ctx, b); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("queued anchor b should be removed on release, got %v", err)
	}
}

func TestRequeueDamagedDownloadAheadPromotesRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]

	// Speculative (retention = 0) download finishes, then its window is released.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: a})
	if ok, err := f.db.StartDownload(ctx, a); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, a, "a.cbz", 3, 100); !ok || err != nil {
		t.Fatal(ok, err)
	}
	setAhead(t, f.db, f.alice, 0)

	// RequeueDamagedDownload must promote retention from 0 to 1 so the repair
	// download is neither cancelled on window updates nor dropped by FinishDownload.
	if ok, err := f.db.RequeueDamagedDownload(ctx, a, "a.cbz"); !ok || err != nil {
		t.Fatalf("RequeueDamagedDownload(a) = %v, %v, want true, nil", ok, err)
	}
	var ret int
	if err := f.db.r.QueryRowContext(ctx, `SELECT retention FROM download WHERE chapter_id = ?`, a).Scan(&ret); err != nil {
		t.Fatal(err)
	}
	if ret != int(ordinaryDownload) {
		t.Fatalf("requeued ahead retention = %d, want %d", ret, ordinaryDownload)
	}
	if ok, err := f.db.StartDownload(ctx, a); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if rel := setAhead(t, f.db, f.alice, 0); len(rel) != 0 {
		t.Fatalf("window update during repair released = %v, want empty", rel)
	}
	if ok, err := f.db.FinishDownload(ctx, a, "a-repaired.cbz", 3, 120); !ok || err != nil {
		t.Fatalf("FinishDownload(repaired a) = %v, %v, want true, nil", ok, err)
	}
	if d, err := f.db.Download(ctx, a); err != nil || d.State != DownloadDone || d.File != "a-repaired.cbz" {
		t.Fatalf("repaired download = %+v, %v", d, err)
	}

	// Kept (retention = 2) downloads must keep retention = 2 across RequeueDamagedDownload.
	if n, err := f.db.EnqueueKeptDownloads(ctx, []model.ChapterID{b}); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if ok, err := f.db.StartDownload(ctx, b); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, b, "b.cbz", 3, 100); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := f.db.RequeueDamagedDownload(ctx, b, "b.cbz"); !ok || err != nil {
		t.Fatalf("RequeueDamagedDownload(b) = %v, %v, want true, nil", ok, err)
	}
	if err := f.db.r.QueryRowContext(ctx, `SELECT retention FROM download WHERE chapter_id = ?`, b).Scan(&ret); err != nil {
		t.Fatal(err)
	}
	if ret != int(keptDownload) {
		t.Fatalf("requeued kept retention = %d, want %d", ret, keptDownload)
	}
}

func TestDownloadAheadReleaseReportsRemoved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := f.chapters[0], f.chapters[1]

	// a: speculative failed (only alice) -> Removed on release.
	// b: speculative queued shared by alice and bob -> NOT removed when alice releases.
	setAhead(t, f.db, f.alice, 2, DownloadChoice{Chapter: a}, DownloadChoice{Chapter: b})
	setAhead(t, f.db, f.bob, 0, DownloadChoice{Chapter: b})
	if ok, err := f.db.StartDownload(ctx, a); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if tr, err := f.db.FailDownload(ctx, a, "boom", time.Time{}); err != nil || tr != DownloadUpdated {
		t.Fatalf("FailDownload(a) = %v, %v", tr, err)
	}

	_, _, rel, err := f.db.SetDownloadAhead(ctx, f.alice, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rel.Running) != 0 || !slices.Equal(rel.Removed, []model.ChapterID{a}) {
		t.Fatalf("alice release = %+v, want Running=[] Removed=[%d]", rel, a)
	}
	if _, err := f.db.Download(ctx, a); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a after release = %v, want ErrNotFound", err)
	}
	if d, err := f.db.Download(ctx, b); err != nil || d.State != DownloadQueued {
		t.Fatalf("shared b after alice release = %+v, %v, want queued", d, err)
	}

	// Kept download (retention = 2) also in alice's window -> NOT removed when alice releases.
	setAhead(t, f.db, f.alice, 1, DownloadChoice{Chapter: a})
	if _, err := f.db.EnqueueKeptDownloads(ctx, []model.ChapterID{a}); err != nil {
		t.Fatal(err)
	}
	_, _, keptRel, err := f.db.SetDownloadAhead(ctx, f.alice, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keptRel.Running) != 0 || len(keptRel.Removed) != 0 {
		t.Fatalf("kept release = %+v, want empty", keptRel)
	}
	if d, err := f.db.Download(ctx, a); err != nil || d.State != DownloadQueued {
		t.Fatalf("kept a after alice release = %+v, %v, want queued", d, err)
	}

	// Deleting bob cascades his download_ahead reference to b and reports b in Removed.
	delRel, err := f.db.DeleteUser(ctx, f.bob)
	if err != nil {
		t.Fatal(err)
	}
	if len(delRel.Running) != 0 || !slices.Equal(delRel.Removed, []model.ChapterID{b}) {
		t.Fatalf("DeleteUser(bob) = %+v, want Running=[] Removed=[%d]", delRel, b)
	}
	if _, err := f.db.Download(ctx, b); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("b after DeleteUser(bob) = %v, want ErrNotFound", err)
	}
}
