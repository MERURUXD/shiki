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
	if ok, _ := f.db.FailDownload(ctx, c1, "HTTP 503", again); !ok {
		t.Fatal("fail")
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
	if ok, _ := f.db.FailDownload(ctx, c1, "HTTP 403", time.Time{}); !ok {
		t.Fatal("fail")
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

func TestMoveDownload(t *testing.T) {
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
	if ok, err := f.db.RequeueDownload(ctx, c); !ok || err != nil {
		t.Fatalf("requeue = %v, %v", ok, err)
	}
	if dl, _ := f.db.Download(ctx, c); dl.State != DownloadQueued || dl.Tries != 0 {
		t.Fatalf("requeued = %+v", dl)
	}
	if got := queue(); !slices.Equal(got, []model.ChapterID{c, b, d, e}) {
		t.Fatalf("requeue moved it: %v", got)
	}
	if ok, _ := f.db.RequeueDownload(ctx, c); ok {
		t.Fatal("requeued a download that was not running")
	}
}

// TestDownloadRetryMigration: downloads from before retries keep their
// state, tries and error, with nothing waiting to retry.
func TestDownloadRetryMigration(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	c0, c1 := f.chapters[0], f.chapters[1]
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c0, c1})
	f.db.StartDownload(ctx, c1)
	f.db.FailDownload(ctx, c1, "HTTP 404", time.Time{})
	var path string
	if err := f.db.w.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	// Back to the schema before the migration, undoing the later ones too:
	// migrations run from the highest version applied.
	for _, q := range []string{`DROP INDEX chapter_state_chapter`, `DROP INDEX read_event_by_chapter`, `DROP INDEX user_meta_target`,
		`ALTER TABLE download DROP COLUMN retry_at`, `DELETE FROM schema_migrations WHERE version >= 21`} {
		if _, err := f.db.w.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	f.db.Close()

	db := openAt(t, path)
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
