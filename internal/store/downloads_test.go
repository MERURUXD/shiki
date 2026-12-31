package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func downloadStates(t *testing.T, db *DB) map[model.ChapterID]DownloadState {
	t.Helper()
	all, err := db.Downloads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.ChapterID]DownloadState{}
	for _, d := range all {
		out[d.ChapterID] = d.State
	}
	return out
}

func TestCompletedDownloadsPagination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	chapters := make([]model.ChapterInfo, 7)
	for i := range chapters {
		chapters[i] = model.ChapterInfo{URL: fmt.Sprintf("fiction/%d", i+1), Name: fmt.Sprintf("Chapter %d", i+1), Number: float64(i + 1)}
	}
	res, err := f.db.SyncChapters(ctx, f.manga, chapters)
	if err != nil {
		t.Fatal(err)
	}
	ids := res.IDs
	for i, stamp := range []any{2000, 1000, 2000, nil, nil, nil} {
		if _, err := f.db.w.ExecContext(ctx, `INSERT INTO download(chapter_id,state,position,queued_at,completed_at,file)
			VALUES (?, 'done', ?, 500, ?, ?)`, ids[i], i, stamp, fmt.Sprintf("file-%d.cbz", i)); err != nil {
			t.Fatal(err)
		}
	}
	var before DownloadCursor
	for i, want := range []model.ChapterID{ids[2], ids[0], ids[1], ids[5], ids[4], ids[3]} {
		page, next, err := f.db.CompletedDownloads(ctx, before, 1, 0)
		if err != nil || len(page) != 1 || page[0].ChapterID != want || page[0].CompletedAt.IsZero() != (i >= 3) ||
			(next == DownloadCursor{}) != (i == 5) {
			t.Fatalf("page %d after %+v = %+v next %+v, %v, want chapter %d", i, before, page, next, err, want)
		}
		if i == 0 {
			if _, err := f.db.w.ExecContext(ctx, `DELETE FROM download WHERE chapter_id = ?`, want); err != nil {
				t.Fatal(err)
			}
		}
		if i == 1 {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO download(chapter_id,state,position,queued_at,completed_at,file)
				VALUES (?, 'done', 7, 500, 3000, 'new.cbz')`, ids[6]); err != nil {
				t.Fatal(err)
			}
		}
		before = next
	}
	if page, next, err := f.db.CompletedDownloads(ctx, DownloadCursor{}, 1, f.source); err != nil || len(page) != 0 || next != (DownloadCursor{}) {
		t.Fatalf("excluded source = %+v next %+v, %v", page, next, err)
	}
}

func TestDeleteCompletedDownloadLegacyTask(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	ch := f.chapters[0]
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO download(chapter_id,state,position,queued_at,file)
		VALUES (?, 'done', 1, 500, 'legacy.cbz')`, ch); err != nil {
		t.Fatal(err)
	}
	ids := []model.ChapterID{ch}
	legacy := &DownloadTask{Chapter: ch}
	removed, counts, err := f.db.DeleteDownloads(ctx, ids, legacy)
	if err != nil || len(removed) != 1 || removed[0].File != "legacy.cbz" || len(counts) != 1 || counts[0].Downloaded != 0 {
		t.Fatalf("legacy completion = %+v, %+v, %v", removed, counts, err)
	}
	tasks, err := f.db.QueueDownloads(ctx, ids, true)
	if err != nil || len(tasks) != 1 || tasks[0].TaskID == "" {
		t.Fatalf("new task = %+v, %v", tasks, err)
	}
	if ok, err := f.db.StartDownload(ctx, ch); !ok || err != nil {
		t.Fatalf("start = %v, %v", ok, err)
	}
	if _, _, err := f.db.DeleteDownloads(ctx, ids, &tasks[0]); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("active task: %v", err)
	}
	if ok, err := f.db.FinishDownload(ctx, ch, "new.cbz", 2, 20); !ok || err != nil {
		t.Fatalf("finish = %v, %v", ok, err)
	}
	if gone, _, err := f.db.DeleteDownloads(ctx, ids, legacy); !errors.Is(err, model.ErrConflict) || len(gone) != 0 {
		t.Fatalf("legacy ID acted as wildcard: %+v, %v", gone, err)
	}
	if d, err := f.db.Download(ctx, ch); err != nil || d.State != DownloadDone || d.File != "new.cbz" {
		t.Fatalf("replacement after rollback = %+v, %v", d, err)
	}
}

func TestDownloadLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c0, c1 := f.chapters[0], f.chapters[1]
	if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{c0, c1}); err != nil || n != 2 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{c0, c1}); err != nil || n != 0 {
		t.Fatalf("enqueue again = %d, %v", n, err)
	}
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{999}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown chapter: %v", err)
	}
	q, _ := f.db.Downloads(ctx, DownloadQueued)
	if len(q) != 2 || q[0].ChapterID != c0 || q[0].MangaTitle != "Fiction" || q[0].ChapterName == "" || q[0].SourceID == 0 {
		t.Fatalf("queue = %+v", q)
	}

	if ok, err := f.db.StartDownload(ctx, c0); !ok || err != nil {
		t.Fatalf("start = %v, %v", ok, err)
	}
	if ok, _ := f.db.StartDownload(ctx, c0); ok {
		t.Fatal("started twice")
	}
	if ok, _ := f.db.FinishDownload(ctx, c1, "x.cbz", 3, 10); ok {
		t.Fatal("finished a download that never started")
	}
	if ok, err := f.db.FinishDownload(ctx, c0, "c0.cbz", 3, 10); !ok || err != nil {
		t.Fatalf("finish = %v, %v", ok, err)
	}
	chs, _ := f.db.Chapters(ctx, f.manga)
	for _, c := range chs {
		if c.Downloaded != (c.ID == c0) {
			t.Fatalf("chapter %d downloaded = %v", c.ID, c.Downloaded)
		}
	}

	// A failed try with a retry time waits in the queue with its error;
	// starting again clears the wait.
	f.db.StartDownload(ctx, c1)
	again := time.Now().Add(time.Minute).Truncate(time.Millisecond)
	if tr, err := f.db.FailDownload(ctx, c1, "HTTP 503", again); tr != DownloadUpdated || err != nil {
		t.Fatalf("fail = %v, %v", tr, err)
	}
	if d, _ := f.db.Download(ctx, c1); d.State != DownloadQueued || d.Error != "HTTP 503" || d.Tries != 1 || !d.RetryAt.Equal(again) {
		t.Fatalf("download to retry = %+v", d)
	}
	if n, _ := f.db.EnqueueDownloads(ctx, []model.ChapterID{c1}); n != 0 {
		t.Fatal("queueing a download waiting to retry changed it")
	}
	f.db.StartDownload(ctx, c1)
	if d, _ := f.db.Download(ctx, c1); d.State != DownloadDownloading || d.Tries != 2 || !d.RetryAt.IsZero() {
		t.Fatalf("retrying download = %+v", d)
	}
	if tr, err := f.db.FailDownload(ctx, c1, "HTTP 403", time.Time{}); tr != DownloadUpdated || err != nil {
		t.Fatalf("fail = %v, %v", tr, err)
	}
	if d, _ := f.db.Download(ctx, c1); d.State != DownloadFailed || d.Error != "HTTP 403" || d.Tries != 2 || !d.RetryAt.IsZero() {
		t.Fatalf("failed download = %+v", d)
	}
	// Queued again by hand, it gets a fresh set of tries.
	if n, _ := f.db.EnqueueDownloads(ctx, []model.ChapterID{c1}); n != 1 {
		t.Fatal("a failed download was not queued again")
	}
	if d, _ := f.db.Download(ctx, c1); d.State != DownloadQueued || d.Tries != 0 || d.Error != "" {
		t.Fatalf("queued again = %+v", d)
	}

	// A download running when Shiki stopped goes back to the queue, its
	// try not counted.
	f.db.StartDownload(ctx, c1)
	if err := f.db.RequeueInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if s := downloadStates(t, f.db); s[c1] != DownloadQueued || s[c0] != DownloadDone {
		t.Fatalf("after restart: %v", s)
	}
	if d, _ := f.db.Download(ctx, c1); d.Tries != 0 {
		t.Fatalf("an interrupted try counted: %+v", d)
	}

	// Removing leaves finished downloads unless asked.
	gone, err := f.db.RemoveDownloads(ctx, []model.ChapterID{c0, c1, 999}, false)
	if err != nil || len(gone) != 1 || gone[0].ChapterID != c1 {
		t.Fatalf("remove = %+v, %v", gone, err)
	}
	gone, err = f.db.RemoveDownloads(ctx, []model.ChapterID{c0}, true)
	if err != nil || len(gone) != 1 || gone[0].File != "c0.cbz" {
		t.Fatalf("remove done = %+v, %v", gone, err)
	}
	if s := downloadStates(t, f.db); len(s) != 0 {
		t.Fatalf("left: %v", s)
	}
}

// TestSyncKeepsDownloads: a download is data like a read mark. A chapter
// that vanishes keeps it, and a matching successor takes it over.
func TestSyncKeepsDownloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c1 := f.chapters[0] // "fiction/1", number 1
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c1})
	f.db.StartDownload(ctx, c1)
	f.db.FinishDownload(ctx, c1, "c1.cbz", 2, 20)

	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Missing != 1 {
		t.Fatalf("sync = %+v", res)
	}
	if d, err := f.db.Download(ctx, c1); err != nil || d.State != DownloadDone {
		t.Fatalf("download of the vanished chapter = %+v, %v", d, err)
	}

	res, err = f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2},
		{URL: "new/1", Name: "第1话", Number: 1},
	})
	if err != nil || res.Transferred != 1 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	chs := chaptersByURL(t, f.db, f.manga)
	if old := chs["fiction/1"]; old.ID != c1 || old.MissingSince.IsZero() {
		t.Fatalf("predecessor = %+v, want chapter %d marked missing", old, c1)
	}
	d, err := f.db.Download(ctx, chs["new/1"].ID)
	if err != nil || d.File != "c1.cbz" || d.State != DownloadDone {
		t.Fatalf("download after transfer = %+v, %v", d, err)
	}
	if states := downloadStates(t, f.db); len(states) != 1 {
		t.Fatalf("download states after transfer = %v, want only the successor", states)
	}
}

