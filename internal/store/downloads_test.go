package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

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

	f.db.StartDownload(ctx, c1)
	if ok, _ := f.db.FailDownload(ctx, c1, "HTTP 403"); !ok {
		t.Fatal("fail")
	}
	if d, _ := f.db.Download(ctx, c1); d.State != DownloadFailed || d.Error != "HTTP 403" || d.Tries != 1 {
		t.Fatalf("failed download = %+v", d)
	}
	if n, _ := f.db.EnqueueDownloads(ctx, []model.ChapterID{c1}); n != 1 {
		t.Fatal("a failed download was not queued again")
	}

	// A download running when Shiki stopped goes back to the queue.
	f.db.StartDownload(ctx, c1)
	if err := f.db.RequeueInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if s := downloadStates(t, f.db); s[c1] != DownloadQueued || s[c0] != DownloadDone {
		t.Fatalf("after restart: %v", s)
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
	if _, ok := chs["fiction/1"]; ok {
		t.Fatal("emptied predecessor kept")
	}
	d, err := f.db.Download(ctx, chs["new/1"].ID)
	if err != nil || d.File != "c1.cbz" || d.State != DownloadDone {
		t.Fatalf("download after transfer = %+v, %v", d, err)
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
	if d, err := f.db.Download(ctx, chs["new/2"].ID); err != nil || d.State != DownloadQueued {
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
