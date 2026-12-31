package sources_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

const marker = ".shiki-downloads"

// newVolumeEnv has one finished download. unmount moves the volume's files
// (the marker and finished downloads) aside, leaving the downloads directory
// bare as an unmounted mount point without renaming a directory that may hold
// an open temp file on Windows, and mount puts them back.
func newVolumeEnv(t *testing.T) (e *imageEnv, d store.Download, unmount, mount func()) {
	t.Helper()
	e = newImageEnv(t, 2, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	d = e.waitState(t, store.DownloadDone)
	volume := e.cfg.Downloads + "-volume"
	if err := os.Mkdir(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	moveEntries := func(from, to string, skipTemp bool) {
		t.Helper()
		entries, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if skipTemp && strings.HasPrefix(name, ".tmp-") {
				continue
			}
			if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return e, d,
		func() { t.Helper(); moveEntries(e.cfg.Downloads, volume, true) },
		func() { t.Helper(); moveEntries(volume, e.cfg.Downloads, false) }
}

func (e *imageEnv) wantHeld(t *testing.T, d store.Download) {
	t.Helper()
	if !e.m.DownloadsMissing() {
		t.Fatal("downloads are not held")
	}
	if got := e.download(t); got.State != store.DownloadDone || got.File != d.File {
		t.Fatalf("record = %+v, want it kept", got)
	}
}

func (e *imageEnv) secondChapter(t *testing.T) model.ChapterID {
	t.Helper()
	e.site.chapters.Store(2)
	if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
		t.Fatal(err)
	}
	chs, err := e.db.Chapters(e.ctx, e.manga)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chs {
		if c.ID != e.chapter {
			return c.ID
		}
	}
	t.Fatal("no second chapter")
	return 0
}

// TestUnmountedDownloadsAreKept: starting without the volume downloads are
// on must not forget them, or the next start with it deletes their files.
func TestUnmountedDownloadsAreKept(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	second := e.secondChapter(t)
	e.m.Close()
	unmount()
	for range 2 { // held across restarts too
		e.restart(t)
		e.wantHeld(t, d)
	}
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.ResumeDownloads(); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("resume without the files: %v", err)
	}
	if _, err := e.m.VerifyDownloads(e.ctx, func(int, int) {}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("verify without the files: %v", err)
	}
	e.wantHeld(t, d)
	e.m.Close()
	if q, err := e.db.Download(e.ctx, second); err != nil || q.State != store.DownloadQueued {
		t.Fatalf("queued download = %+v, %v", q, err)
	}
	if entries, err := os.ReadDir(e.cfg.Downloads); err != nil || len(entries) != 0 {
		t.Fatalf("wrote under the mount point: %v, %v", entries, err)
	}

	mount()
	e.restart(t)
	if e.m.DownloadsMissing() {
		t.Fatal("still held with the files back")
	}
	if got := e.download(t); got.File != d.File || !slices.Contains(e.files(t), d.File) {
		t.Fatalf("download = %+v, files = %v", got, e.files(t))
	}
	waitFor(t, "the queued download", func() bool {
		q, err := e.db.Download(e.ctx, second)
		return err == nil && q.State == store.DownloadDone
	})
}

// TestStaleMarkerDoesNotClaimAMountPoint: moving downloads to a volume can
// leave a copy of the marker under its mount point.
func TestStaleMarkerDoesNotClaimAMountPoint(t *testing.T) {
	t.Parallel()
	e, d, unmount, _ := newVolumeEnv(t)
	b, err := os.ReadFile(filepath.Join(e.cfg.Downloads, marker))
	if err != nil {
		t.Fatal(err)
	}
	e.restart(t) // once from the volume
	e.m.Close()
	unmount()
	if err := os.WriteFile(filepath.Join(e.cfg.Downloads, marker), b, 0o600); err != nil {
		t.Fatal(err)
	}
	e.restart(t)
	e.wantHeld(t, d)
}

// TestDownloadsFromBeforeTheMarker: an upgrade finds no marker.
func TestDownloadsFromBeforeTheMarker(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	e.m.Close()
	if err := os.Remove(filepath.Join(e.cfg.Downloads, marker)); err != nil {
		t.Fatal(err)
	}
	if err := e.db.DeleteTaskRun(e.ctx, "downloads.claim"); err != nil {
		t.Fatal(err)
	}
	unmount()
	e.restart(t)
	e.wantHeld(t, d)
	e.m.Close()
	mount()
	e.restart(t)
	if e.m.DownloadsMissing() || e.download(t).File != d.File {
		t.Fatal("download not taken over")
	}
}

// TestVolumeLostWhileRunning: the volume can go away under a running server,
// which must neither download into the mount point nor take files for lost.
func TestVolumeLostWhileRunning(t *testing.T) {
	t.Parallel()
	for _, verify := range []bool{false, true} {
		e, d, unmount, mount := newVolumeEnv(t)
		changed := make(chan struct{}, 8)
		e.m.OnDownloaderChange(func() { changed <- struct{}{} })
		second := e.secondChapter(t)
		unmount()
		if verify {
			if _, err := e.m.VerifyDownloads(e.ctx, func(int, int) {}); !errors.Is(err, model.ErrConflict) {
				t.Fatalf("verify: %v", err)
			}
		}
		if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the hold", e.m.DownloadsMissing)
		<-changed
		e.wantHeld(t, d)
		if f := e.files(t); len(f) != 0 {
			t.Fatalf("wrote under the mount point: %v", f)
		}
		mount()
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the queued download", func() bool {
			q, err := e.db.Download(e.ctx, second)
			return err == nil && q.State == store.DownloadDone
		})
		if e.download(t).File != d.File {
			t.Fatal("finished download changed")
		}
	}
}