// TestMergeMovesDownloads: a finished download moves to the successor as
// it is; a running one is queued again under its new chapter.
func TestMergeMovesDownloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c1 := f.chapters[0] // "fiction/1", number 1
	tasks, err := f.db.QueueDownloads(ctx, []model.ChapterID{c1}, false)
	if err != nil || len(tasks) != 1 || tasks[0].TaskID == "" {
		t.Fatalf("queue task = %+v, %v", tasks, err)
	}
	f.db.StartDownload(ctx, c1)
	f.db.FinishDownload(ctx, c1, "c1.cbz", 2, 20)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}})
	// A successor appears and is queued while the old chapter is missing.
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1}})
	chs := chaptersByURL(t, f.db, f.manga)
	if d, err := f.db.Download(ctx, chs["new/1"].ID); err != nil || d.TaskID != tasks[0].TaskID || d.File != "c1.cbz" || d.State != DownloadDone {
		t.Fatalf("download after transfer = %+v, %v", d, err)
	}

	c2 := chs["fiction/2"].ID
	tasks, err = f.db.QueueDownloads(ctx, []model.ChapterID{c2}, false)
	if err != nil || len(tasks) != 1 || tasks[0].TaskID == "" {
		t.Fatalf("queue task = %+v, %v", tasks, err)
	}
	f.db.StartDownload(ctx, c2)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "new/1", Name: "第1话", Number: 1}, {URL: "new/2", Name: "第2话", Number: 2}})
	chs = chaptersByURL(t, f.db, f.manga)
	if d, err := f.db.Download(ctx, chs["new/2"].ID); err != nil || d.TaskID != tasks[0].TaskID || d.State != DownloadQueued || d.Tries != 0 {
		t.Fatalf("running download after transfer = %+v, %v", d, err)
	}
}

// TestMergeWithDownloadsOnBoth: a finished download wins over one that is
// not, whichever side it is on.
func TestMergeWithDownloadsOnBoth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, doneOnFrom := range []bool{true, false} {
		f := newFixture(t)
		from, to := f.chapters[0], f.chapters[1]
		f.db.EnqueueDownloads(ctx, []model.ChapterID{from, to})
		done := map[bool]model.ChapterID{true: from, false: to}[doneOnFrom]
		f.db.StartDownload(ctx, done)
		f.db.FinishDownload(ctx, done, "done.cbz", 2, 20)
		err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, int64(from), int64(to)) })
		if err != nil {
			t.Fatal(err)
		}
		d, err := f.db.Download(ctx, to)
		if err != nil || d.State != DownloadDone || d.File != "done.cbz" {
			t.Fatalf("done on from=%v: %+v, %v", doneOnFrom, d, err)
		}
		if _, err := f.db.Download(ctx, from); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("from kept its download: %v", err)
		}
	}
}

// TestMergeCountsDroppedDownloadUntilSwept: when both sides are done, the
// destination keeps its file and the dropped one's size is counted through
// the orphan ledger, once, until its file goes. Same file names are counted
// once, and an unrelated download claiming a name is left alone.
func TestMergeCountsDroppedDownloadUntilSwept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	from, to := f.chapters[0], f.chapters[1]
	f.db.EnqueueDownloads(ctx, []model.ChapterID{from, to})
	f.db.StartDownload(ctx, from)
	f.db.FinishDownload(ctx, from, "from.cbz", 2, 20)
	f.db.StartDownload(ctx, to)
	f.db.FinishDownload(ctx, to, "to.cbz", 2, 40)

	used := func() int64 {
		t.Helper()
		n, err := f.db.DownloadedBytes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	merge := func(a, b model.ChapterID) {
		t.Helper()
		if err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, int64(a), int64(b)) }); err != nil {
			t.Fatal(err)
		}
	}
	if got := used(); got != 60 {
		t.Fatalf("before merge = %d, want 60", got)
	}
	rollback := errors.New("reconciliation cancelled")
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := mergeChapter(ctx, tx, int64(from), int64(to)); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("rollback = %v", err)
	}
	if rows, err := f.db.DownloadOrphans(ctx); err != nil || len(rows) != 0 || used() != 60 {
		t.Fatalf("rolled-back merge orphan rows = %v, error = %v", rows, err)
	}
	merge(from, to)
	if got := used(); got != 60 {
		t.Fatalf("after merge = %d, want the survivor plus the dropped file (60)", got)
	}
	if rows, err := f.db.DownloadOrphans(ctx); err != nil || len(rows) != 1 || rows["from.cbz"] != 20 {
		t.Fatalf("orphan rows = %v, error = %v", rows, err)
	}
	if d, err := f.db.Download(ctx, to); err != nil || d.File != "to.cbz" || d.State != DownloadDone {
		t.Fatalf("survivor = %+v, %v", d, err)
	}
	// Clearing the ledger row when the file is gone takes the size with it.
	if err := f.db.ClearDownloadOrphan(ctx, "from.cbz"); err != nil {
		t.Fatal(err)
	}
	if got := used(); got != 40 {
		t.Fatalf("after sweep = %d, want the survivor alone (40)", got)
	}

	// Two different files both counted once each; the survivor's row and
	// size stay as they were.
	if orphans, err := f.db.DownloadOrphans(ctx); err != nil || len(orphans) != 0 {
		t.Fatalf("after sweeping = %v, %v", orphans, err)
	}

	// The same name on both sides is one file: the survivor's row counts it
	// and the ledger adds nothing.
	f2 := newFixture(t)
	a, b := f2.chapters[0], f2.chapters[1]
	for _, c := range []struct {
		id   model.ChapterID
		file string
		size int64
	}{{a, "same.cbz", 20}, {b, "same.cbz", 20}} {
		f2.db.EnqueueDownloads(ctx, []model.ChapterID{c.id})
		f2.db.StartDownload(ctx, c.id)
		f2.db.FinishDownload(ctx, c.id, c.file, 2, c.size)
	}
	if err := f2.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, int64(a), int64(b)) }); err != nil {
		t.Fatal(err)
	}
	if n, _ := f2.db.DownloadedBytes(ctx); n != 20 {
		t.Fatalf("same file on both sides = %d, want 20", n)
	}

	// A file another done download claims is not counted again.
	f3 := newFixture(t)
	if _, err := f3.db.SyncChapters(ctx, f3.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1},
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
		{URL: "fiction/3", Name: "第3话", Number: 3, SourceOrder: 2},
	}); err != nil {
		t.Fatal(err)
	}
	chs, _ := f3.db.Chapters(ctx, f3.manga)
	a, b, other := chs[0].ID, chs[1].ID, chs[2].ID
	for _, c := range []struct {
		id   model.ChapterID
		file string
		size int64
	}{{a, "claimed.cbz", 20}, {b, "keep.cbz", 40}, {other, "claimed.cbz", 5}} {
		f3.db.EnqueueDownloads(ctx, []model.ChapterID{c.id})
		f3.db.StartDownload(ctx, c.id)
		f3.db.FinishDownload(ctx, c.id, c.file, 2, c.size)
	}
	if err := f3.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, int64(a), int64(b)) }); err != nil {
		t.Fatal(err)
	}
	if n, _ := f3.db.DownloadedBytes(ctx); n != 45 {
		t.Fatalf("a file another row claims = %d, want 40 + 5", n)
	}
}

func TestMoveDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var infos []model.ChapterInfo
	for i := range 5 {
		infos = append(infos, model.ChapterInfo{URL: fmt.Sprintf("fiction/%d", i+1), Name: fmt.Sprintf("第%d话", i+1),
			Number: float64(i + 1), SourceOrder: 4 - i})
	}
	if _, err := f.db.SyncChapters(ctx, f.manga, infos); err != nil {
		t.Fatal(err)
	}
	chs, _ := f.db.Chapters(ctx, f.manga)
	byName := map[string]model.ChapterID{}
	for _, c := range chs {
		byName[c.Name] = c.ID
	}
	a, b, c, d, e := byName["第1话"], byName["第2话"], byName["第3话"], byName["第4话"], byName["第5话"]
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{a, b, c, d}); err != nil {
		t.Fatal(err)
	}
	// a finishes, so it is out of the queue the indexes count.
	f.db.StartDownload(ctx, a)
	f.db.FinishDownload(ctx, a, "a.cbz", 1, 1)
	queue := func() []model.ChapterID {
		t.Helper()
		ds, err := f.db.Downloads(ctx, DownloadQueued, DownloadDownloading, DownloadFailed)
		if err != nil {
			t.Fatal(err)
		}
		var out []model.ChapterID
		for _, d := range ds {
			out = append(out, d.ChapterID)
		}
		return out
	}
	for _, step := range []struct {
		id   model.ChapterID
		to   int
		want []model.ChapterID
	}{
		{d, 0, []model.ChapterID{d, b, c}},
		{d, 99, []model.ChapterID{b, c, d}},
		{b, 1, []model.ChapterID{c, b, d}},
		{c, -5, []model.ChapterID{c, b, d}},
	} {
		if err := f.db.MoveDownload(ctx, step.id, step.to); err != nil {
			t.Fatal(err)
		}
		if got := queue(); !slices.Equal(got, step.want) {
			t.Fatalf("move %d to %d: %v, want %v", step.id, step.to, got, step.want)
		}
	}
	// Later enqueues still go last.
	f.db.EnqueueDownloads(ctx, []model.ChapterID{e})
	if got := queue(); !slices.Equal(got, []model.ChapterID{c, b, d, e}) {
		t.Fatalf("after enqueue: %v", got)
	}
	if err := f.db.MoveDownload(ctx, a, 0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("moving a finished download: %v", err)
	}

	f.db.StartDownload(ctx, c)
	if tr, err := f.db.RequeueDownload(ctx, c); tr != DownloadUpdated || err != nil {
		t.Fatalf("requeue = %v, %v", tr, err)
	}
	if dl, _ := f.db.Download(ctx, c); dl.State != DownloadQueued || dl.Tries != 0 {
		t.Fatalf("requeued = %+v", dl)
	}
	if got := queue(); !slices.Equal(got, []model.ChapterID{c, b, d, e}) {
		t.Fatalf("requeue moved it: %v", got)
	}
	if tr, err := f.db.RequeueDownload(ctx, c); tr != DownloadUnchanged || err != nil {
		t.Fatalf("requeued a download that was not running: %v, %v", tr, err)
	}
}

