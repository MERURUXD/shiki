package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestSyncChaptersAffectedDownloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("downloading chapter merged to new URL", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		oldCh := f.chapters[0]
		if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{oldCh}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		if ok, err := f.db.StartDownload(ctx, oldCh); !ok || err != nil {
			t.Fatalf("start = %v, %v", ok, err)
		}

		res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/1-v2", Name: "第1话", Number: 1},
			{URL: "fiction/2", Name: "第2话", Number: 2},
		})
		if err != nil {
			t.Fatalf("SyncChapters: %v", err)
		}
		if res.Transferred != 1 {
			t.Fatalf("Transferred = %d, want 1", res.Transferred)
		}
		if !slices.Equal(res.AffectedDownloads, []model.ChapterID{oldCh}) {
			t.Fatalf("AffectedDownloads = %v, want [%d]", res.AffectedDownloads, oldCh)
		}
		newCh := res.IDs[0]
		d, err := f.db.Download(ctx, newCh)
		if err != nil {
			t.Fatalf("Download(newCh): %v", err)
		}
		if d.State != DownloadQueued || d.Tries != 0 {
			t.Fatalf("migrated download = %+v, want queued with tries=0", d)
		}
	})

	t.Run("done predecessor overwrites downloading successor", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		fromCh := f.chapters[0]
		if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{fromCh}); err != nil || n != 1 {
			t.Fatalf("enqueue from = %d, %v", n, err)
		}
		if ok, err := f.db.StartDownload(ctx, fromCh); !ok || err != nil {
			t.Fatalf("start from = %v, %v", ok, err)
		}
		if ok, err := f.db.FinishDownload(ctx, fromCh, "from.cbz", 3, 30); !ok || err != nil {
			t.Fatalf("finish from = %v, %v", ok, err)
		}

		// Overlap both URLs, start downloading the newer URL, then drop the older URL.
		overlap, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/1", Name: "第1话", Number: 1},
			{URL: "fiction/1-new", Name: "第1话", Number: 1},
			{URL: "fiction/2", Name: "第2话", Number: 2},
		})
		if err != nil {
			t.Fatalf("SyncChapters overlap: %v", err)
		}
		toCh := overlap.IDs[1]
		if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{toCh}); err != nil || n != 1 {
			t.Fatalf("enqueue to = %d, %v", n, err)
		}
		if ok, err := f.db.StartDownload(ctx, toCh); !ok || err != nil {
			t.Fatalf("start to = %v, %v", ok, err)
		}

		res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/1-new", Name: "第1话", Number: 1},
			{URL: "fiction/2", Name: "第2话", Number: 2},
		})
		if err != nil {
			t.Fatalf("SyncChapters drop old: %v", err)
		}
		if !slices.Equal(res.AffectedDownloads, []model.ChapterID{toCh}) {
			t.Fatalf("AffectedDownloads = %v, want [%d]", res.AffectedDownloads, toCh)
		}
		d, err := f.db.Download(ctx, toCh)
		if err != nil || d.State != DownloadDone || d.File != "from.cbz" {
			t.Fatalf("toCh download = %+v, %v; want done from.cbz", d, err)
		}
	})

	t.Run("done predecessor with no successor download reports none affected", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		fromCh := f.chapters[0]
		if n, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{fromCh}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		if ok, err := f.db.StartDownload(ctx, fromCh); !ok || err != nil {
			t.Fatalf("start = %v, %v", ok, err)
		}
		if ok, err := f.db.FinishDownload(ctx, fromCh, "done.cbz", 2, 20); !ok || err != nil {
			t.Fatalf("finish = %v, %v", ok, err)
		}

		res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/1-v2", Name: "第1话", Number: 1},
			{URL: "fiction/2", Name: "第2话", Number: 2},
		})
		if err != nil {
			t.Fatalf("SyncChapters: %v", err)
		}
		if len(res.AffectedDownloads) != 0 {
			t.Fatalf("AffectedDownloads = %v, want empty", res.AffectedDownloads)
		}
	})

	t.Run("failed sync returns empty result", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res, err := f.db.SyncChapters(ctx, f.manga, nil)
		if !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("SyncChapters(nil) err = %v, want ErrInvalid", err)
		}
		if len(res.AffectedDownloads) != 0 {
			t.Fatalf("AffectedDownloads = %v, want empty", res.AffectedDownloads)
		}
	})
}