func TestForgetMissingDownloads(t *testing.T) {
	t.Parallel()
	e, _, unmount, _ := newVolumeEnv(t)
	// Without a hold there is nothing to confirm, even with the files gone.
	unmount()
	if n, manga, err := e.m.ForgetMissingDownloads(e.ctx); n != 0 || manga != nil || err != nil {
		t.Fatalf("without a hold: %d, %v, %v", n, manga, err)
	}
	e.restart(t)
	n, manga, err := e.m.ForgetMissingDownloads(e.ctx)
	if n != 1 || !slices.Equal(manga, []model.MangaID{e.manga}) || err != nil {
		t.Fatalf("forgot %d, %v, %v", n, manga, err)
	}
	if e.m.DownloadsMissing() {
		t.Fatal("still held")
	}
	if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("record after forgetting: %v", err)
	}
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadDone)
}

func seedMergedOrphan(t *testing.T, e *imageEnv, orphanFile string, orphanSize int64) (keepChapter model.ChapterID, keepFile string) {
	t.Helper()
	// The fixture drives queued rows to completion itself. The real
	// dispatcher can still wake from the initial download and claim one
	// between EnqueueDownloads and StartDownload. Each test restarts the
	// manager before checking recovery, which also resets this pause.
	if err := e.m.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	manga, err := e.db.Manga(e.ctx, e.manga)
	if err != nil {
		t.Fatal(err)
	}
	items, err := e.db.AddBrowsedManga(e.ctx, manga.SourceID, []model.MangaInfo{{
		URL:   "/synthetic-orphan-" + orphanFile,
		Title: "Synthetic Orphan " + orphanFile,
	}})
	if err != nil {
		t.Fatal(err)
	}
	old := model.ChapterInfo{URL: "/orphan-old-" + orphanFile, Name: "Chapter 1", Number: 1}
	keep := model.ChapterInfo{URL: "/orphan-keep-" + orphanFile, Name: "Chapter 1", Number: 1}
	res, err := e.db.SyncChapters(e.ctx, items[0].ID, []model.ChapterInfo{old, keep})
	if err != nil || len(res.IDs) != 2 {
		t.Fatalf("sync chapters: %+v, %v", res, err)
	}
	if _, err := e.db.EnqueueDownloads(e.ctx, res.IDs); err != nil {
		t.Fatal(err)
	}
	keepFile = "keep-" + orphanFile
	files := []struct {
		id   model.ChapterID
		name string
		size int64
	}{
		{res.IDs[0], orphanFile, orphanSize},
		{res.IDs[1], keepFile, 64},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(e.cfg.Downloads, f.name), make([]byte, f.size), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := e.db.StartDownload(e.ctx, f.id); !ok || err != nil {
			t.Fatalf("start %s: %v, %v", f.name, ok, err)
		}
		if ok, err := e.db.FinishDownload(e.ctx, f.id, f.name, 1, f.size); !ok || err != nil {
			t.Fatalf("finish %s: %v, %v", f.name, ok, err)
		}
	}
	if res, err := e.db.SyncChapters(e.ctx, items[0].ID, []model.ChapterInfo{keep}); err != nil || res.Transferred != 1 {
		t.Fatalf("merge chapters: %+v, %v", res, err)
	}
	return res.IDs[1], keepFile
}

