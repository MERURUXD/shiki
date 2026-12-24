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
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c1})
	f.db.StartDownload(ctx, c1)
	f.db.FinishDownload(ctx, c1, "c1.cbz", 2, 20)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}})
	// A successor appears and is queued while the old chapter is missing.
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1}})
	chs := chaptersByURL(t, f.db, f.manga)
	if d, err := f.db.Download(ctx, chs["new/1"].ID); err != nil || d.File != "c1.cbz" || d.State != DownloadDone {
		t.Fatalf("download after transfer = %+v, %v", d, err)
	}

	c2 := chs["fiction/2"].ID
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c2})
	f.db.StartDownload(ctx, c2)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "new/1", Name: "第1话", Number: 1}, {URL: "new/2", Name: "第2话", Number: 2}})
	chs = chaptersByURL(t, f.db, f.manga)
	if d, err := f.db.Download(ctx, chs["new/2"].ID); err != nil || d.State != DownloadQueued || d.Tries != 0 {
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