func TestInstallPluginAffectedDownloadsAndSourceRemaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("move-only remap reports in-flight download and source remap", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		if _, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-remap", Version: "1.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-v1", Name: "Src V1", Lang: "en", MihonIDs: []int64{9001}},
		}); err != nil {
			t.Fatal(err)
		}
		srcs, err := db.Sources(ctx)
		if err != nil || len(srcs) != 1 {
			t.Fatalf("sources = %+v, %v", srcs, err)
		}
		oldSrc := srcs[0].ID
		ms, err := db.AddBrowsedManga(ctx, oldSrc, []model.MangaInfo{{URL: "manga/1", Title: "Moved"}})
		if err != nil {
			t.Fatal(err)
		}
		mID := ms[0].ID
		sres, err := db.SyncChapters(ctx, mID, []model.ChapterInfo{{URL: "ch/1", Name: "Ch 1", Number: 1}})
		if err != nil {
			t.Fatal(err)
		}
		ch := sres.IDs[0]
		if _, err := db.EnqueueDownloads(ctx, []model.ChapterID{ch}); err != nil {
			t.Fatal(err)
		}
		if ok, err := db.StartDownload(ctx, ch); !ok || err != nil {
			t.Fatalf("StartDownload = %v, %v", ok, err)
		}

		ires, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-remap", Version: "2.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-v2", Name: "Src V2", Lang: "en", MihonIDs: []int64{9001}},
		})
		if err != nil {
			t.Fatalf("InstallPlugin v2: %v", err)
		}
		srcsAfter, err := db.Sources(ctx)
		if err != nil || len(srcsAfter) != 1 {
			t.Fatalf("sources after = %+v, %v", srcsAfter, err)
		}
		newSrc := srcsAfter[0].ID
		if ires.MovedManga != 1 {
			t.Fatalf("MovedManga = %d, want 1", ires.MovedManga)
		}
		if ires.SourceRemaps[oldSrc] != newSrc {
			t.Fatalf("SourceRemaps = %v, want %d->%d", ires.SourceRemaps, oldSrc, newSrc)
		}
		if !slices.Equal(ires.AffectedDownloads, []model.ChapterID{ch}) {
			t.Fatalf("AffectedDownloads = %v, want [%d]", ires.AffectedDownloads, ch)
		}
	})

	t.Run("merge-manga remap reports merged chapter download and resets to queued", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		if _, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-merge", Version: "1.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-old", Name: "Old", Lang: "en", MihonIDs: []int64{9101}},
			{Key: "src-new", Name: "New", Lang: "en", MihonIDs: []int64{9102}},
		}); err != nil {
			t.Fatal(err)
		}
		srcs, err := db.Sources(ctx)
		if err != nil || len(srcs) != 2 {
			t.Fatalf("sources = %+v, %v", srcs, err)
		}
		var oldSrc, newSrc model.SourceID
		for _, s := range srcs {
			switch s.Key {
			case "src-old":
				oldSrc = s.ID
			case "src-new":
				newSrc = s.ID
			}
		}

		oldMs, err := db.AddBrowsedManga(ctx, oldSrc, []model.MangaInfo{{URL: "manga/same", Title: "Same"}})
		if err != nil {
			t.Fatal(err)
		}
		newMs, err := db.AddBrowsedManga(ctx, newSrc, []model.MangaInfo{{URL: "manga/same", Title: "Same"}})
		if err != nil {
			t.Fatal(err)
		}
		mOld, mNew := oldMs[0].ID, newMs[0].ID
		oldSync, err := db.SyncChapters(ctx, mOld, []model.ChapterInfo{{URL: "ch/1", Name: "Ch 1", Number: 1}})
		if err != nil {
			t.Fatal(err)
		}
		newSync, err := db.SyncChapters(ctx, mNew, []model.ChapterInfo{{URL: "ch/1", Name: "Ch 1", Number: 1}})
		if err != nil {
			t.Fatal(err)
		}
		oldCh, newCh := oldSync.IDs[0], newSync.IDs[0]
		if _, err := db.EnqueueDownloads(ctx, []model.ChapterID{oldCh}); err != nil {
			t.Fatal(err)
		}
		if ok, err := db.StartDownload(ctx, oldCh); !ok || err != nil {
			t.Fatalf("StartDownload = %v, %v", ok, err)
		}

		// Drop src-old and have src-new claim both MihonIDs, merging mOld into mNew.
		ires, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-merge", Version: "2.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-new", Name: "New", Lang: "en", MihonIDs: []int64{9101, 9102}},
		})
		if err != nil {
			t.Fatalf("InstallPlugin v2: %v", err)
		}
		if ires.MergedManga != 1 {
			t.Fatalf("MergedManga = %d, want 1", ires.MergedManga)
		}
		if ires.SourceRemaps[oldSrc] != newSrc {
			t.Fatalf("SourceRemaps = %v, want %d->%d", ires.SourceRemaps, oldSrc, newSrc)
		}
		if !slices.Equal(ires.AffectedDownloads, []model.ChapterID{oldCh}) {
			t.Fatalf("AffectedDownloads = %v, want [%d]", ires.AffectedDownloads, oldCh)
		}
		d, err := db.Download(ctx, newCh)
		if err != nil || d.State != DownloadQueued || d.Tries != 0 {
			t.Fatalf("merged download on newCh = %+v, %v; want queued with tries=0", d, err)
		}
	})

	t.Run("rolled back install returns empty result", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		if _, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-a", Version: "1.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-a1", Name: "A1", Lang: "en", MihonIDs: []int64{9201}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-b", Version: "1.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-b1", Name: "B1", Lang: "en", MihonIDs: []int64{9202}},
		}); err != nil {
			t.Fatal(err)
		}

		// Try to remap src-a1 (9201) AND claim 9202 owned by p-b -> conflict rolls back.
		ires, err := db.InstallPlugin(ctx, PluginRecord{ID: "p-a", Version: "2.0.0", Manifest: []byte("{}")}, []PluginSource{
			{Key: "src-a2", Name: "A2", Lang: "en", MihonIDs: []int64{9201, 9202}},
		})
		if !errors.Is(err, model.ErrConflict) {
			t.Fatalf("InstallPlugin err = %v, want ErrConflict", err)
		}
		if len(ires.AffectedDownloads) != 0 || len(ires.SourceRemaps) != 0 {
			t.Fatalf("rolled back InstallResult = %+v, want empty AffectedDownloads and SourceRemaps", ires)
		}
	})
}