// TestForgetMissingDownloadsClearsOrphanQuota verifies that forgetting missing
// downloads also clears missing download_orphan ledger rows so quota is
// reclaimed and newly queued chapters are dispatched.
func TestForgetMissingDownloadsClearsOrphanQuota(t *testing.T) {
	t.Parallel()
	const orphanSize = 1024
	e, _, unmount, _ := newVolumeEnv(t)
	second := e.secondChapter(t)
	seedMergedOrphan(t, e, "merged-orphan.cbz", orphanSize)

	orphans, err := e.db.DownloadOrphans(e.ctx)
	if err != nil || orphans["merged-orphan.cbz"] != orphanSize {
		t.Fatalf("orphans before unmount = %v, %v", orphans, err)
	}

	e.m.SetDownloadsMax(orphanSize)
	waitFor(t, "downloads full before unmount", e.m.DownloadsFull)

	e.m.Close()
	unmount()
	e.restart(t)
	e.m.SetDownloadsMax(orphanSize)
	waitFor(t, "downloads missing hold", e.m.DownloadsMissing)
	waitFor(t, "downloads full while held", e.m.DownloadsFull)

	n, _, err := e.m.ForgetMissingDownloads(e.ctx)
	if err != nil || n != 2 {
		t.Fatalf("ForgetMissingDownloads = %d, %v; want 2, nil", n, err)
	}
	if e.m.DownloadsMissing() {
		t.Fatal("still held after ForgetMissingDownloads")
	}
	orphansAfter, err := e.db.DownloadOrphans(e.ctx)
	if err != nil || len(orphansAfter) != 0 {
		t.Fatalf("orphans after forget = %v, %v; want empty", orphansAfter, err)
	}
	used, err := e.db.DownloadedBytes(e.ctx)
	if err != nil || used != 0 {
		t.Fatalf("DownloadedBytes after forget = %d, %v; want 0", used, err)
	}
	waitFor(t, "downloads no longer full", func() bool { return !e.m.DownloadsFull() })

	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second chapter downloaded", func() bool {
		q, err := e.db.Download(e.ctx, second)
		return err == nil && q.State == store.DownloadDone
	})
}

// TestForgetMissingDownloadsKeepsMountedOrphans verifies that if the volume is
// remounted before ForgetMissingDownloads, present orphan files and their
// ledger rows are preserved without deleting any disk file, while already
// absent orphan ledger rows are cleared.
func TestForgetMissingDownloadsKeepsMountedOrphans(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	seedMergedOrphan(t, e, "present-orphan.cbz", 512)
	seedMergedOrphan(t, e, "absent-orphan.cbz", 256)
	// Remove absent-orphan.cbz from the volume before unmount so it is still
	// missing after remount.
	if err := os.Remove(filepath.Join(e.cfg.Downloads, "absent-orphan.cbz")); err != nil {
		t.Fatal(err)
	}

	e.m.Close()
	unmount()
	e.restart(t)
	e.wantHeld(t, d)

	mount()
	n, _, err := e.m.ForgetMissingDownloads(e.ctx)
	if err != nil || n != 0 {
		t.Fatalf("ForgetMissingDownloads = %d, %v; want 0, nil", n, err)
	}
	if e.m.DownloadsMissing() {
		t.Fatal("still held after remounted ForgetMissingDownloads")
	}
	orphans, err := e.db.DownloadOrphans(e.ctx)
	if err != nil || len(orphans) != 1 || orphans["present-orphan.cbz"] != 512 {
		t.Fatalf("orphans = %v, %v; want only present-orphan.cbz", orphans, err)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.Downloads, "present-orphan.cbz")); err != nil {
		t.Fatalf("present-orphan.cbz was removed from disk: %v", err)
	}
}

