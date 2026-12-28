package sources_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