// TestDownloadRetryMigration: downloads from before retries keep their
// state, tries and error, with nothing waiting to retry.
func TestDownloadRetryMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const c1 model.ChapterID = 2
	db := upgradeFrom(t, 20,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at)
			VALUES (1, 1, '/c1', 'C1', 0), (2, 1, '/c2', 'C2', 0)`,
		`INSERT INTO download (chapter_id, state, position, tries, error, queued_at)
			VALUES (1, 'queued', 1, 0, '', 0), (2, 'failed', 2, 1, 'HTTP 404', 0)`,
	)
	all, err := db.Downloads(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("downloads after the migration = %+v, %v", all, err)
	}
	for _, d := range all {
		want := DownloadQueued
		if d.ChapterID == c1 {
			want = DownloadFailed
		}
		if d.State != want || !d.RetryAt.IsZero() || (d.ChapterID == c1) != (d.Tries == 1 && d.Error == "HTTP 404") {
			t.Fatalf("download after the migration = %+v", d)
		}
	}
}

// TestDeleteReadDownloads: a download goes only when the reader and every
// follower of the manga want read downloads deleted and have read the
// chapter, nobody bookmarked it, and the source still lists it.
func TestDeleteReadDownloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c0, c1 := f.chapters[0], f.chapters[1]
	for _, c := range f.chapters {
		f.db.EnqueueDownloads(ctx, []model.ChapterID{c})
		f.db.StartDownload(ctx, c)
		f.db.FinishDownload(ctx, c, fmt.Sprintf("%d.cbz", c), 2, 20)
	}
	read := func(uid model.UserID, c model.ChapterID) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, uid, []model.ChapterID{c}, StatePatch{Read: ptr(true)}); err != nil {
			t.Fatal(err)
		}
	}
	// deleted stores who has the setting on, as the settings service
	// would, and deletes as reader.
	deleted := func(reader model.UserID, deleting ...model.UserID) []model.ChapterID {
		t.Helper()
		for _, u := range []model.UserID{f.alice, f.bob} {
			values := map[string]string{}
			if slices.Contains(deleting, u) {
				values["deleteAfterRead"] = "true"
			}
			if err := f.db.ReplaceUserSettings(ctx, u, values); err != nil {
				t.Fatal(err)
			}
		}
		gone, err := f.db.DeleteReadDownloads(ctx, reader, []model.ChapterID{c0, c1}, "deleteAfterRead")
		if err != nil {
			t.Fatal(err)
		}
		var ids []model.ChapterID
		for _, d := range gone {
			ids = append(ids, d.ChapterID)
		}
		return ids
	}

	read(f.alice, c0)
	if got := deleted(f.alice, f.bob); got != nil {
		t.Fatalf("the reader does not delete read downloads, yet %v went", got)
	}
	if got := deleted(f.alice, f.alice, f.bob); got != nil {
		t.Fatalf("bob has not read it, yet %v went", got)
	}
	read(f.bob, c0)
	if got := deleted(f.alice, f.alice); got != nil {
		t.Fatalf("bob follows the manga and keeps downloads, yet %v went", got)
	}
	f.db.PatchChapterStates(ctx, f.bob, []model.ChapterID{c0}, StatePatch{Bookmarked: ptr(true)})
	if got := deleted(f.alice, f.alice, f.bob); got != nil {
		t.Fatalf("bob bookmarked it, yet %v went", got)
	}
	f.db.PatchChapterStates(ctx, f.bob, []model.ChapterID{c0}, StatePatch{Bookmarked: ptr(false)})
	key := model.MetaKey{Scope: model.MetaChapter, TargetID: int64(c0), Key: testBookmarkKey}
	if err := f.db.SetMeta(ctx, f.bob, map[model.MetaKey]string{key: "2"}); err != nil {
		t.Fatal(err)
	}
	if got := deleted(f.alice, f.alice, f.bob); got != nil {
		t.Fatalf("page bookmark lost its download: %v", got)
	}
	if err := f.db.DeleteMeta(ctx, f.bob, key); err != nil {
		t.Fatal(err)
	}
	if got := deleted(f.alice, f.alice, f.bob); !slices.Equal(got, []model.ChapterID{c0}) {
		t.Fatalf("deleted %v, want only the chapter both read", got)
	}
	if _, err := f.db.Download(ctx, c0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("download still there: %v", err)
	}

	// Without followers only the reader counts, and a chapter the source
	// withdrew stays.
	f.db.RemoveFromLibrary(ctx, f.alice, f.manga)
	f.db.RemoveFromLibrary(ctx, f.bob, f.manga)
	read(f.alice, c1)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/1", Name: "第1话", Number: 1}})
	if got := deleted(f.alice, f.alice); got != nil {
		t.Fatalf("a chapter the source withdrew was deleted: %v", got)
	}
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/1", Name: "第1话", Number: 1}, {URL: "fiction/2", Name: "第2话", Number: 2}})
	if got := deleted(f.alice, f.alice); !slices.Equal(got, []model.ChapterID{c1}) {
		t.Fatalf("deleted %v, want the chapter alice read alone", got)
	}

	// A download still queued when the chapter is read goes too, or its
	// file would arrive afterwards and stay.
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c0})
	if got := deleted(f.alice, f.alice); !slices.Equal(got, []model.ChapterID{c0}) {
		t.Fatalf("deleted %v, want the queued download of the chapter read", got)
	}
}

// TestDeleteReadDownloadsCountsWorkFollowers: a user who follows a manga
// only as an edition of a work in their library still needs its download.
func TestDeleteReadDownloadsCountsWorkFollowers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c0 := f.chapters[0]
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c0})
	f.db.StartDownload(ctx, c0)
	f.db.FinishDownload(ctx, c0, "c0.cbz", 2, 20)
	for _, u := range []model.UserID{f.alice, f.bob} {
		if err := f.db.ReplaceUserSettings(ctx, u, map[string]string{"deleteAfterRead": "true"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c0}, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	// Bob follows the manga through a work whose other edition is in his library.
	other := addWorkManga(t, f.db, f.source, "/work-follower/other")
	if err := f.db.AddToLibrary(ctx, f.bob, other); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RemoveFromLibrary(ctx, f.bob, f.manga); err != nil {
		t.Fatal(err)
	}
	createTestWork(t, f.db, f.bob, other, other, f.manga)
	if gone, err := f.db.DeleteReadDownloads(ctx, f.alice, []model.ChapterID{c0}, "deleteAfterRead"); err != nil || len(gone) != 0 {
		t.Fatalf("bob has not read it through his work, yet %+v went (%v)", gone, err)
	}
	// Out of his library, the work no longer keeps the download.
	if err := f.db.RemoveFromLibrary(ctx, f.bob, other); err != nil {
		t.Fatal(err)
	}
	if gone, err := f.db.DeleteReadDownloads(ctx, f.alice, []model.ChapterID{c0}, "deleteAfterRead"); err != nil || len(gone) != 1 {
		t.Fatalf("deleted %+v (%v), want the chapter alice read", gone, err)
	}
}

// referenceNextQueuedDownloads mirrors the pre-optimization Manager.dispatch
// selection logic (full queue scan + Go-side filtering) for equivalence checks.
func referenceNextQueuedDownloads(t *testing.T, db *DB, now time.Time, busySources []model.SourceID, limit int) ([]Download, time.Time) {
	t.Helper()
	if limit <= 0 {
		return nil, time.Time{}
	}
	queue, err := db.Downloads(context.Background(), DownloadQueued)
	if err != nil {
		t.Fatal(err)
	}
	busy := make(map[model.SourceID]bool, len(busySources)+limit)
	for _, s := range busySources {
		busy[s] = true
	}
	var out []Download
	var next time.Time
	for _, d := range queue {
		if len(out) >= limit {
			break
		}
		if d.RetryAt.After(now) {
			if next.IsZero() || d.RetryAt.Before(next) {
				next = d.RetryAt
			}
			continue
		}
		if busy[d.SourceID] {
			continue
		}
		busy[d.SourceID] = true
		out = append(out, d)
	}
	return out, next
}

func TestNextQueuedDownloadsEquivalence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.UnixMilli(1700000000000).UTC()
	nowMs := now.UnixMilli()

	// Empty queue case.
	emptyDB, err := Open(ctx, t.TempDir()+"/empty.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { emptyDB.Close() })
	got, next, err := emptyDB.NextQueuedDownloads(ctx, now, []model.SourceID{1}, 3)
	if err != nil || len(got) != 0 || !next.IsZero() {
		t.Fatalf("empty queue = %+v, next=%v, err=%v", got, next, err)
	}

	// Populated queue with multiple sources, retry boundaries, tied positions,
	// and non-queued states.
	db, err := Open(ctx, t.TempDir()+"/shiki.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	setup := []string{
		`INSERT INTO source (id, key, kind, name) VALUES
			(1, 's1', 'plugin', 'S1'),
			(2, 's2', 'plugin', 'S2'),
			(3, 's3', 'plugin', 'S3'),
			(4, 's4', 'plugin', 'S4'),
			(5, 's5', 'plugin', 'S5')`,
		fmt.Sprintf(`INSERT INTO manga (id, source_id, url, title, created_at) VALUES
			(1, 1, '/m1', 'M1', %d),
			(2, 2, '/m2', 'M2', %d),
			(3, 3, '/m3', 'M3', %d),
			(4, 4, '/m4', 'M4', %d),
			(5, 5, '/m5', 'M5', %d)`, nowMs, nowMs, nowMs, nowMs, nowMs),
		fmt.Sprintf(`INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at) VALUES
			(10, 1, '/c10', 'C10', 10, 10, %d),
			(11, 1, '/c11', 'C11', 11, 11, %d),
			(20, 2, '/c20', 'C20', 20, 20, %d),
			(21, 2, '/c21', 'C21', 21, 21, %d),
			(30, 3, '/c30', 'C30', 30, 30, %d),
			(31, 3, '/c31', 'C31', 31, 31, %d),
			(40, 4, '/c40', 'C40', 40, 40, %d),
			(41, 4, '/c41', 'C41', 41, 41, %d),
			(50, 5, '/c50', 'C50', 50, 50, %d),
			(51, 5, '/c51', 'C51', 51, 51, %d)`,
			nowMs, nowMs, nowMs, nowMs, nowMs, nowMs, nowMs, nowMs, nowMs, nowMs),
		// Queue layout:
		// ch 10 (src 1, pos 1): future retry (now + 30s)
		// ch 11 (src 1, pos 2): ready (retry_at = NULL)
		// ch 20 (src 2, pos 3): ready (retry_at = now - 1ms)
		// ch 21 (src 2, pos 4): ready (retry_at = NULL) - duplicate source 2
		// ch 30 (src 3, pos 5): ready (retry_at = now exact boundary)
		// ch 31 (src 3, pos 5): downloading (ignored)
		// ch 40 (src 4, pos 5): ready (retry_at = NULL) - ties pos 5 with ch 30, ordered by chapter_id
		// ch 41 (src 4, pos 6): future retry (now + 10s, earliest future retry)
		// ch 50 (src 5, pos 7): done (ignored)
		// ch 51 (src 5, pos 8): failed (ignored)
		fmt.Sprintf(`INSERT INTO download (chapter_id, state, position, retry_at, queued_at) VALUES
			(10, 'queued', 1, %d, %d),
			(11, 'queued', 2, NULL, %d),
			(20, 'queued', 3, %d, %d),
			(21, 'queued', 4, NULL, %d),
			(30, 'queued', 5, %d, %d),
			(31, 'downloading', 5, NULL, %d),
			(40, 'queued', 5, NULL, %d),
			(41, 'queued', 6, %d, %d),
			(50, 'done', 7, NULL, %d),
			(51, 'failed', 8, NULL, %d)`,
			now.Add(30*time.Second).UnixMilli(), nowMs,
			nowMs,
			nowMs-1, nowMs,
			nowMs,
			nowMs, nowMs,
			nowMs,
			nowMs,
			now.Add(10*time.Second).UnixMilli(), nowMs,
			nowMs,
			nowMs),
	}
	for _, q := range setup {
		if _, err := db.w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	cases := []struct {
		name  string
		busy  []model.SourceID
		limit int
	}{
		{"zero_limit", nil, 0},
		{"negative_limit", nil, -2},
		{"no_busy_limit_1", nil, 1},
		{"no_busy_limit_2", nil, 2},
		{"no_busy_limit_3", nil, 3},
		{"no_busy_limit_10", nil, 10},
		{"busy_src1_limit_3", []model.SourceID{1}, 3},
		{"busy_src1_src2_limit_3", []model.SourceID{1, 2}, 3},
		{"busy_dup_sources", []model.SourceID{2, 2, 3}, 3},
		{"all_ready_sources_busy", []model.SourceID{1, 2, 3, 4}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantNext := referenceNextQueuedDownloads(t, db, now, tc.busy, tc.limit)
			got, gotNext, err := db.NextQueuedDownloads(ctx, now, tc.busy, tc.limit)
			if err != nil {
				t.Fatalf("NextQueuedDownloads error: %v", err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("ready mismatch:\ngot:  %+v\nwant: %+v", got, want)
			}
			// When fewer than limit ready items were found, nextRetry must
			// match the earliest future retry across queued rows.
			if len(got) < tc.limit && !gotNext.Equal(wantNext) {
				t.Fatalf("nextRetry = %v, want %v", gotNext, wantNext)
			}
		})
	}
}

func TestRemoveDownloadsBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.UnixMilli(1700000000000).UTC()

	// Empty input.
	f := newFixture(t)
	if gone, err := f.db.RemoveDownloads(ctx, nil, false); err != nil || gone != nil {
		t.Fatalf("empty nil = %+v, %v", gone, err)
	}
	if gone, err := f.db.RemoveDownloads(ctx, []model.ChapterID{}, true); err != nil || gone != nil {
		t.Fatalf("empty slice = %+v, %v", gone, err)
	}

	// Duplicate IDs, missing IDs, order preservation, and withDone=false/true.
	c0, c1 := f.chapters[0], f.chapters[1]
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{c0, c1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.StartDownload(ctx, c0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.FinishDownload(ctx, c0, "c0.cbz", 2, 20); err != nil {
		t.Fatal(err)
	}

	gone, err := f.db.RemoveDownloads(ctx, []model.ChapterID{999, c0, c1, c1, c0, 888}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0].ChapterID != c1 {
		t.Fatalf("withDone=false removed %+v, want [%d]", gone, c1)
	}
	if d, err := f.db.Download(ctx, c0); err != nil || d.State != DownloadDone {
		t.Fatalf("done download should remain: %+v, %v", d, err)
	}
	gone, err = f.db.RemoveDownloads(ctx, []model.ChapterID{c0, c0, 999}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0].ChapterID != c0 || gone[0].File != "c0.cbz" {
		t.Fatalf("withDone=true removed %+v, want [%d]", gone, c0)
	}

	// Multi-batch (>500 IDs) with duplicates, missing IDs, and reverse order.
	const total = 1050
	db, err := Open(ctx, t.TempDir()+"/batch.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ids := seedQueuedDownloads(t, db, total, 5, 0, now)

	// Mark every 10th chapter as done to verify withDone=false across batches.
	if _, err := db.w.ExecContext(ctx, `UPDATE download SET state = 'done', file = chapter_id || '.cbz' WHERE chapter_id % 10 = 0`); err != nil {
		t.Fatal(err)
	}

	// Request in reverse order with duplicates and missing IDs interspersed.
	req := make([]model.ChapterID, 0, total+120)
	var wantNonDone []model.ChapterID
	var wantDone []model.ChapterID
	for i := len(ids) - 1; i >= 0; i-- {
		id := ids[i]
		req = append(req, id)
		if i%25 == 0 {
			req = append(req, id)                         // duplicate
			req = append(req, model.ChapterID(total+i+1)) // missing
		}
		if id%10 == 0 {
			wantDone = append(wantDone, id)
		} else {
			wantNonDone = append(wantNonDone, id)
		}
	}

	removed, err := db.RemoveDownloads(ctx, req, false)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]model.ChapterID, len(removed))
	for i, d := range removed {
		gotIDs[i] = d.ChapterID
	}
	if !slices.Equal(gotIDs, wantNonDone) {
		t.Fatalf("multi-batch withDone=false len=%d, want %d (first mismatch)", len(gotIDs), len(wantNonDone))
	}

	// Now remove the remaining done downloads with withDone=true.
	removedDone, err := db.RemoveDownloads(ctx, req, true)
	if err != nil {
		t.Fatal(err)
	}
	gotDoneIDs := make([]model.ChapterID, len(removedDone))
	for i, d := range removedDone {
		gotDoneIDs[i] = d.ChapterID
	}
	if !slices.Equal(gotDoneIDs, wantDone) {
		t.Fatalf("multi-batch withDone=true len=%d, want %d", len(gotDoneIDs), len(wantDone))
	}
	if left := downloadStates(t, db); len(left) != 0 {
		t.Fatalf("remaining downloads = %d, want 0", len(left))
	}
}

func TestForgetMissingDownloadsAndClearDownloadOrphans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c0, c1 := f.chapters[0], f.chapters[1]

	// Empty inputs are no-ops.
	if gone, err := f.db.ForgetMissingDownloads(ctx, nil, nil); err != nil || len(gone) != 0 {
		t.Fatalf("empty ForgetMissingDownloads = %+v, %v", gone, err)
	}
	if err := f.db.ClearDownloadOrphans(ctx, nil); err != nil {
		t.Fatalf("empty ClearDownloadOrphans: %v", err)
	}

	// Seed two done downloads and two orphan ledger rows.
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{c0, c1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   model.ChapterID
		file string
		size int64
	}{
		{c0, "c0.cbz", 100},
		{c1, "c1.cbz", 200},
	} {
		if ok, err := f.db.StartDownload(ctx, c.id); !ok || err != nil {
			t.Fatalf("start %d: %v, %v", c.id, ok, err)
		}
		if ok, err := f.db.FinishDownload(ctx, c.id, c.file, 2, c.size); !ok || err != nil {
			t.Fatalf("finish %d: %v, %v", c.id, ok, err)
		}
	}
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO download_orphan (file, size) VALUES ('orph-a.cbz', 300), ('orph-b.cbz', 400)`); err != nil {
		t.Fatal(err)
	}

	// Cancelled context leaves both download and download_orphan untouched.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if gone, err := f.db.ForgetMissingDownloads(cancelled, []model.ChapterID{c0}, []string{"orph-a.cbz"}); err == nil || gone != nil {
		t.Fatalf("cancelled ForgetMissingDownloads = %+v, %v; want nil, error", gone, err)
	}
	if used, err := f.db.DownloadedBytes(ctx); err != nil || used != 1000 {
		t.Fatalf("DownloadedBytes after cancelled forget = %d, %v; want 1000", used, err)
	}

	// Partial atomic removal: drop c0 and orph-a.cbz, keep c1 and orph-b.cbz.
	gone, err := f.db.ForgetMissingDownloads(ctx, []model.ChapterID{c0, c0, 99999}, []string{"orph-a.cbz", "orph-a.cbz", "missing.cbz"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0].ChapterID != c0 || gone[0].File != "c0.cbz" {
		t.Fatalf("ForgetMissingDownloads removed %+v, want [c0]", gone)
	}
	if d, err := f.db.Download(ctx, c1); err != nil || d.State != DownloadDone {
		t.Fatalf("c1 should remain: %+v, %v", d, err)
	}
	orphans, err := f.db.DownloadOrphans(ctx)
	if err != nil || len(orphans) != 1 || orphans["orph-b.cbz"] != 400 {
		t.Fatalf("remaining orphans = %v, %v; want map[orph-b.cbz:400]", orphans, err)
	}
	if used, err := f.db.DownloadedBytes(ctx); err != nil || used != 600 {
		t.Fatalf("DownloadedBytes = %d, %v; want 600", used, err)
	}

	// Orphan-only ForgetMissingDownloads (no chapters) clears remaining orphan.
	gone, err = f.db.ForgetMissingDownloads(ctx, nil, []string{"orph-b.cbz"})
	if err != nil || len(gone) != 0 {
		t.Fatalf("orphan-only ForgetMissingDownloads = %+v, %v", gone, err)
	}
	if orphans, err := f.db.DownloadOrphans(ctx); err != nil || len(orphans) != 0 {
		t.Fatalf("orphans after orphan-only forget = %v, %v; want empty", orphans, err)
	}
	if used, err := f.db.DownloadedBytes(ctx); err != nil || used != 200 {
		t.Fatalf("DownloadedBytes = %d, %v; want 200", used, err)
	}

	// Multi-batch (>500) ClearDownloadOrphans with duplicates and missing names.
	const totalOrphans = 620
	req := make([]string, 0, totalOrphans+30)
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		for i := range totalOrphans {
			name := fmt.Sprintf("batch-orphan-%04d.cbz", i)
			if _, err := tx.ExecContext(ctx, `INSERT INTO download_orphan (file, size) VALUES (?, 10)`, name); err != nil {
				return err
			}
			req = append(req, name)
			if i%30 == 0 {
				req = append(req, name, fmt.Sprintf("absent-%04d.cbz", i))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.ClearDownloadOrphans(ctx, req); err != nil {
		t.Fatal(err)
	}
	if orphans, err := f.db.DownloadOrphans(ctx); err != nil || len(orphans) != 0 {
		t.Fatalf("orphans after multi-batch clear = %d, %v; want 0", len(orphans), err)
	}
}