// TestForgetMissingDownloadsRecheckClearsStaleOrphans verifies that
// ResumeDownloads (recheckDownloadsDir) clears stale orphan ledger rows whose
// files are absent on the remounted volume while keeping present orphan files.
func TestForgetMissingDownloadsRecheckClearsStaleOrphans(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	seedMergedOrphan(t, e, "stale-orphan.cbz", 1024)
	seedMergedOrphan(t, e, "live-orphan.cbz", 128)
	if err := os.Remove(filepath.Join(e.cfg.Downloads, "stale-orphan.cbz")); err != nil {
		t.Fatal(err)
	}

	// Cap just below stale+live+done, but above live+done so clearing the stale
	// orphan drops usage below the cap.
	usedBefore, err := e.db.DownloadedBytes(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	limit := usedBefore - 512

	e.m.Close()
	unmount()
	e.restart(t)
	e.m.SetDownloadsMax(limit)
	e.wantHeld(t, d)
	waitFor(t, "full while stale orphan counted", e.m.DownloadsFull)

	mount()
	if err := e.m.ResumeDownloads(); err != nil {
		t.Fatalf("ResumeDownloads: %v", err)
	}
	if e.m.DownloadsMissing() {
		t.Fatal("still held after ResumeDownloads")
	}
	orphans, err := e.db.DownloadOrphans(e.ctx)
	if err != nil || len(orphans) != 1 || orphans["live-orphan.cbz"] != 128 {
		t.Fatalf("orphans after recheck = %v, %v; want only live-orphan.cbz", orphans, err)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.Downloads, "live-orphan.cbz")); err != nil {
		t.Fatalf("live-orphan.cbz removed from disk: %v", err)
	}
	usedAfter, err := e.db.DownloadedBytes(e.ctx)
	if err != nil || usedAfter != usedBefore-1024 {
		t.Fatalf("DownloadedBytes = %d, %v; want %d", usedAfter, err, usedBefore-1024)
	}
	waitFor(t, "downloads no longer full after recheck", func() bool { return !e.m.DownloadsFull() })
}

// TestForgetMissingDownloadsRecheckKeepsOrphansWithoutVolumeProof verifies
// that when all finished download rows are deleted during a missing-volume
// hold, ResumeDownloads does not clear download_orphan ledger rows while the
// volume is still unmounted, but still clears stale orphan rows once the real
// volume (proved by its current marker) is mounted back.
func TestForgetMissingDownloadsRecheckKeepsOrphansWithoutVolumeProof(t *testing.T) {
	t.Parallel()
	t.Run("unmounted", func(t *testing.T) {
		t.Parallel()
		const orphanSize = 512
		e, d, unmount, _ := newVolumeEnv(t)
		keepChapter, _ := seedMergedOrphan(t, e, "unmounted-orphan.cbz", orphanSize)

		e.m.Close()
		unmount()
		e.restart(t)
		e.wantHeld(t, d)

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter, keepChapter}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}
		if done, err := e.db.Downloads(e.ctx, store.DownloadDone); err != nil || len(done) != 0 {
			t.Fatalf("done downloads after delete = %v, %v; want empty", done, err)
		}

		// Volume is still unmounted: ResumeDownloads keeps its existing unhold
		// semantics when no done rows remain, but must not drop orphan ledger rows.
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		if e.m.DownloadsMissing() {
			t.Fatal("still held after ResumeDownloads with no done downloads")
		}
		orphans, err := e.db.DownloadOrphans(e.ctx)
		if err != nil || len(orphans) != 1 || orphans["unmounted-orphan.cbz"] != orphanSize {
			t.Fatalf("orphans after unmounted recheck = %v, %v; want unmounted-orphan.cbz=%d preserved", orphans, err, orphanSize)
		}
		used, err := e.db.DownloadedBytes(e.ctx)
		if err != nil || used != orphanSize {
			t.Fatalf("DownloadedBytes = %d, %v; want %d", used, err, orphanSize)
		}
	})

	t.Run("remounted_with_marker", func(t *testing.T) {
		t.Parallel()
		e, d, unmount, mount := newVolumeEnv(t)
		keepStale, _ := seedMergedOrphan(t, e, "stale-orphan.cbz", 1024)
		keepLive, _ := seedMergedOrphan(t, e, "live-orphan.cbz", 128)
		if err := os.Remove(filepath.Join(e.cfg.Downloads, "stale-orphan.cbz")); err != nil {
			t.Fatal(err)
		}

		e.m.Close()
		unmount()
		e.restart(t)
		e.wantHeld(t, d)

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter, keepStale, keepLive}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}

		mount()
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		if e.m.DownloadsMissing() {
			t.Fatal("still held after remounted ResumeDownloads")
		}
		orphans, err := e.db.DownloadOrphans(e.ctx)
		if err != nil || len(orphans) != 1 || orphans["live-orphan.cbz"] != 128 {
			t.Fatalf("orphans after remounted recheck = %v, %v; want only live-orphan.cbz=128", orphans, err)
		}
		if _, err := os.Stat(filepath.Join(e.cfg.Downloads, "live-orphan.cbz")); err != nil {
			t.Fatalf("live-orphan.cbz removed from disk: %v", err)
		}
		used, err := e.db.DownloadedBytes(e.ctx)
		if err != nil || used != 128 {
			t.Fatalf("DownloadedBytes = %d, %v; want 128", used, err)
		}
	})
}

// TestForgetMissingDownloadsPreservesOrphanOnStatError verifies that a
// non-ErrNotExist stat error preserves orphan ledger rows in both
// ForgetMissingDownloads and recheckDownloadsDir (ResumeDownloads).
func TestForgetMissingDownloadsPreservesOrphanOnStatError(t *testing.T) {
	t.Parallel()
	t.Run("forget", func(t *testing.T) {
		t.Parallel()
		e, _, unmount, _ := newVolumeEnv(t)
		seedMergedOrphan(t, e, "unreadable-orphan.cbz", 512)
		seedMergedOrphan(t, e, "gone-orphan.cbz", 256)

		e.m.Close()
		unmount()
		e.restart(t)
		waitFor(t, "downloads missing hold", e.m.DownloadsMissing)

		sources.SetDownloadStat(e.m, func(path string) (fs.FileInfo, error) {
			if filepath.Base(path) == "unreadable-orphan.cbz" {
				return nil, fs.ErrPermission
			}
			return os.Stat(path)
		})

		if _, _, err := e.m.ForgetMissingDownloads(e.ctx); err != nil {
			t.Fatal(err)
		}
		orphans, err := e.db.DownloadOrphans(e.ctx)
		if err != nil || len(orphans) != 1 || orphans["unreadable-orphan.cbz"] != 512 {
			t.Fatalf("orphans = %v, %v; want unreadable-orphan.cbz preserved", orphans, err)
		}
	})

	t.Run("recheck", func(t *testing.T) {
		t.Parallel()
		e, d, unmount, mount := newVolumeEnv(t)
		seedMergedOrphan(t, e, "unreadable-orphan.cbz", 512)
		seedMergedOrphan(t, e, "gone-orphan.cbz", 256)
		if err := os.Remove(filepath.Join(e.cfg.Downloads, "gone-orphan.cbz")); err != nil {
			t.Fatal(err)
		}

		e.m.Close()
		unmount()
		e.restart(t)
		e.wantHeld(t, d)

		mount()
		sources.SetDownloadStat(e.m, func(path string) (fs.FileInfo, error) {
			if filepath.Base(path) == "unreadable-orphan.cbz" {
				return nil, fs.ErrPermission
			}
			return os.Stat(path)
		})

		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		orphans, err := e.db.DownloadOrphans(e.ctx)
		if err != nil || len(orphans) != 1 || orphans["unreadable-orphan.cbz"] != 512 {
			t.Fatalf("orphans = %v, %v; want unreadable-orphan.cbz preserved", orphans, err)
		}
	})
}

// TestForgetMissingDownloadsCancelledCtxKeepsState verifies that cancelling
// the request context before transaction commit leaves downloads, orphans, and
// the missing hold intact.
func TestForgetMissingDownloadsCancelledCtxKeepsState(t *testing.T) {
	t.Parallel()
	e, d, unmount, _ := newVolumeEnv(t)
	seedMergedOrphan(t, e, "cancelled-orphan.cbz", 512)

	e.m.Close()
	unmount()
	e.restart(t)
	e.wantHeld(t, d)

	cancelled, cancel := context.WithCancel(e.ctx)
	cancel()
	if n, manga, err := e.m.ForgetMissingDownloads(cancelled); err == nil || n != 0 || manga != nil {
		t.Fatalf("cancelled ForgetMissingDownloads = %d, %v, %v; want 0, nil, error", n, manga, err)
	}
	e.wantHeld(t, d)
	orphans, err := e.db.DownloadOrphans(e.ctx)
	if err != nil || orphans["cancelled-orphan.cbz"] != 512 {
		t.Fatalf("orphans after cancelled forget = %v, %v; want preserved", orphans, err)
	}
}

// TestForgetMissingDownloadsConcurrentWithEnqueue exercises concurrent
// ForgetMissingDownloads and EnqueueDownloads under -race.
func TestForgetMissingDownloadsConcurrentWithEnqueue(t *testing.T) {
	t.Parallel()
	const orphanSize = 1024
	e, _, unmount, _ := newVolumeEnv(t)
	second := e.secondChapter(t)
	seedMergedOrphan(t, e, "race-orphan.cbz", orphanSize)

	e.m.Close()
	unmount()
	e.restart(t)
	e.m.SetDownloadsMax(orphanSize)
	waitFor(t, "downloads missing hold", e.m.DownloadsMissing)

	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := e.m.ForgetMissingDownloads(e.ctx); err != nil {
				errCh <- err
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if e.m.DownloadsMissing() {
		t.Fatal("still held after concurrent ForgetMissingDownloads")
	}
	if orphans, err := e.db.DownloadOrphans(e.ctx); err != nil || len(orphans) != 0 {
		t.Fatalf("orphans after concurrent forget = %v, %v; want empty", orphans, err)
	}
	waitFor(t, "downloads no longer full", func() bool { return !e.m.DownloadsFull() })
	waitFor(t, "second chapter downloaded", func() bool {
		q, err := e.db.Download(e.ctx, second)
		return err == nil && q.State == store.DownloadDone
	})
}

// TestForgetKeepsFilesThatCameBack: files mounted between the hold and the
// confirmation are not gone.
func TestForgetKeepsFilesThatCameBack(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	e.m.Close()
	unmount()
	e.restart(t)
	e.wantHeld(t, d)
	mount()
	if n, _, err := e.m.ForgetMissingDownloads(e.ctx); n != 0 || err != nil {
		t.Fatalf("forgot %d, %v", n, err)
	}
	if e.m.DownloadsMissing() || e.download(t).File != d.File || !slices.Contains(e.files(t), d.File) {
		t.Fatal("the download that came back is not kept")
	}
}

// TestVolumeLostAbortsInFlightDownloadOnHold: entering a missing-volume hold
// must cancel in-flight downloads, leave the bare mount point untouched, and
// requeue them without incrementing tries.
func TestVolumeLostAbortsInFlightDownloadOnHold(t *testing.T) {
	t.Parallel()
	e, d, unmount, mount := newVolumeEnv(t)
	changed := make(chan struct{}, 8)
	e.m.OnDownloaderChange(func() { changed <- struct{}{} })
	second := e.secondChapter(t)

	e.site.gated.Store(true)
	gateClosed := false
	closeGate := func() {
		if !gateClosed {
			gateClosed = true
			e.site.gated.Store(false)
			close(e.site.gate)
		}
	}
	t.Cleanup(closeGate)

	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "in-flight image fetch", func() bool { return e.site.inImage.Load() > 0 })

	unmount()
	if _, err := e.m.VerifyDownloads(e.ctx, func(int, int) {}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("verify: %v", err)
	}
	waitFor(t, "the hold", e.m.DownloadsMissing)
	<-changed
	waitFor(t, "in-flight request cancelled", func() bool { return e.site.dropped.Load() > 0 })
	waitFor(t, "second chapter requeued", func() bool {
		q, err := e.db.Download(e.ctx, second)
		return err == nil && q.State == store.DownloadQueued
	})
	closeGate()

	if q, err := e.db.Download(e.ctx, second); err != nil || q.State != store.DownloadQueued || q.Tries != 0 {
		t.Fatalf("second download = %+v, %v; want queued with tries=0", q, err)
	}
	if entries, err := os.ReadDir(e.cfg.Downloads); err != nil || len(entries) != 0 {
		t.Fatalf("wrote under the mount point: %v, %v", entries, err)
	}
	if err := e.m.ResumeDownloads(); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("resume without the files: %v", err)
	}
	e.wantHeld(t, d)

	mount()
	if err := e.m.ResumeDownloads(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the queued download", func() bool {
		q, err := e.db.Download(e.ctx, second)
		return err == nil && q.State == store.DownloadDone
	})
	if got := e.download(t); got.File != d.File || !slices.Contains(e.files(t), d.File) {
		t.Fatalf("finished download = %+v, files = %v", got, e.files(t))
	}
}

// TestVolumeLostMidDownloadBlocksWriteAndCommit: unmounting the volume while a
// download is in flight (with no prior hold) must trigger the hold and block
// both temp-file creation and final commit to the bare mount point.
func TestVolumeLostMidDownloadBlocksWriteAndCommit(t *testing.T) {
	t.Parallel()
	for _, beforeTemp := range []bool{true, false} {
		name := "commit"
		if beforeTemp {
			name = "createTemp"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, d, unmount, mount := newVolumeEnv(t)
			changed := make(chan struct{}, 8)
			e.m.OnDownloaderChange(func() { changed <- struct{}{} })
			second := e.secondChapter(t)

			var createCalls atomic.Int32
			if beforeTemp {
				sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
					createCalls.Add(1)
					return os.CreateTemp(dir, pattern)
				})
				e.site.chapEntered = make(chan struct{})
				e.site.chapRelease = make(chan struct{})
				e.site.gateChapter.Store(true)
			} else {
				e.site.gated.Store(true)
			}

			if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{second}); err != nil {
				t.Fatal(err)
			}
			if beforeTemp {
				<-e.site.chapEntered
			} else {
				waitFor(t, "in-flight image fetch", func() bool { return e.site.inImage.Load() > 0 })
			}

			unmount()
			if beforeTemp {
				close(e.site.chapRelease)
			} else {
				e.site.gated.Store(false)
				close(e.site.gate)
			}

			waitFor(t, "the hold", e.m.DownloadsMissing)
			<-changed
			waitFor(t, "second chapter requeued", func() bool {
				q, err := e.db.Download(e.ctx, second)
				return err == nil && q.State == store.DownloadQueued
			})

			if beforeTemp && createCalls.Load() != 0 {
				t.Fatalf("createTemp called %d times after volume loss, want 0", createCalls.Load())
			}
			if q, err := e.db.Download(e.ctx, second); err != nil || q.State != store.DownloadQueued || q.Tries != 0 {
				t.Fatalf("second download = %+v, %v; want queued with tries=0", q, err)
			}
			if entries, err := os.ReadDir(e.cfg.Downloads); err != nil || len(entries) != 0 {
				t.Fatalf("wrote under the mount point: %v, %v", entries, err)
			}
			if err := e.m.ResumeDownloads(); !errors.Is(err, model.ErrConflict) {
				t.Fatalf("resume without the files: %v", err)
			}
			e.wantHeld(t, d)

			e.restart(t)
			e.wantHeld(t, d)
			if entries, err := os.ReadDir(e.cfg.Downloads); err != nil || len(entries) != 0 {
				t.Fatalf("wrote under the mount point after restart: %v, %v", entries, err)
			}

			e.m.Close()
			mount()
			e.restart(t)
			if e.m.DownloadsMissing() {
				t.Fatal("still held with the files back")
			}
			if got := e.download(t); got.File != d.File || !slices.Contains(e.files(t), d.File) {
				t.Fatalf("download = %+v, files = %v", got, e.files(t))
			}
			waitFor(t, "the queued download", func() bool {
				q, err := e.db.Download(e.ctx, second)
				return err == nil && q.State == store.DownloadDone
			})
		})
	}
}
