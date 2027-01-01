package sources_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// restart closes the manager and opens a new one on the same data, as a
// restart of Shiki would.
func (e *imageEnv) restart(t *testing.T) {
	t.Helper()
	e.m.Close()
	m, err := sources.New(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	e.m = m
}

func (e *imageEnv) download(t *testing.T) store.Download {
	t.Helper()
	d, err := e.db.Download(e.ctx, e.chapter)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (e *imageEnv) waitState(t *testing.T, want store.DownloadState) store.Download {
	t.Helper()
	var d store.Download
	waitFor(t, "download "+string(want), func() bool {
		var err error
		d, err = e.db.Download(e.ctx, e.chapter)
		return err == nil && d.State == want
	})
	return d
}

func (e *imageEnv) files(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(e.cfg.Downloads)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range entries {
		if f.Name() != ".shiki-downloads" { // marks the directory, not a download
			out = append(out, f.Name())
		}
	}
	return out
}

type reports struct {
	mu  sync.Mutex
	all []sources.DownloadProgress
}

func (r *reports) add(p sources.DownloadProgress) {
	r.mu.Lock()
	r.all = append(r.all, p)
	r.mu.Unlock()
}

func (r *reports) states(id model.ChapterID) []store.DownloadState {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []store.DownloadState
	for _, p := range r.all {
		if p.ChapterID == id && (len(out) == 0 || out[len(out)-1] != p.State) {
			out = append(out, p.State)
		}
	}
	return out
}

// TestDownloadedChapterNeedsNoPlugin: a finished download is read from its
// file, with the plugin gone and nothing asked of the site.
func TestDownloadedChapterNeedsNoPlugin(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	var rep reports
	e.m.OnDownload(rep.add)
	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	d := e.waitState(t, store.DownloadDone)
	if d.Pages != 3 || d.Size == 0 || !strings.HasPrefix(d.File, fmt.Sprint(e.chapter)+"-") {
		t.Fatalf("download = %+v", d)
	}
	// The report of the finished download follows the row's commit.
	want := []store.DownloadState{store.DownloadDownloading, store.DownloadDone}
	waitFor(t, "the done report", func() bool { return slices.Equal(rep.states(e.chapter), want) })
	if e.cache.Size() != 0 {
		t.Fatal("the download filled the reader cache")
	}
	zr, err := zip.OpenReader(filepath.Join(e.cfg.Downloads, d.File))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("%s is compressed", f.Name)
		}
	}
	zr.Close()
	if c, _ := e.db.Chapter(e.ctx, e.chapter); !c.Downloaded {
		t.Fatal("chapter not marked downloaded")
	}
	if q, _ := e.m.Queue(e.ctx); len(q) != 0 {
		t.Fatalf("queue = %+v", q)
	}

	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	before := e.site.hit("p0.png")
	if n, err := e.m.PageCount(e.ctx, e.chapter); err != nil || n != 3 {
		t.Fatalf("page count = %d, %v", n, err)
	}
	for i := range 3 {
		body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, i))
		if body != string(png(fmt.Sprintf("p%d.png", i))) || ct != "image/png" {
			t.Fatalf("page %d = %q %s", i, body, ct)
		}
	}
	if _, err := e.m.PageImage(e.ctx, e.chapter, 3); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("page past the end: %v", err)
	}
	if e.site.hit("p0.png") != before {
		t.Fatal("a downloaded page was fetched")
	}

	if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
		t.Fatal(err)
	}
	if e.download(t).State != store.DownloadDone {
		t.Fatal("cancel removed a finished download")
	}
	if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, true); err != nil {
		t.Fatal(err)
	}
	if f := e.files(t); len(f) != 0 {
		t.Fatalf("left after delete: %v", f)
	}
}

func TestDownloadedPageKeepsTypeWithoutKnownExtension(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	ct := "image/x-fictional-format"
	e.site.imageType.Store(&ct)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadDone)
	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	body, got := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 0))
	if body != "\xff\x00B" || got != ct {
		t.Fatalf("downloaded page = %q (%s)", body, got)
	}
}

// TestDownloadedPageETagFollowsBytes: a downloaded page's ETag, taken
// from the sum its archive records, is that of the bytes served. A page
// downloaded again with other bytes, or an archive whose entry another
// tool rewrote, carrying the recorded sum over or not, gets a new one.
func TestDownloadedPageETagFollowsBytes(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	etag := func() string {
		t.Helper()
		im, err := e.m.PageImage(e.ctx, e.chapter, 0)
		readImageOK(t, im, err) // checks the ETag against the bytes
		return im.ETag
	}
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	d := e.waitState(t, store.DownloadDone)
	first := etag()

	file := filepath.Join(e.cfg.Downloads, d.File)
	rewrite := func(keepExtra bool, page []byte) {
		t.Helper()
		zr, err := zip.OpenReader(file)
		if err != nil {
			t.Fatal(err)
		}
		fh := zr.File[0].FileHeader
		zr.Close()
		if len(fh.Extra) == 0 {
			t.Fatal("the archive records no sum")
		}
		if !keepExtra {
			fh.Extra = nil
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateHeader(&fh)
		if err == nil {
			_, err = w.Write(page)
		}
		if err == nil {
			err = zw.Close()
		}
		if err == nil {
			err = os.WriteFile(file, buf.Bytes(), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	rewrite(true, png("other with the old sum"))
	if got := etag(); got == first {
		t.Fatal("a rewritten page kept its ETag")
	}
	rewrite(false, png("other without a sum"))
	if got := etag(); got == first {
		t.Fatal("a rewritten page kept its ETag")
	}

	if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, true); err != nil {
		t.Fatal(err)
	}
	e.site.pageSize = 100
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadDone)
	if got := etag(); got == first {
		t.Fatal("a page downloaded again with other bytes kept its ETag")
	}
}

// flipFirstPage damages the bytes of the first page of an archive.
func flipFirstPage(t *testing.T, data []byte) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	start, err := zr.File[0].DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	for i := range zr.File[0].UncompressedSize64 {
		data[start+int64(i)] ^= 0xff
	}
}

// TestDamagedDownloadReadsFromSource: a download whose file cannot be
// read serves its pages from the source, and the file and its download
// are left as they are.
func TestDamagedDownloadReadsFromSource(t *testing.T) {
	t.Parallel()
	damages := map[string]func([]byte) []byte{
		"garbage":   func([]byte) []byte { return []byte("not a zip archive") },
		"truncated": func(b []byte) []byte { return b[:len(b)/2] },
		"bad entry": func(b []byte) []byte {
			b = slices.Clone(b)
			flipFirstPage(t, b)
			return b
		},
	}
	for name, damage := range damages {
		e := newImageEnv(t, 3, true)
		if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatal(err)
		}
		d := e.waitState(t, store.DownloadDone)
		task := store.DownloadTask{Chapter: e.chapter, TaskID: d.TaskID}
		n, snapshot, err := e.m.CompletedDownloadPages(e.ctx, task)
		if err != nil || n != 3 {
			t.Fatalf("download pages = %d, %v", n, err)
		}
		file := filepath.Join(e.cfg.Downloads, d.File)
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		damaged := damage(data)
		if err := os.WriteFile(file, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		before := e.site.hit("p0.png")
		if _, err := e.m.CompletedDownloadPage(e.ctx, task, 0, snapshot); err == nil || e.site.hit("p0.png") != before {
			t.Fatalf("%s: transfer of damaged page fell back to the source: %v", name, err)
		}
		body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 0))
		if body != string(png("p0.png")) || ct != "image/png" {
			t.Fatalf("%s: page 0 = %q %s", name, body, ct)
		}
		if e.site.hit("p0.png") == before {
			t.Fatalf("%s: page not fetched from the source", name)
		}
		if name == "bad entry" {
			// The directory still parses. CRC failure while reading the entry
			// must fail the transfer even with the reader cache now populated.
			_, current, err := e.m.CompletedDownloadPages(e.ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.m.CompletedDownloadPage(e.ctx, task, 0, current); !errors.Is(err, model.ErrUnavailable) {
				t.Fatalf("damaged entry with warm cache: %v", err)
			}
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != string(damaged) {
			t.Fatalf("%s: the damaged file changed: %v", name, err)
		}
		if e.download(t).State != store.DownloadDone {
			t.Fatalf("%s: download state changed", name)
		}
		if _, err := e.m.PageImage(e.ctx, e.chapter, 3); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("%s: page past the end: %v", name, err)
		}
	}
}

// TestVerifyRequeuesDamagedDownloads: checking the downloads leaves good
// ones alone, downloads a damaged one again in a new file, and keeps a
// damaged one whose chapter the source no longer lists.
func TestVerifyRequeuesDamagedDownloads(t *testing.T) {
	t.Parallel()
	damageWith := func(t *testing.T, e *imageEnv, corrupt func([]byte)) store.Download {
		t.Helper()
		if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatal(err)
		}
		d := e.waitState(t, store.DownloadDone)
		file := filepath.Join(e.cfg.Downloads, d.File)
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		corrupt(data)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return d
	}
	damage := func(t *testing.T, e *imageEnv) store.Download {
		t.Helper()
		return damageWith(t, e, func(data []byte) { flipFirstPage(t, data) })
	}
	verify := func(t *testing.T, e *imageEnv) sources.VerifyReport {
		t.Helper()
		rep, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	e := newImageEnv(t, 3, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	good := e.waitState(t, store.DownloadDone)
	if rep := verify(t, e); rep.Checked != 1 || rep.Requeued != 0 || len(rep.Kept) != 0 || rep.Unreadable != 0 {
		t.Fatalf("good download: %+v", rep)
	}
	if d := e.download(t); d.File != good.File || d.State != store.DownloadDone {
		t.Fatalf("good download changed: %+v", d)
	}

	e = newImageEnv(t, 3, false)
	old := damage(t, e)
	if rep := verify(t, e); rep.Requeued != 1 {
		t.Fatalf("damaged download: %+v", rep)
	}
	d := e.waitState(t, store.DownloadDone)
	if d.File == old.File || d.Pages != 3 {
		t.Fatalf("downloaded again = %+v", d)
	}
	waitFor(t, "only the new file", func() bool { return slices.Equal(e.files(t), []string{d.File}) })
	if rep := verify(t, e); rep.Requeued != 0 {
		t.Fatalf("download again is damaged: %+v", rep)
	}

	// The central directory sends the first page past the end of the
	// file: the archive opens, but its entry reads io.EOF.
	e = newImageEnv(t, 3, false)
	damageWith(t, e, func(data []byte) {
		dir := bytes.Index(data, []byte("PK"))
		binary.LittleEndian.PutUint32(data[dir+42:], uint32(len(data)+1000))
	})
	if rep := verify(t, e); rep.Requeued != 1 || rep.Unreadable != 0 {
		t.Fatalf("entry past the end: %+v", rep)
	}

	// A stored page marked as deflated: it opens, but reads a corrupt
	// deflate stream.
	e = newImageEnv(t, 3, false)
	damageWith(t, e, func(data []byte) {
		dir := bytes.Index(data, []byte("PK"))
		binary.LittleEndian.PutUint16(data[dir+10:], zip.Deflate)
	})
	if rep := verify(t, e); rep.Requeued != 1 || rep.Unreadable != 0 {
		t.Fatalf("deflate stream: %+v", rep)
	}

	e = newImageEnv(t, 3, false)
	old = damage(t, e)
	if _, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{{URL: "elsewhere", Name: "第9话", Number: 9}}); err != nil {
		t.Fatal(err)
	}
	if rep := verify(t, e); rep.Requeued != 0 || !slices.Equal(rep.Kept, []model.ChapterID{e.chapter}) {
		t.Fatalf("damaged download of a missing chapter: %+v", rep)
	}
	if d := e.download(t); d.File != old.File || d.State != store.DownloadDone {
		t.Fatalf("kept download changed: %+v", d)
	}
	if f := e.files(t); !slices.Equal(f, []string{old.File}) {
		t.Fatalf("files = %v", f)
	}
}

// TestFailedDownloadLeavesNoFile: a chapter is all or nothing.
func TestFailedDownloadLeavesNoFile(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	e.cfg.DownloadRetries = []time.Duration{time.Millisecond, time.Millisecond}
	e.restart(t)
	e.site.alwaysNo.Store(true)
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	d := e.waitState(t, store.DownloadFailed)
	if d.Error == "" || strings.Contains(d.Error, "fiction.test") || d.Tries != 3 {
		t.Fatalf("failed for good after %d tries: %q", d.Tries, d.Error)
	}
	if f := e.files(t); len(f) != 0 {
		t.Fatalf("left after failure: %v", f)
	}
	if c, _ := e.db.Chapter(e.ctx, e.chapter); c.Downloaded {
		t.Fatal("failed chapter marked downloaded")
	}

	e.site.alwaysNo.Store(false)
	if n, _ := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); n != 1 {
		t.Fatal("failed download not queued again")
	}
	// Queued again by hand, it starts over with a fresh set of tries.
	if d := e.waitState(t, store.DownloadDone); d.Tries != 1 {
		t.Fatalf("tries = %d", d.Tries)
	}
}

// TestFailedDownloadRetries: a failed try goes back to its place in the
// queue with its error and the time it tries again, and then succeeds on
// its own.
func TestFailedDownloadRetries(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	e.cfg.DownloadRetries = []time.Duration{500 * time.Millisecond, time.Minute}
	e.restart(t)
	var r reports
	e.m.OnDownload(r.add)
	e.site.alwaysNo.Store(true)
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	var waiting sources.DownloadProgress
	waitFor(t, "a retry to be scheduled", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, p := range r.all {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued && !p.RetryAt.IsZero() {
				waiting = p
				return true
			}
		}
		return false
	})
	if waiting.Error == "" {
		t.Fatalf("retry report = %+v", waiting)
	}
	q, err := e.m.Queue(e.ctx)
	if err != nil || len(q) != 1 || q[0].State != store.DownloadQueued || q[0].Tries != 1 || q[0].Error == "" || q[0].RetryAt.IsZero() {
		t.Fatalf("queue while waiting = %+v, %v", q, err)
	}
	e.site.alwaysNo.Store(false)
	if d := e.waitState(t, store.DownloadDone); d.Tries != 2 || d.Error != "" || !d.RetryAt.IsZero() {
		t.Fatalf("after the retry = %+v", d)
	}
	if got := r.states(e.chapter); !slices.Equal(got, []store.DownloadState{
		store.DownloadDownloading, store.DownloadQueued, store.DownloadDownloading, store.DownloadDone}) {
		t.Fatalf("reports = %v", got)
	}
}

// TestDownloadFetchesPagesTwoAtOnce: a chapter's pages are fetched two at
// a time, and the file holds them in order however they arrive, with
// progress counting up.
func TestDownloadFetchesPagesTwoAtOnce(t *testing.T) {
	t.Parallel()
	const pages = 8
	e := newImageEnv(t, pages, true)
	// Even pages take longer, so odd ones arrive first.
	e.site.latency = func(f string) time.Duration {
		var i int
		fmt.Sscanf(f, "p%d.png", &i)
		return time.Duration(10+20*(1-i%2)) * time.Millisecond
	}
	var r reports
	e.m.OnDownload(r.add)
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	d := e.waitState(t, store.DownloadDone)
	if n := e.site.maxInImage.Load(); n != 2 {
		t.Errorf("%d page requests at once, want 2", n)
	}
	zr, err := zip.OpenReader(filepath.Join(e.cfg.Downloads, d.File))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != pages {
		t.Fatalf("%d pages in the file", len(zr.File))
	}
	for i, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%04d.png", i+1); f.Name != want || !bytes.Equal(data, png(fmt.Sprintf("p%d.png", i))) {
			t.Errorf("entry %d = %s %q, want %s with page %d", i, f.Name, data, want, i)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	last := 0
	for _, p := range r.all {
		if p.ChapterID == e.chapter && p.State == store.DownloadDownloading && p.Total > 0 {
			if p.Done < last || p.Total != pages {
				t.Fatalf("progress %d/%d after %d", p.Done, p.Total, last)
			}
			last = p.Done
		}
	}
}

// TestDiskFullDownloadWaits: a try that fails for a full disk uses up no
// try and waits its own while, however often it happens, and the chapter
// downloads once there is space.
func TestDiskFullDownloadWaits(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	e.cfg.DownloadRetries = []time.Duration{time.Millisecond, time.Millisecond}
	e.cfg.DiskFullRetry = 50 * time.Millisecond
	e.restart(t)
	var r reports
	e.m.OnDownload(r.add)
	var full atomic.Int32
	full.Store(5) // more than the tries a chapter has
	sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
		if full.Add(-1) >= 0 {
			return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: sources.ErrDiskFull}
		}
		return os.CreateTemp(dir, pattern)
	})
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	var waiting sources.DownloadProgress
	waitFor(t, "a wait for space", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, p := range r.all {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued && !p.RetryAt.IsZero() {
				waiting = p
				return true
			}
		}
		return false
	})
	if !strings.Contains(waiting.Error, "disk is full") {
		t.Fatalf("report while waiting = %+v", waiting)
	}
	if d := e.waitState(t, store.DownloadDone); d.Tries != 1 || d.Error != "" {
		t.Fatalf("after space came back = %+v", d)
	}
	if n := full.Load(); n >= 0 {
		t.Fatalf("%d disk full failures left", n+1)
	}
	if got := r.states(e.chapter); slices.Contains(got, store.DownloadFailed) {
		t.Fatalf("reports = %v", got)
	}
}

// TestFullDatabaseWaitsForSpace: the database running out of space, which
// SQLite reports in its own way, holds a download up as a full disk does.
func TestFullDatabaseWaitsForSpace(t *testing.T) {
	t.Parallel()
	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "full.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(`CREATE TABLE t (b BLOB); PRAGMA max_page_count = 3`); err != nil {
		t.Fatal(err)
	}
	_, full := raw.Exec(`INSERT INTO t VALUES (zeroblob(1000000))`)
	if full == nil {
		t.Fatal("the database took more than it has space for")
	}
	if err := fmt.Errorf("finish download: %w", full); !sources.NoSpace(err) {
		t.Errorf("%v is not seen as a lack of space", err)
	}
	if _, err := raw.Exec(`INSERT INTO missing VALUES (1)`); err == nil || sources.NoSpace(err) {
		t.Errorf("%v is seen as a lack of space", err)
	}
}

// TestUnstoredDownloadEndIsRetried: a download whose end the database
// refuses to store does not stay "downloading" until a restart.
func TestUnstoredDownloadEndIsRetried(t *testing.T) {
	t.Parallel()
	// refuse has the database refuse to put downloads back in the queue
	// until allow; refused waits for it to have done so.
	refuse := func(t *testing.T, e *imageEnv) (refused, allow func()) {
		t.Helper()
		logs := &logCaptureHandler{}
		e.cfg.Log = slog.New(logs)
		e.restart(t)
		sources.SetDownloadSettleRetry(e.m, 5*time.Millisecond)
		raw, err := sql.Open("sqlite", filepath.Join(e.dir, "shiki.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		if _, err := raw.Exec(`CREATE TRIGGER refuse_requeue BEFORE UPDATE ON download
			WHEN OLD.state = 'downloading' AND NEW.state = 'queued'
			BEGIN SELECT RAISE(ABORT, 'synthetic requeue failure'); END`); err != nil {
			t.Fatal(err)
		}
		return func() {
				t.Helper()
				waitFor(t, "a refused write", func() bool { return logs.contains("ERROR:") })
				if d := e.download(t); d.State != store.DownloadDownloading {
					t.Fatalf("download after a refused write = %+v", d)
				}
			}, func() {
				t.Helper()
				if _, err := raw.Exec(`DROP TRIGGER refuse_requeue`); err != nil {
					t.Fatal(err)
				}
			}
	}
	enqueue := func(t *testing.T, e *imageEnv) {
		t.Helper()
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
	}
	for name, failure := range map[string]error{"failed": errors.New("synthetic write failure"), "disk_full": sources.ErrDiskFull} {
		t.Run(name, func(t *testing.T) {
			e := newImageEnv(t, 3, true)
			e.cfg.DownloadRetries = []time.Duration{time.Millisecond}
			e.cfg.DiskFullRetry = time.Millisecond
			refused, allow := refuse(t, e)
			var failing atomic.Bool
			failing.Store(true)
			sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
				if failing.Swap(false) {
					return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: failure}
				}
				return os.CreateTemp(dir, pattern)
			})
			enqueue(t, e)
			refused()
			allow()
			e.waitState(t, store.DownloadDone)
		})
	}
	pause := func(t *testing.T, e *imageEnv, refused, allow func()) {
		t.Helper()
		refused()
		allow()
		if d := e.waitState(t, store.DownloadQueued); d.Tries != 0 {
			t.Fatalf("paused download = %+v", d)
		}
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatal(err)
		}
		e.waitState(t, store.DownloadDone)
	}
	t.Run("paused", func(t *testing.T) {
		e := newImageEnv(t, 3, true)
		refused, allow := refuse(t, e)
		e.site.gated.Store(true)
		enqueue(t, e)
		waitFor(t, "the first page request", func() bool { return e.site.hit("p0.png") > 0 })
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatal(err)
		}
		e.site.gated.Store(false)
		close(e.site.gate)
		pause(t, e, refused, allow)
	})
	t.Run("paused_at_start", func(t *testing.T) {
		e := newImageEnv(t, 3, true)
		refused, allow := refuse(t, e)
		var once sync.Once
		sources.SetAfterDownloadStart(e.m, func(model.ChapterID) {
			once.Do(func() {
				if err := e.m.PauseDownloads(); err != nil {
					t.Errorf("PauseDownloads: %v", err)
				}
			})
		})
		enqueue(t, e)
		pause(t, e, refused, allow)
	})
}

// TestCancelStopsARunningDownload: the row goes at once, and the file
// being written never appears.
func TestCancelStopsARunningDownload(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	e.site.gated.Store(true)
	t.Cleanup(func() { close(e.site.gate) })
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	waitFor(t, "the first page request", func() bool { return e.site.hit("p0.png") > 0 })
	if q, _ := e.m.Queue(e.ctx); len(q) != 1 || q[0].State != store.DownloadDownloading {
		t.Fatalf("queue = %+v", q)
	}
	if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("download after cancel: %v", err)
	}
	waitFor(t, "the partial file to go", func() bool { return len(e.files(t)) == 0 })
}

// TestPauseLeavesReadersFetch: a page fetch a reader started runs to the
// end, filling the cache, though the reader left and the download that
// joined it was paused.
func TestPauseLeavesReadersFetch(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	e.site.gated.Store(true)
	ctx, leave := context.WithCancel(e.ctx)
	read := make(chan error, 1)
	go func() {
		im, err := e.m.PageImage(ctx, e.chapter, 0)
		if err == nil {
			im.Close()
		}
		read <- err
	}()
	waitFor(t, "the reader's page request", func() bool { return e.site.hit("p0.png") > 0 })
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	e.waitState(t, store.DownloadDownloading)
	if err := e.m.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadQueued)
	leave()
	if err := <-read; !errors.Is(err, context.Canceled) {
		t.Fatalf("reader: %v", err)
	}
	// Only the download wanted the next page: the pause dropped that one.
	// Checked before the gate opens, since reading the page below may
	// prefetch the next one.
	waitFor(t, "only the download's own page dropped", func() bool {
		return e.site.dropped.Load() == int32(e.site.hit("p1.png"))
	})
	close(e.site.gate)
	waitFor(t, "the page in the cache", func() bool {
		im, err := e.m.PageImage(e.ctx, e.chapter, 0)
		if err == nil {
			im.Close()
		}
		return err == nil
	})
	if hits := e.site.hit("p0.png"); hits != 1 {
		t.Fatalf("%d requests for the reader's page", hits)
	}
}

// TestDownloadsSurviveRestart: the database is the truth. A download cut
// off by a stop starts again, a finished one whose file is gone is
// forgotten, and files nothing claims are swept.
func TestDownloadsSurviveRestart(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	e.m.Close()
	// As left by a stop in the middle of a download.
	e.db.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	e.db.StartDownload(e.ctx, e.chapter)
	for _, f := range []string{".tmp-123", "999-abcdef.cbz"} {
		if err := os.WriteFile(filepath.Join(e.cfg.Downloads, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.restart(t)
	d := e.waitState(t, store.DownloadDone)
	if f := e.files(t); !slices.Equal(f, []string{d.File}) {
		t.Fatalf("files = %v, want only %s", f, d.File)
	}

	e.m.Close()
	if err := os.Remove(filepath.Join(e.cfg.Downloads, d.File)); err != nil {
		t.Fatal(err)
	}
	e.restart(t)
	if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("download with a lost file: %v", err)
	}
	// The chapter reads from the source again.
	body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 1))
	if body != string(png("p1.png")) {
		t.Fatalf("page 1 = %q", body)
	}
}

// TestRefreshMovesARunningDownload: a refresh that hands the chapter to a
// successor while it downloads must not crash the worker; the successor
// downloads instead, and the first attempt leaves no file.
func TestRefreshMovesARunningDownload(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	e.site.gated.Store(true)
	old, _ := e.db.Chapter(e.ctx, e.chapter)
	next := strings.TrimSuffix(old.URL, "c1") + "c2"
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	waitFor(t, "the first page request", func() bool { return e.site.hit("p0.png") > 0 })
	res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{{URL: next, Name: "第1话", Number: 1}})
	if err != nil || res.Transferred != 1 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	chs, err := e.db.Chapters(e.ctx, e.manga)
	if err != nil || len(chs) != 2 || chs[0].ID != old.ID || chs[0].MissingSince.IsZero() ||
		chs[1].URL != next || !chs[1].MissingSince.IsZero() {
		t.Fatalf("chapters = %+v, err=%v; want the old chapter marked missing and the successor listed", chs, err)
	}
	if d, err := e.db.Download(e.ctx, chs[1].ID); err != nil || d.State != store.DownloadQueued {
		t.Fatalf("moved download = %+v, %v", d, err)
	}
	close(e.site.gate)
	e.chapter = chs[1].ID
	d := e.waitState(t, store.DownloadDone)
	waitFor(t, "only the successor's file", func() bool { return slices.Equal(e.files(t), []string{d.File}) })
}

// TestRefreshQueuesNewChapters: the chapters a refresh finds download when
// a follower's settings pick them, and only those.
func TestRefreshQueuesNewChapters(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	set, err := settings.Open(e.ctx, e.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.NewChapterDownloads = set.PlanNewDownloads
	e.restart(t)
	local, err := e.db.EnsureLocalUser(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	read := true
	if err := e.db.AddToLibrary(e.ctx, local.ID, e.manga); err != nil {
		t.Fatal(err)
	}
	if err := e.db.PatchChapterStates(e.ctx, local.ID, []model.ChapterID{e.chapter}, store.StatePatch{Read: &read}); err != nil {
		t.Fatal(err)
	}
	if _, err := set.UpdateUser(e.ctx, local.ID, func(u *settings.User) { u.AutoDownload = true }); err != nil {
		t.Fatal(err)
	}
	e.site.chapters.Store(3)
	res, err := e.m.Refresh(e.ctx, e.manga)
	if err != nil || len(res.New) != 2 {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	for _, id := range res.New {
		waitFor(t, "the new chapter's download", func() bool {
			d, err := e.db.Download(e.ctx, id)
			return err == nil && d.State == store.DownloadDone
		})
	}
	if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("the read chapter was queued: %v", err)
	}
}

// TestPauseRequeuesAndResumes: a pause puts the running download back in
// its place, starts nothing until resumed, and leaves no file.
func TestPauseRequeuesAndResumes(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, false)
	var rep reports
	e.m.OnDownload(rep.add)
	e.site.gated.Store(true)
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	waitFor(t, "the first page requests", func() bool { return e.site.hit("p0.png") > 0 && e.site.hit("p1.png") > 0 })
	if err := e.m.PauseDownloads(); err != nil || !e.m.DownloadsPaused() {
		t.Fatalf("pause: %v", err)
	}
	if d := e.waitState(t, store.DownloadQueued); d.Tries != 0 {
		t.Fatalf("paused download = %+v", d)
	}
	waitFor(t, "the partial file to go", func() bool { return len(e.files(t)) == 0 })
	// Only the download wanted the pages: their requests are dropped too.
	waitFor(t, "the page requests to stop", func() bool { return e.site.dropped.Load() == 2 })
	e.site.gated.Store(false)
	close(e.site.gate)
	// Paused, the queue stays put.
	time.Sleep(50 * time.Millisecond)
	if d := e.download(t); d.State != store.DownloadQueued {
		t.Fatalf("download while paused = %+v", d)
	}
	if err := e.m.ResumeDownloads(); err != nil || e.m.DownloadsPaused() {
		t.Fatalf("resume: %v", err)
	}
	if d := e.waitState(t, store.DownloadDone); d.Tries != 1 {
		t.Fatalf("resumed download = %+v", d)
	}
	want := []store.DownloadState{store.DownloadDownloading, store.DownloadQueued, store.DownloadDownloading, store.DownloadDone}
	waitFor(t, "the done report", func() bool { return slices.Equal(rep.states(e.chapter), want) })
}

// TestDownloadsStopAtCap: once finished downloads take the cap, queued
// ones wait and everyone is told; freeing space or raising the cap lets
// them go on.
func TestDownloadsStopAtCap(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	e.cfg.DownloadsMaxBytes = 1 // any finished chapter fills it
	e.restart(t)
	var changes atomic.Int32
	e.m.OnDownloaderChange(func() { changes.Add(1) })
	e.site.chapters.Store(3)
	if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
		t.Fatal(err)
	}
	chs, _ := e.db.Chapters(e.ctx, e.manga)
	if len(chs) != 3 {
		t.Fatalf("chapters = %d", len(chs))
	}
	state := func(id model.ChapterID) store.DownloadState {
		d, err := e.db.Download(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return d.State
	}

	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{chs[0].ID})
	waitFor(t, "the first chapter", func() bool { return state(chs[0].ID) == store.DownloadDone })
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{chs[1].ID, chs[2].ID})
	waitFor(t, "the queue to stop", func() bool { return e.m.DownloadsFull() && changes.Load() == 1 })
	time.Sleep(50 * time.Millisecond) // a dispatcher that ignored the cap would have started by now
	if s := state(chs[1].ID); s != store.DownloadQueued {
		t.Fatalf("over the cap, the next download is %s", s)
	}

	// While paused, the flag still follows the cap.
	if err := e.m.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	e.m.SetDownloadsMax(0)
	waitFor(t, "paused, the flag to clear without a cap", func() bool { return !e.m.DownloadsFull() })
	e.m.SetDownloadsMax(1)
	waitFor(t, "paused, the flag to come back with the cap", func() bool { return e.m.DownloadsFull() })
	if err := e.m.ResumeDownloads(); err != nil {
		t.Fatal(err)
	}

	// A deleted download whose file stays (Windows keeps a file that is
	// being read; a directory in its place fails anywhere) frees nothing.
	first, err := e.db.Download(e.ctx, chs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(e.cfg.Downloads, first.File)
	if err := os.Remove(held); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(held, "open"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{chs[0].ID}, true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if s := state(chs[1].ID); s != store.DownloadQueued || !e.m.DownloadsFull() {
		t.Fatalf("with the file still there, the next download is %s, full %v", s, e.m.DownloadsFull())
	}

	// Once the file goes, the space is free: one more gets through and
	// fills it again.
	if err := os.Remove(filepath.Join(held, "open")); err != nil {
		t.Fatal(err)
	}
	e.m.SetDownloadsMax(1) // wakes the dispatcher rather than wait for its retry
	waitFor(t, "the second chapter", func() bool { return state(chs[1].ID) == store.DownloadDone })
	if _, err := os.Stat(held); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the deleted file is still there: %v", err)
	}
	waitFor(t, "the queue to stop again", func() bool { return e.m.DownloadsFull() })
	if s := state(chs[2].ID); s != store.DownloadQueued {
		t.Fatalf("over the cap again, the last download is %s", s)
	}

	// No cap: the rest goes.
	e.m.SetDownloadsMax(0)
	waitFor(t, "the last chapter", func() bool { return state(chs[2].ID) == store.DownloadDone })
	if e.m.DownloadsFull() {
		t.Fatal("still full without a cap")
	}
}

// TestQueueingNewChaptersLeavesTheSourceFree: once a refresh has stored
// what it fetched, queueing the new chapters for download does not hold
// up the next refresh of the source.
func TestQueueingNewChaptersLeavesTheSourceFree(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	entered, release := make(chan struct{}), make(chan struct{})
	e.cfg.NewChapterDownloads = func(context.Context, model.MangaID, store.SyncResult) ([]store.DownloadChoice, error) {
		close(entered)
		<-release
		return nil, nil
	}
	e.restart(t)
	e.site.chapters.Store(3)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(release)
	wg.Go(func() {
		if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
			t.Error(err)
		}
	})
	<-entered
	done := make(chan error, 1)
	go func() {
		_, err := e.m.Refresh(e.ctx, e.manga)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the next refresh waited for new chapters to be queued")
	}
}

// TestDownloadSyncsItsFileBeforeDone: the downloads directory is synced
// once the chapter's file has its name and before the row says done, so
// a power loss cannot leave a done row whose file is gone.
func TestDownloadSyncsItsFileBeforeDone(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	var mu sync.Mutex
	var synced []string
	sources.SetDownloadDirSync(e.m, func(dir string) error {
		// On the download's goroutine: no t.Fatal here.
		d, err := e.db.Download(e.ctx, e.chapter)
		var names []string
		entries, rerr := os.ReadDir(dir)
		for _, f := range entries {
			if f.Name() != ".shiki-downloads" {
				names = append(names, f.Name())
			}
		}
		mu.Lock()
		defer mu.Unlock()
		synced = append(synced, fmt.Sprintf("%s %s %v %v %v", dir, d.State, names, err, rerr))
		return nil
	})
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	d := e.waitState(t, store.DownloadDone)
	mu.Lock()
	defer mu.Unlock()
	want := fmt.Sprintf("%s %s %v <nil> <nil>", e.cfg.Downloads, store.DownloadDownloading, []string{d.File})
	if !slices.Equal(synced, []string{want}) {
		t.Fatalf("synced %q, want %q", synced, want)
	}
}

// TestDownloadFollowsAChangedPageList: a chapter whose page list changes
// while it downloads, here grown by a page when its expired image links
// are listed again, is not recorded as done with the pages of the old
// list.
func TestDownloadFollowsAChangedPageList(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	e.cfg.DownloadRetries = []time.Duration{time.Millisecond, time.Millisecond}
	e.restart(t)
	if n, err := e.m.PageCount(e.ctx, e.chapter); err != nil || n != 2 {
		t.Fatalf("page count = %d, %v", n, err)
	}
	// The listed links expire and the source now has a third page.
	e.site.gen.Store(2)
	e.site.pages.Store(3)
	e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
	d := e.waitState(t, store.DownloadDone)
	if d.Pages != 3 {
		t.Fatalf("done with %d pages, the source lists 3", d.Pages)
	}
	if n, err := e.m.PageCount(e.ctx, e.chapter); err != nil || n != 3 {
		t.Fatalf("page count = %d, %v", n, err)
	}
	body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 2))
	if body != string(png("p2.png")) {
		t.Fatalf("page 3 = %q", body)
	}
}

// TestDownloadPageFlightCachedSentinelProducesValidCBZ deterministically
// reproduces a download joining an in-flight reader/prefetch Flight that
// returns the cache-hit sentinel (fetched{cached: true}). The resulting CBZ
// must contain valid non-empty images on every page, pass VerifyDownloads,
// and serve all pages offline after the plugin is uninstalled.
func TestDownloadPageFlightCachedSentinelProducesValidCBZ(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, true)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unlock()

	key, started, flightDone, err := sources.HoldCachedSentinelFlight(e.ctx, e.m, e.chapter, 0, release)
	if err != nil {
		t.Fatal(err)
	}
	<-started

	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	// pagesAtOnce is 2, so pages 0 and 1 are dispatched concurrently. Once
	// page 1 hits the fake site, page 0's downloadPage has missed the empty
	// cache and is waiting on the held Flight.
	waitFor(t, "sibling page 1 fetched while page 0 waits on flight", func() bool {
		return e.site.hit("p1.png") >= 1
	})

	// Populate the cache just as the concurrent reader/prefetch did, then
	// release the Flight so it returns fetched{cached: true}.
	if err := e.cache.Put(key, "image/png", png("p0.png")); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-flightDone; err != nil {
		t.Fatalf("held flight: %v", err)
	}

	d := e.waitState(t, store.DownloadDone)
	if d.Pages != 3 {
		t.Fatalf("download pages = %d, want 3", d.Pages)
	}

	// Verify every entry in the CBZ is a non-empty PNG matching the source.
	zr, err := zip.OpenReader(filepath.Join(e.cfg.Downloads, d.File))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != 3 {
		t.Fatalf("cbz entries = %d, want 3", len(zr.File))
	}
	for i, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open entry %d (%s): %v", i, f.Name, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read entry %d (%s): %v", i, f.Name, err)
		}
		want := png(fmt.Sprintf("p%d.png", i))
		if len(got) == 0 || !bytes.Equal(got, want) || f.Comment != "image/png" || !strings.HasSuffix(f.Name, ".png") {
			t.Fatalf("entry %d = name=%q comment=%q len=%d, want .png image/png len=%d", i, f.Name, f.Comment, len(got), len(want))
		}
	}

	rep, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil || rep.Checked != 1 || rep.Requeued != 0 || rep.Unreadable != 0 {
		t.Fatalf("verify = %+v, %v", rep, err)
	}

	// Offline read after removing the plugin must succeed for every page.
	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, i))
		if body != string(png(fmt.Sprintf("p%d.png", i))) || ct != "image/png" {
			t.Fatalf("offline page %d = %q (%s)", i, body, ct)
		}
	}
}

// TestDownloadPageFlightCachedSentinelEvictionFallback verifies that if the
// cache entry is evicted after a shared Flight returns fetched{cached: true},
// downloadPage retries through the shared Flight without looping forever
// and without polluting the reader cache.
func TestDownloadPageFlightCachedSentinelEvictionFallback(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, true)
	release := make(chan struct{})
	_, started, flightDone, err := sources.HoldCachedSentinelFlight(e.ctx, e.m, e.chapter, 0, release)
	if err != nil {
		t.Fatal(err)
	}
	<-started

	type dlRes struct {
		data   []byte
		ct     string
		cached bool
		err    error
	}
	resCh := make(chan dlRes, 1)
	go func() {
		data, ct, cached, derr := sources.DownloadPageForTest(e.ctx, e.m, e.chapter, 0)
		resCh <- dlRes{data, ct, cached, derr}
	}()

	// Wait briefly so downloadPage joins the held flight, then release WITHOUT
	// populating the cache (simulating LRU eviction right before re-read).
	waitFor(t, "page 0 not yet fetched directly", func() bool {
		return e.site.hit("p0.png") == 0
	})
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-flightDone; err != nil {
		t.Fatalf("held flight: %v", err)
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("downloadPage fallback failed: %v", res.err)
		}
		if res.cached || res.ct != "image/png" || !bytes.Equal(res.data, png("p0.png")) {
			t.Fatalf("downloadPage = cached=%v ct=%q len=%d, want valid p0.png", res.cached, res.ct, len(res.data))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downloadPage did not finish after cache eviction")
	}

	if e.site.hit("p0.png") != 1 {
		t.Fatalf("site hits for p0.png = %d, want 1", e.site.hit("p0.png"))
	}
	if e.cache.Size() != 0 {
		t.Fatalf("downloadPage fallback polluted reader cache: size=%d", e.cache.Size())
	}
}

// TestDownloadPageContextCancellation verifies that cancelling ctx while
// waiting on a shared Flight or before a cache-miss fetch returns
// context.Canceled promptly.
func TestDownloadPageContextCancellation(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, true)
	release := make(chan struct{})
	defer close(release)
	_, started, _, err := sources.HoldCachedSentinelFlight(e.ctx, e.m, e.chapter, 0, release)
	if err != nil {
		t.Fatal(err)
	}
	<-started

	dlCtx, cancel := context.WithCancel(e.ctx)
	errCh := make(chan error, 1)
	go func() {
		_, _, _, derr := sources.DownloadPageForTest(dlCtx, e.m, e.chapter, 0)
		errCh <- derr
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled downloadPage err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downloadPage did not return after context cancellation")
	}

	// Pre-cancelled context must also return immediately without fetching.
	preCtx, preCancel := context.WithCancel(e.ctx)
	preCancel()
	if _, _, _, err := sources.DownloadPageForTest(preCtx, e.m, e.chapter, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled downloadPage err = %v, want context.Canceled", err)
	}
	if e.site.hit("p0.png") != 0 {
		t.Fatalf("cancelled downloadPage fetched remote page: hits=%d", e.site.hit("p0.png"))
	}
}

// TestVerifyRequeuesZeroByteAndNonImageEntries verifies that VerifyDownloads
// detects CBZ archives containing zero-byte .img entries (as produced by the
// cached-sentinel bug) or non-image entries and requeues them, while keeping
// healthy archives (including commentless legacy entries and custom formats).
func TestVerifyRequeuesZeroByteAndNonImageEntries(t *testing.T) {
	t.Parallel()
	rewriteArchive := func(t *testing.T, path string, entries []struct {
		name    string
		comment string
		data    []byte
	}) {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, ent := range entries {
			w, err := zw.CreateHeader(&zip.FileHeader{
				Name:    ent.name,
				Comment: ent.comment,
				Method:  zip.Store,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(ent.data); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Zero-byte 0001.img entry (exact artifact of the cached-sentinel bug).
	e := newImageEnv(t, 2, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	old := e.waitState(t, store.DownloadDone)
	rewriteArchive(t, filepath.Join(e.cfg.Downloads, old.File), []struct {
		name    string
		comment string
		data    []byte
	}{
		{name: "0001.img", comment: "", data: nil},
		{name: "0002.png", comment: "image/png", data: png("p1.png")},
	})

	rep, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 1 || rep.Requeued != 1 || rep.Unreadable != 0 {
		t.Fatalf("zero-byte .img verify = %+v, want Requeued=1", rep)
	}
	repaired := e.waitState(t, store.DownloadDone)
	if repaired.File == old.File {
		t.Fatalf("damaged archive was not replaced: %+v", repaired)
	}
	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, i))
		if body != string(png(fmt.Sprintf("p%d.png", i))) || ct != "image/png" {
			t.Fatalf("repaired page %d = %q (%s)", i, body, ct)
		}
	}

	// 2. Non-image HTML payload disguised as an image entry.
	e = newImageEnv(t, 1, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	d := e.waitState(t, store.DownloadDone)
	rewriteArchive(t, filepath.Join(e.cfg.Downloads, d.File), []struct {
		name    string
		comment string
		data    []byte
	}{
		{name: "0001.img", comment: "", data: []byte("<html>error</html>")},
	})
	rep, err = e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 1 || rep.Requeued != 1 || rep.Unreadable != 0 {
		t.Fatalf("non-image verify = %+v, want Requeued=1", rep)
	}

	// 3. Healthy legacy archives without Comment (PNG, legacy AVIF .img,
	//    custom image/x-fictional-format with Comment) must NOT be requeued.
	e = newImageEnv(t, 3, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	d = e.waitState(t, store.DownloadDone)
	avifBytes := []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00mif1avif")
	rewriteArchive(t, filepath.Join(e.cfg.Downloads, d.File), []struct {
		name    string
		comment string
		data    []byte
	}{
		{name: "0001.png", comment: "", data: png("p0.png")},
		{name: "0002.img", comment: "", data: avifBytes},
		{name: "0003.img", comment: "image/x-fictional-format", data: []byte("\xff\x00B")},
	})
	rep, err = e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 1 || rep.Requeued != 0 || rep.Unreadable != 0 {
		t.Fatalf("healthy legacy archive verify = %+v, want Requeued=0", rep)
	}
}

// TestVerifyRequeuesTruncatedShortEntry verifies that a Store-method entry
// declaring more uncompressed bytes than are actually present (while still
// under 512 bytes and starting with a valid PNG header) is caught as damaged
// and requeued, rather than mistaken for a normal short page.
func TestVerifyRequeuesTruncatedShortEntry(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		t.Fatal(err)
	}
	old := e.waitState(t, store.DownloadDone)

	// Build a valid Store-method CBZ with a 14-byte PNG, then inflate the
	// declared compressed/uncompressed sizes to 1000 bytes in both the local
	// header and central directory so reading the entry hits unexpected EOF
	// before 512 bytes.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{
		Name:    "0001.png",
		Comment: "image/png",
		Method:  zip.Store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(png("p0.png")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	const declaredSize = 1000
	binary.LittleEndian.PutUint32(raw[18:22], declaredSize) // local header compressed size
	binary.LittleEndian.PutUint32(raw[22:26], declaredSize) // local header uncompressed size
	cdOff := bytes.Index(raw, []byte{0x50, 0x4b, 0x01, 0x02})
	if cdOff < 0 {
		t.Fatal("central directory header not found")
	}
	binary.LittleEndian.PutUint32(raw[cdOff+20:cdOff+24], declaredSize) // central dir compressed size
	binary.LittleEndian.PutUint32(raw[cdOff+24:cdOff+28], declaredSize) // central dir uncompressed size
	if err := os.WriteFile(filepath.Join(e.cfg.Downloads, old.File), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 1 || rep.Requeued != 1 || rep.Unreadable != 0 {
		t.Fatalf("truncated short entry verify = %+v, want Requeued=1", rep)
	}
	repaired := e.waitState(t, store.DownloadDone)
	if repaired.File == old.File {
		t.Fatalf("truncated archive was not replaced: %+v", repaired)
	}
}

func TestDownloadAheadReturnBroadcastsReload(t *testing.T) {
	t.Parallel()
	hasReloadSince := func(rep *reports, from int) bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		for _, p := range rep.all[from:] {
			if p.ChapterID == 0 {
				return true
			}
		}
		return false
	}
	snapshotSince := func(rep *reports, from int) []sources.DownloadProgress {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		return slices.Clone(rep.all[from:])
	}
	assertNoGhostProgress := func(t *testing.T, id model.ChapterID, evs []sources.DownloadProgress) {
		t.Helper()
		for _, p := range evs {
			if p.ChapterID == id && (p.State == store.DownloadQueued || p.State == store.DownloadFailed) {
				t.Fatalf("unexpected ghost progress for removed chapter %d: %+v (all=%+v)", id, p, evs)
			}
		}
	}

	t.Run("pause_after_release", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)
		t.Cleanup(func() { close(e.site.gate) })

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "chapter downloading", func() bool { return e.site.hit("p0.png") > 0 })

		rep.mu.Lock()
		mark := len(rep.all)
		rep.mu.Unlock()
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}

		waitFor(t, "download row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		waitFor(t, "queue reload broadcast", func() bool { return hasReloadSince(&rep, mark) })
		if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
			t.Fatalf("queue = %+v, %v, want empty", q, err)
		}
		assertNoGhostProgress(t, e.chapter, snapshotSince(&rep, mark))
	})

	t.Run("fail_retry_after_release", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		e.cfg.DownloadRetries = []time.Duration{time.Minute}
		e.restart(t)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "chapter downloading", func() bool { return e.site.hit("p0.png") > 0 })

		// Release directly in the store to exercise FailDownload -> DownloadRemoved
		// when a worker fails before cancellation takes effect.
		if _, _, _, err := e.db.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		rep.mu.Lock()
		mark := len(rep.all)
		rep.mu.Unlock()

		e.site.alwaysNo.Store(true)
		close(e.site.gate)

		waitFor(t, "download row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		waitFor(t, "queue reload broadcast", func() bool { return hasReloadSince(&rep, mark) })
		if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
			t.Fatalf("queue = %+v, %v, want empty", q, err)
		}
		assertNoGhostProgress(t, e.chapter, snapshotSince(&rep, mark))
	})

	t.Run("fail_exhausted_after_release", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		e.cfg.DownloadRetries = []time.Duration{}
		e.restart(t)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "chapter downloading", func() bool { return e.site.hit("p0.png") > 0 })

		if _, _, _, err := e.db.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		rep.mu.Lock()
		mark := len(rep.all)
		rep.mu.Unlock()

		e.site.alwaysNo.Store(true)
		close(e.site.gate)

		waitFor(t, "download row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		waitFor(t, "queue reload broadcast", func() bool { return hasReloadSince(&rep, mark) })
		if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
			t.Fatalf("queue = %+v, %v, want empty", q, err)
		}
		assertNoGhostProgress(t, e.chapter, snapshotSince(&rep, mark))
	})

	t.Run("disk_full_after_release", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		e.cfg.DiskFullRetry = time.Minute
		e.restart(t)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		var rep reports
		e.m.OnDownload(rep.add)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
			once.Do(func() { close(entered) })
			<-release
			return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: sources.ErrDiskFull}
		})

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("download did not reach createTemp")
		}

		if _, _, _, err := e.db.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		rep.mu.Lock()
		mark := len(rep.all)
		rep.mu.Unlock()

		close(release)

		waitFor(t, "download row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		waitFor(t, "queue reload broadcast", func() bool { return hasReloadSince(&rep, mark) })
		if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
			t.Fatalf("queue = %+v, %v, want empty", q, err)
		}
		assertNoGhostProgress(t, e.chapter, snapshotSince(&rep, mark))
	})

	t.Run("dispatch_pause_after_release", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		var rep reports
		e.m.OnDownload(rep.add)

		var mark atomic.Int64
		var once sync.Once
		sources.SetAfterDownloadStart(e.m, func(id model.ChapterID) {
			if id != e.chapter {
				return
			}
			once.Do(func() {
				rep.mu.Lock()
				mark.Store(int64(len(rep.all)))
				rep.mu.Unlock()
				if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
					t.Errorf("release download ahead: %v", err)
				}
			})
		})

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "download row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		from := int(mark.Load())
		waitFor(t, "queue reload broadcast", func() bool { return hasReloadSince(&rep, from) })
		if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
			t.Fatalf("queue = %+v, %v, want empty", q, err)
		}
		assertNoGhostProgress(t, e.chapter, snapshotSince(&rep, from))
	})
}

// TestDownloadCancelRaceWindow verifies that cancelling, deleting, or pausing
// a chapter download during the dispatch startup window around DB.StartDownload
// immediately aborts the task without fetching upstream pages, leaking busy
// slots, or emitting ghost downloading SSE events.
func TestDownloadCancelRaceWindow(t *testing.T) {
	t.Parallel()
	waitIdle := func(t *testing.T, e *imageEnv, other model.ChapterID) {
		t.Helper()
		// Enqueueing and completing another chapter on the same source proves
		// dispatch returned to idle and released busy[sourceID].
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{other}); err != nil || n != 1 {
			t.Fatalf("enqueue sibling = %d, %v", n, err)
		}
		waitFor(t, "sibling chapter done", func() bool {
			d, err := e.db.Download(e.ctx, other)
			return err == nil && d.State == store.DownloadDone
		})
	}

	addSibling := func(t *testing.T, e *imageEnv) model.ChapterID {
		t.Helper()
		c1, err := e.db.Chapter(e.ctx, e.chapter)
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
			{URL: c1.URL, Name: c1.Name, Number: c1.Number},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "第2话", Number: 2},
		})
		if err != nil || len(res.IDs) != 2 {
			t.Fatalf("sync sibling = %+v, %v", res, err)
		}
		return res.IDs[1]
	}

	runCancelCase := func(t *testing.T, name string, beforeStart bool, cancelFn func(t *testing.T, e *imageEnv, id model.ChapterID)) {
		t.Run(name, func(t *testing.T) {
			e := newImageEnv(t, 3, true)
			sibling := addSibling(t, e)
			var rep reports
			e.m.OnDownload(rep.add)

			hooked := make(chan struct{})
			var once sync.Once
			hook := func(id model.ChapterID) {
				if id != e.chapter {
					return
				}
				once.Do(func() {
					cancelFn(t, e, id)
					close(hooked)
				})
			}
			if beforeStart {
				sources.SetBeforeDownloadStart(e.m, hook)
			} else {
				sources.SetAfterDownloadStart(e.m, hook)
			}

			if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
				t.Fatalf("enqueue = %d, %v", n, err)
			}
			select {
			case <-hooked:
			case <-time.After(5 * time.Second):
				t.Fatal("start hook did not run")
			}

			// A second chapter-scoped cancel must not leave any handle running.
			if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
				t.Fatalf("second remove: %v", err)
			}
			waitFor(t, "cancelled chapter not running", func() bool {
				return !sources.IsRunningDownload(e.m, e.chapter)
			})
			// Allow any escaped goroutine a brief moment to hit the site if buggy.
			time.Sleep(50 * time.Millisecond)

			if hits := e.site.hit("p0.png") + e.site.hit("p1.png") + e.site.hit("p2.png"); hits != 0 {
				t.Fatalf("upstreamPageHits = %d, want 0", hits)
			}
			if states := rep.states(e.chapter); slices.Contains(states, store.DownloadDownloading) {
				t.Fatalf("ghost SSE states = %v, want no downloading state", states)
			}
			if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("download row after cancel = %v, want ErrNotFound", err)
			}
			if files := e.files(t); len(files) != 0 {
				t.Fatalf("leftover files = %v, want none", files)
			}
			waitIdle(t, e, sibling)
		})
	}

	runCancelCase(t, "remove_before_start", true, func(t *testing.T, e *imageEnv, id model.ChapterID) {
		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{id}, false); err != nil {
			t.Errorf("RemoveDownloads: %v", err)
		}
	})
	runCancelCase(t, "remove_after_start", false, func(t *testing.T, e *imageEnv, id model.ChapterID) {
		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{id}, false); err != nil {
			t.Errorf("RemoveDownloads: %v", err)
		}
	})
	runCancelCase(t, "delete_after_start", false, func(t *testing.T, e *imageEnv, id model.ChapterID) {
		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{id}); err != nil {
			t.Errorf("DeleteDownloads: %v", err)
		}
	})
	runCancelCase(t, "delete_read_after_start", false, func(t *testing.T, e *imageEnv, id model.ChapterID) {
		u, err := e.db.CreateUser(e.ctx, "reader", model.RoleUser, "hash")
		if err != nil {
			t.Errorf("CreateUser: %v", err)
			return
		}
		if err := e.db.ReplaceUserSettings(e.ctx, u.ID, map[string]string{"deleteAfterRead": "true"}); err != nil {
			t.Errorf("ReplaceUserSettings: %v", err)
			return
		}
		read := true
		if err := e.db.PatchChapterStates(e.ctx, u.ID, []model.ChapterID{id}, store.StatePatch{Read: &read}); err != nil {
			t.Errorf("PatchChapterStates: %v", err)
			return
		}
		if _, err := e.m.DeleteReadDownloads(e.ctx, u.ID, []model.ChapterID{id}, "deleteAfterRead"); err != nil {
			t.Errorf("DeleteReadDownloads: %v", err)
		}
	})

	t.Run("pause_after_start", func(t *testing.T) {
		e := newImageEnv(t, 3, true)
		var rep reports
		e.m.OnDownload(rep.add)

		hooked := make(chan struct{})
		var once sync.Once
		sources.SetAfterDownloadStart(e.m, func(id model.ChapterID) {
			if id != e.chapter {
				return
			}
			once.Do(func() {
				if err := e.m.PauseDownloads(); err != nil {
					t.Errorf("PauseDownloads: %v", err)
				}
				close(hooked)
			})
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-hooked:
		case <-time.After(5 * time.Second):
			t.Fatal("start hook did not run")
		}

		d := e.waitState(t, store.DownloadQueued)
		if d.Tries != 0 {
			t.Fatalf("paused download tries = %d, want 0", d.Tries)
		}
		if sources.IsRunningDownload(e.m, e.chapter) {
			t.Fatal("paused chapter still registered in running")
		}
		time.Sleep(50 * time.Millisecond)
		if hits := e.site.hit("p0.png") + e.site.hit("p1.png") + e.site.hit("p2.png"); hits != 0 {
			t.Fatalf("upstreamPageHits while paused = %d, want 0", hits)
		}
		if states := rep.states(e.chapter); slices.Contains(states, store.DownloadDownloading) {
			t.Fatalf("ghost SSE states while paused = %v, want no downloading state", states)
		}

		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatal(err)
		}
		done := e.waitState(t, store.DownloadDone)
		if done.Tries != 1 {
			t.Fatalf("resumed download tries = %d, want 1", done.Tries)
		}
	})
}

type logCaptureHandler struct {
	mu      sync.Mutex
	records []string
}

func (h *logCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *logCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Level.String()+":"+r.Message)
	h.mu.Unlock()
	return nil
}
func (h *logCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCaptureHandler) WithGroup(string) slog.Handler      { return h }
func (h *logCaptureHandler) contains(substr string) bool {
	return h.count(substr) > 0
}
func (h *logCaptureHandler) count(substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.records {
		if strings.Contains(s, substr) {
			n++
		}
	}
	return n
}

// TestFinishDownloadOrphanRemoveFailure verifies that when DB.FinishDownload
// returns ok == false and removing the uncommitted orphan .cbz fails
// transiently, the file is recorded in unremoved with a warning log, counted
// toward overCap, retried once removable, and never disturbs committed done
// offline .cbz files in the same directory.
func TestFinishDownloadOrphanRemoveFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root ignores directory permission 0500")
	}

	e := newImageEnv(t, 2, false)
	logs := &logCaptureHandler{}
	e.cfg.Log = slog.New(logs)
	e.restart(t)

	c1, err := e.db.Chapter(e.ctx, e.chapter)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
		{URL: c1.URL, Name: c1.Name, Number: c1.Number},
		{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "第2话", Number: 2},
	})
	if err != nil || len(res.IDs) != 2 {
		t.Fatalf("sync chapters = %+v, %v", res, err)
	}
	ch2 := res.IDs[1]

	// First commit chapter 1 as a finished offline .cbz that must remain intact.
	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
		t.Fatalf("enqueue ch1 = %d, %v", n, err)
	}
	kept := e.waitState(t, store.DownloadDone)

	var lockMu sync.Mutex
	var heldFile *os.File
	locked := false
	unlockDir := func() {
		lockMu.Lock()
		defer lockMu.Unlock()
		if heldFile != nil {
			heldFile.Close()
			heldFile = nil
		}
		if locked {
			_ = os.Chmod(e.cfg.Downloads, 0o700)
			locked = false
		}
	}
	t.Cleanup(unlockDir)

	var orphanFile atomic.Value
	synced := make(chan struct{})
	var once sync.Once
	sources.SetDownloadDirSync(e.m, func(dir string) error {
		once.Do(func() {
			defer close(synced)
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				t.Errorf("ReadDir: %v", rerr)
				return
			}
			var found string
			for _, ent := range entries {
				if ent.Name() != kept.File && strings.HasSuffix(ent.Name(), ".cbz") {
					found = ent.Name()
					break
				}
			}
			if found == "" {
				t.Errorf("orphan cbz not found in %v", entries)
				return
			}
			orphanFile.Store(found)

			// Delete ch2's DB row so FinishDownload returns ok == false.
			if _, derr := e.db.RemoveDownloads(e.ctx, []model.ChapterID{ch2}, true); derr != nil {
				t.Errorf("RemoveDownloads: %v", derr)
				return
			}

			// Make orphan removal fail transiently.
			lockMu.Lock()
			if runtime.GOOS == "windows" {
				f, oerr := os.Open(filepath.Join(dir, found))
				if oerr != nil {
					t.Errorf("Open orphan on windows: %v", oerr)
				} else {
					heldFile = f
				}
			} else {
				if cerr := os.Chmod(dir, 0o500); cerr != nil {
					t.Errorf("Chmod 0500: %v", cerr)
				} else {
					locked = true
				}
			}
			lockMu.Unlock()
		})
		return nil
	})

	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{ch2}); err != nil || n != 1 {
		t.Fatalf("enqueue ch2 = %d, %v", n, err)
	}
	select {
	case <-synced:
	case <-time.After(5 * time.Second):
		t.Fatal("syncDir hook did not run")
	}
	waitFor(t, "ch2 worker finished", func() bool {
		return !sources.IsRunningDownload(e.m, ch2)
	})

	orphan, _ := orphanFile.Load().(string)
	if orphan == "" {
		t.Fatal("orphan filename was not captured")
	}

	unremoved := sources.UnremovedDownloads(e.m)
	orphanSize, ok := unremoved[orphan]
	if !ok || orphanSize <= 0 {
		t.Fatalf("unremoved = %v, want %s with size > 0", unremoved, orphan)
	}
	if !logs.contains("WARN:removing a download file failed") {
		t.Fatalf("expected warning log for failed orphan removal, got %v", logs.records)
	}

	// Set cap to kept.Size + 1: committed downloads alone are below cap,
	// so overCap / DownloadsFull must be true only because unremoved counts orphanSize.
	e.m.SetDownloadsMax(kept.Size + 1)
	if full, err := sources.OverCapForTest(e.m, orphanSize); err != nil || !full {
		t.Fatalf("overCap(%d) = %v, %v; want true", orphanSize, full, err)
	}
	waitFor(t, "DownloadsFull reflects unremoved orphan", func() bool {
		return e.m.DownloadsFull()
	})

	// Restore permissions and trigger dispatch retry; orphan must be removed
	// while the committed done .cbz remains intact and readable offline.
	unlockDir()
	e.m.SetDownloadsMax(kept.Size + 1)
	waitFor(t, "orphan removed by retry", func() bool {
		return len(sources.UnremovedDownloads(e.m)) == 0 && !e.m.DownloadsFull()
	})

	if files := e.files(t); !slices.Equal(files, []string{kept.File}) {
		t.Fatalf("files after retry = %v, want only %s", files, kept.File)
	}
	if d := e.download(t); d.State != store.DownloadDone || d.File != kept.File {
		t.Fatalf("kept download altered: %+v", d)
	}
	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, i))
		if body != string(png(fmt.Sprintf("p%d.png", i))) || ct != "image/png" {
			t.Fatalf("offline page %d of kept chapter = %q (%s)", i, body, ct)
		}
	}
}

func TestVerifyDownloadsEarlyReturnWakesAndNotifies(t *testing.T) {
	t.Parallel()
	waitChapterDone := func(t *testing.T, e *imageEnv, id model.ChapterID, prevFile string) store.Download {
		t.Helper()
		var d store.Download
		waitFor(t, fmt.Sprintf("chapter %d done", id), func() bool {
			var err error
			d, err = e.db.Download(e.ctx, id)
			return err == nil && d.State == store.DownloadDone && (prevFile == "" || d.File != prevFile)
		})
		return d
	}
	corruptDownload := func(t *testing.T, e *imageEnv, d store.Download) {
		t.Helper()
		file := filepath.Join(e.cfg.Downloads, d.File)
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		flipFirstPage(t, data)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hasReloadSince := func(rep *reports, from int) bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		for _, p := range rep.all[from:] {
			if p.ChapterID == 0 {
				return true
			}
		}
		return false
	}
	reportCount := func(rep *reports) int {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		return len(rep.all)
	}

	t.Run("cancel_at_loop_check", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		c1, err := e.db.Chapter(e.ctx, e.chapter)
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
			{URL: c1.URL, Name: c1.Name, Number: c1.Number},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "第2话", Number: 2},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c3", Name: "第3话", Number: 3},
		})
		if err != nil || len(res.IDs) != 3 {
			t.Fatalf("sync chapters = %+v, %v", res, err)
		}
		ch1, ch2, ch3 := res.IDs[0], res.IDs[1], res.IDs[2]
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{ch1, ch2, ch3}); err != nil || n != 3 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		old1 := waitChapterDone(t, e, ch1, "")
		_ = waitChapterDone(t, e, ch2, "")
		old3 := waitChapterDone(t, e, ch3, "")

		// Damage ch1 and ch3, leave ch2 healthy so cancelling during progress(1, 3)
		// hits ctx.Err() at the top of iteration 2.
		corruptDownload(t, e, old1)
		corruptDownload(t, e, old3)

		var rep reports
		e.m.OnDownload(rep.add)
		var mangaMu sync.Mutex
		var mangaCalls [][]model.MangaID
		e.m.OnMangaChange(func(ids []model.MangaID) {
			mangaMu.Lock()
			mangaCalls = append(mangaCalls, slices.Clone(ids))
			mangaMu.Unlock()
		})
		before := reportCount(&rep)

		vctx, cancel := context.WithCancel(e.ctx)
		defer cancel()
		vrep, verr := e.m.VerifyDownloads(vctx, func(done, total int) {
			if done == 1 && total == 3 {
				cancel()
			}
		})
		if !errors.Is(verr, context.Canceled) {
			t.Fatalf("VerifyDownloads err = %v, want context.Canceled", verr)
		}
		if vrep.Requeued != 1 {
			t.Fatalf("VerifyDownloads report = %+v, want Requeued=1", vrep)
		}

		// Requeued ch1 must be automatically picked up and re-downloaded.
		repaired := waitChapterDone(t, e, ch1, old1.File)
		if repaired.File == old1.File {
			t.Fatalf("ch1 was not re-downloaded: %+v", repaired)
		}
		if !hasReloadSince(&rep, before) {
			t.Fatal("OnDownload did not receive empty DownloadProgress{} reload signal after early cancel")
		}
		// One OnMangaChange from VerifyDownloads requeuing ch1, and one from
		// Manager.download completing the re-download of ch1.
		waitFor(t, "OnMangaChange for verify and re-download", func() bool {
			mangaMu.Lock()
			defer mangaMu.Unlock()
			return len(mangaCalls) >= 2
		})
		mangaMu.Lock()
		gotManga := slices.Clone(mangaCalls)
		mangaMu.Unlock()
		if len(gotManga) != 2 || !slices.Equal(gotManga[0], []model.MangaID{e.manga}) || !slices.Equal(gotManga[1], []model.MangaID{e.manga}) {
			t.Fatalf("OnMangaChange calls = %v, want [[%d] [%d]]", gotManga, e.manga, e.manga)
		}
	})

	t.Run("error_in_requeueDamaged", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		c1, err := e.db.Chapter(e.ctx, e.chapter)
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
			{URL: c1.URL, Name: c1.Name, Number: c1.Number},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "第2话", Number: 2},
		})
		if err != nil || len(res.IDs) != 2 {
			t.Fatalf("sync chapters = %+v, %v", res, err)
		}
		ch1, ch2 := res.IDs[0], res.IDs[1]
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{ch1, ch2}); err != nil || n != 2 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		old1 := waitChapterDone(t, e, ch1, "")
		old2 := waitChapterDone(t, e, ch2, "")

		// Damage both chapters: cancelling during progress(1, 2) happens after the
		// loop-top ctx.Err() check for i=1, so requeueDamaged(ctx, ch2) errors out.
		corruptDownload(t, e, old1)
		corruptDownload(t, e, old2)

		var rep reports
		e.m.OnDownload(rep.add)
		var mangaMu sync.Mutex
		var mangaCalls [][]model.MangaID
		e.m.OnMangaChange(func(ids []model.MangaID) {
			mangaMu.Lock()
			mangaCalls = append(mangaCalls, slices.Clone(ids))
			mangaMu.Unlock()
		})
		before := reportCount(&rep)

		vctx, cancel := context.WithCancel(e.ctx)
		defer cancel()
		vrep, verr := e.m.VerifyDownloads(vctx, func(done, total int) {
			if done == 1 && total == 2 {
				cancel()
			}
		})
		if !errors.Is(verr, context.Canceled) {
			t.Fatalf("VerifyDownloads err = %v, want context.Canceled", verr)
		}
		if vrep.Requeued != 1 {
			t.Fatalf("VerifyDownloads report = %+v, want Requeued=1", vrep)
		}

		repaired := waitChapterDone(t, e, ch1, old1.File)
		if repaired.File == old1.File {
			t.Fatalf("ch1 was not re-downloaded: %+v", repaired)
		}
		if !hasReloadSince(&rep, before) {
			t.Fatal("OnDownload did not receive empty DownloadProgress{} reload signal after requeueDamaged error")
		}
		// One OnMangaChange from VerifyDownloads requeuing ch1, and one from
		// Manager.download completing the re-download of ch1.
		waitFor(t, "OnMangaChange for verify and re-download", func() bool {
			mangaMu.Lock()
			defer mangaMu.Unlock()
			return len(mangaCalls) >= 2
		})
		mangaMu.Lock()
		gotManga := slices.Clone(mangaCalls)
		mangaMu.Unlock()
		if len(gotManga) != 2 || !slices.Equal(gotManga[0], []model.MangaID{e.manga}) || !slices.Equal(gotManga[1], []model.MangaID{e.manga}) {
			t.Fatalf("OnMangaChange calls = %v, want [[%d] [%d]]", gotManga, e.manga, e.manga)
		}
	})

	t.Run("dedup_and_no_requeue_noop", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		c1, err := e.db.Chapter(e.ctx, e.chapter)
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
			{URL: c1.URL, Name: c1.Name, Number: c1.Number},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "第2话", Number: 2},
		})
		if err != nil || len(res.IDs) != 2 {
			t.Fatalf("sync chapters = %+v, %v", res, err)
		}
		ch1, ch2 := res.IDs[0], res.IDs[1]
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{ch1, ch2}); err != nil || n != 2 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		old1 := waitChapterDone(t, e, ch1, "")
		old2 := waitChapterDone(t, e, ch2, "")

		var rep reports
		e.m.OnDownload(rep.add)
		var mangaMu sync.Mutex
		var mangaCalls [][]model.MangaID
		e.m.OnMangaChange(func(ids []model.MangaID) {
			mangaMu.Lock()
			mangaCalls = append(mangaCalls, slices.Clone(ids))
			mangaMu.Unlock()
		})

		// Healthy archives: rep.Requeued == 0 must not emit reload or manga change.
		before := reportCount(&rep)
		vrep, verr := e.m.VerifyDownloads(e.ctx, func(int, int) {})
		if verr != nil || vrep.Requeued != 0 {
			t.Fatalf("healthy verify = %+v, %v", vrep, verr)
		}
		if hasReloadSince(&rep, before) {
			t.Fatal("healthy verify emitted unexpected reload signal")
		}
		mangaMu.Lock()
		if len(mangaCalls) != 0 {
			t.Fatalf("healthy verify emitted unexpected OnMangaChange: %v", mangaCalls)
		}
		mangaMu.Unlock()

		// Corrupt both chapters of the same manga: OnMangaChange must deduplicate e.manga.
		// Pause downloads while verifying so re-download completion cannot race the check.
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatal(err)
		}
		corruptDownload(t, e, old1)
		corruptDownload(t, e, old2)
		before = reportCount(&rep)
		vrep, verr = e.m.VerifyDownloads(e.ctx, func(int, int) {})
		if verr != nil || vrep.Requeued != 2 {
			t.Fatalf("damaged verify = %+v, %v", vrep, verr)
		}
		if !hasReloadSince(&rep, before) {
			t.Fatal("damaged verify did not emit reload signal")
		}
		mangaMu.Lock()
		gotManga := slices.Clone(mangaCalls)
		mangaMu.Unlock()
		if len(gotManga) != 1 || !slices.Equal(gotManga[0], []model.MangaID{e.manga}) {
			t.Fatalf("OnMangaChange calls = %v, want deduplicated [[%d]]", gotManga, e.manga)
		}
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatal(err)
		}
		_ = waitChapterDone(t, e, ch1, old1.File)
		_ = waitChapterDone(t, e, ch2, old2.File)
	})
}

// TestStartDownloadErrorRespectsRetryBackoff: a database write error in
// StartDownload must wait for the dispatcher's retry backoff instead of
// waking itself into a tight loop.
func TestStartDownloadErrorRespectsRetryBackoff(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	logs := &logCaptureHandler{}
	e.cfg.Log = slog.New(logs)
	e.restart(t)

	var attempts atomic.Int32
	sources.SetBeforeDownloadStart(e.m, func(id model.ChapterID) {
		if id == e.chapter {
			attempts.Add(1)
		}
	})

	raw, err := sql.Open("sqlite", filepath.Join(e.dir, "shiki.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`CREATE TRIGGER refuse_start BEFORE UPDATE ON download
		WHEN OLD.state = 'queued' AND NEW.state = 'downloading'
		BEGIN SELECT RAISE(ABORT, 'synthetic start failure'); END`); err != nil {
		t.Fatal(err)
	}

	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}

	// Wait for the initial attempt — and at most one follow-up if dispatch's
	// startup pass read the queued row before EnqueueDownloads sent its wake
	// signal — to finish and drain the wake channel.
	var settled int32
	waitFor(t, "dispatch settles into retry backoff", func() bool {
		cur := attempts.Load()
		if cur > 2 {
			t.Fatalf("StartDownload attempted %d times during retry backoff, dispatch is self-waking", cur)
		}
		if cur == 0 || sources.DownloadWakePending(e.m) || logs.count("ERROR:starting a download failed") < int(cur) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
		if attempts.Load() == cur && !sources.DownloadWakePending(e.m) && logs.count("ERROR:starting a download failed") == int(cur) {
			settled = cur
			return true
		}
		return false
	})

	// While retry backoff (10s) is active, dispatch must not wake itself and
	// spin on the failing StartDownload write.
	time.Sleep(200 * time.Millisecond)
	if got := attempts.Load(); got != settled {
		t.Fatalf("StartDownload attempted %d times during retry backoff (settled at %d), want no further attempts", got, settled)
	}
	if d := e.download(t); d.State != store.DownloadQueued || d.Tries != 0 {
		t.Fatalf("download after refused start = %+v, want queued with tries=0", d)
	}

	// Clearing the DB failure and waking the dispatcher lets the chapter finish.
	if _, err := raw.Exec(`DROP TRIGGER refuse_start`); err != nil {
		t.Fatal(err)
	}
	e.m.SetLimits(3, 0)
	if d := e.waitState(t, store.DownloadDone); d.Tries != 1 {
		t.Fatalf("download after recovery = %+v, want done with tries=1", d)
	}
}

// TestRefreshMergeCancelsInflightDownload verifies that when Refresh triggers
// a chapter URL merge while the old chapter is downloading, the old download
// goroutine is cancelled immediately (no further pages fetched), a queue reload
// event (ChapterID: 0) is broadcast, and the successor chapter is dispatched
// and completes in done state.
func TestRefreshMergeCancelsInflightDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))

	var (
		mu         sync.Mutex
		chapterID  = "c1"
		hits       = map[string]int{}
		dropped    atomic.Int32
		p0Entered  = make(chan struct{})
		p0Once     sync.Once
		p0Gate     = make(chan struct{})
		gateClosed atomic.Bool
	)
	closeGate := func() {
		if gateClosed.CompareAndSwap(false, true) {
			close(p0Gate)
		}
	}
	t.Cleanup(closeGate)

	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"Merged Series","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"Merged Series","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cid := chapterID
		mu.Unlock()
		fmt.Fprintf(w, `{"chapters":[{"id":%q,"name":"Chapter 1"}]}`, cid)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		cid := r.PathValue("id")
		fmt.Fprintf(w, `{"images":["https://img.fiction.test/%s-p0.png","https://img.fiction.test/%s-p1.png","https://img.fiction.test/%s-p2.png","https://img.fiction.test/%s-p3.png"]}`,
			cid, cid, cid, cid)
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := r.PathValue("file")
		mu.Lock()
		hits[file]++
		mu.Unlock()
		if file == "c1-p0.png" || file == "c1-p1.png" {
			if file == "c1-p0.png" {
				p0Once.Do(func() { close(p0Entered) })
			}
			select {
			case <-p0Gate:
			case <-r.Context().Done():
				dropped.Add(1)
				return
			}
		}
		w.Write(png(file))
	})

	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   plugintest.Site(t, mux),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	m, err := sources.New(sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       filepath.Join(dir, "plugins"),
		Downloads: filepath.Join(dir, "downloads"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	var rep reports
	m.OnDownload(rep.add)

	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, err := db.Sources(ctx)
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %+v, %v", srcs, err)
	}
	list, _, err := m.Browse(ctx, srcs[0].ID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(list) == 0 {
		t.Fatalf("browse = %+v, %v", list, err)
	}
	mangaID := list[0].ID
	if _, err := m.Refresh(ctx, mangaID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, mangaID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	oldCh := chs[0].ID

	if n, err := m.EnqueueDownloads(ctx, []model.ChapterID{oldCh}); err != nil || n != 1 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	select {
	case <-p0Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("c1-p0.png was never requested")
	}

	rep.mu.Lock()
	mark := len(rep.all)
	rep.mu.Unlock()

	// Change chapter 1's URL and refresh while oldCh is mid-download.
	mu.Lock()
	chapterID = "c1-new"
	mu.Unlock()
	res, err := m.Refresh(ctx, mangaID)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if res.Transferred != 1 {
		t.Fatalf("Refresh Transferred = %d, want 1", res.Transferred)
	}
	newCh := res.IDs[0]
	if newCh == oldCh {
		t.Fatalf("expected new chapter id, still %d", oldCh)
	}

	// Without releasing p0Gate, the old download goroutine must be cancelled
	// immediately and never fetch c1-p2.png or c1-p3.png.
	waitFor(t, "old download request cancelled", func() bool {
		return dropped.Load() > 0 && !sources.IsRunningDownload(m, oldCh)
	})

	// Queue reload event (ChapterID == 0) must be broadcast after Refresh.
	waitFor(t, "queue reload event broadcast", func() bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		for _, p := range rep.all[mark:] {
			if p.ChapterID == 0 {
				return true
			}
		}
		return false
	})

	// New chapter must be automatically scheduled and reach done.
	waitFor(t, "successor chapter download done", func() bool {
		d, err := db.Download(ctx, newCh)
		return err == nil && d.State == store.DownloadDone
	})

	mu.Lock()
	wastedP2 := hits["c1-p2.png"]
	wastedP3 := hits["c1-p3.png"]
	mu.Unlock()
	if wastedP2 != 0 || wastedP3 != 0 {
		t.Fatalf("wasted page fetches after merge cancel: c1-p2=%d, c1-p3=%d", wastedP2, wastedP3)
	}
	if _, err := db.Download(ctx, oldCh); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("old chapter download = %v, want ErrNotFound", err)
	}
}

// TestInstallPluginRemapCancelsAndCapsConcurrency verifies that when
// InstallPlugin remaps a source via MihonID while a chapter is downloading
// and another chapter is queued, the in-flight download is cancelled, a queue
// reload event is emitted, single-source concurrency never exceeds 1, and all
// chapters finish cleanly under the new source.
func TestInstallPluginRemapCancelsAndCapsConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))

	var (
		mu              sync.Mutex
		activeByChapter = map[string]int{}
		maxConcurrent   int
		c2WhileC1Active atomic.Bool
		dropped         atomic.Int32
		c1Entered       = make(chan struct{})
		c1Once          sync.Once
		c1Gate          = make(chan struct{})
		c1GateClosed    atomic.Bool
		gateC1          atomic.Bool
		c1ID            atomic.Int64
	)
	gateC1.Store(true)
	closeGate := func() {
		if c1GateClosed.CompareAndSwap(false, true) {
			close(c1Gate)
		}
	}
	t.Cleanup(closeGate)

	var m *sources.Manager

	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"Remap Series","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"Remap Series","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"c1","name":"Chapter 1"},{"id":"c2","name":"Chapter 2"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		cid := r.PathValue("id")
		fmt.Fprintf(w, `{"images":["https://img.fiction.test/%s-p0.png","https://img.fiction.test/%s-p1.png"]}`, cid, cid)
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := r.PathValue("file")
		chPrefix, _, _ := strings.Cut(file, "-")

		if chPrefix == "c2" && m != nil {
			if cid := model.ChapterID(c1ID.Load()); cid != 0 && sources.IsRunningDownload(m, cid) {
				c2WhileC1Active.Store(true)
			}
		}

		mu.Lock()
		activeByChapter[chPrefix]++
		if n := len(activeByChapter); n > maxConcurrent {
			maxConcurrent = n
		}
		mu.Unlock()
		released := false
		release := func() {
			if released {
				return
			}
			released = true
			mu.Lock()
			activeByChapter[chPrefix]--
			if activeByChapter[chPrefix] == 0 {
				delete(activeByChapter, chPrefix)
			}
			mu.Unlock()
		}
		defer release()

		if file == "c1-p0.png" && gateC1.Load() {
			c1Once.Do(func() { close(c1Entered) })
			select {
			case <-c1Gate:
			case <-r.Context().Done():
				dropped.Add(1)
				release()
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
		w.Write(png(file))
	})

	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   plugintest.Site(t, mux),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	m, err = sources.New(sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       filepath.Join(dir, "plugins"),
		Downloads: filepath.Join(dir, "downloads"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	m.SetLimits(2, 2)

	var rep reports
	m.OnDownload(rep.add)

	v1 := plugintest.Fiction(t, map[string]string{
		"version":   "1.0.0",
		"sourceKey": "fiction-v1",
		"mihonIDs":  "777",
	})
	v2 := plugintest.Fiction(t, map[string]string{
		"version":   "2.0.0",
		"sourceKey": "fiction-v2",
		"mihonIDs":  "777",
	})

	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	srcs, err := db.Sources(ctx)
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %+v, %v", srcs, err)
	}
	list, _, err := m.Browse(ctx, srcs[0].ID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(list) == 0 {
		t.Fatalf("browse = %+v, %v", list, err)
	}
	mangaID := list[0].ID
	if _, err := m.Refresh(ctx, mangaID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, mangaID)
	if err != nil || len(chs) != 2 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	c1, c2 := chs[0].ID, chs[1].ID
	c1ID.Store(int64(c1))

	if n, err := m.EnqueueDownloads(ctx, []model.ChapterID{c1, c2}); err != nil || n != 2 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	select {
	case <-c1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("c1-p0.png was never requested")
	}

	rep.mu.Lock()
	mark := len(rep.all)
	rep.mu.Unlock()

	// Disable gating for retries after cancellation, then install v2 which
	// remaps fiction-v1 -> fiction-v2.
	gateC1.Store(false)
	if _, err := m.InstallFile(ctx, v2); err != nil {
		t.Fatalf("InstallFile(v2): %v", err)
	}

	// In-flight c1 must be cancelled without releasing c1Gate.
	waitFor(t, "c1 cancelled on source remap", func() bool {
		return dropped.Load() > 0
	})

	// Queue reload event (ChapterID == 0) must be broadcast.
	waitFor(t, "queue reload event broadcast after install", func() bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		for _, p := range rep.all[mark:] {
			if p.ChapterID == 0 {
				return true
			}
		}
		return false
	})

	// Both chapters must complete cleanly under the remapped source.
	waitFor(t, "both chapters done", func() bool {
		d1, err1 := db.Download(ctx, c1)
		d2, err2 := db.Download(ctx, c2)
		return err1 == nil && d1.State == store.DownloadDone && err2 == nil && d2.State == store.DownloadDone
	})

	mu.Lock()
	gotMax := maxConcurrent
	mu.Unlock()
	if gotMax > 1 {
		t.Fatalf("max concurrent chapters on remapped source = %d, want <= 1", gotMax)
	}
	if c2WhileC1Active.Load() {
		t.Fatal("c2 fetched images while c1 was still running in the download manager")
	}
}

func TestDownloadAheadReleaseCancelsInFlightAndPreventsOrphans(t *testing.T) {
	t.Parallel()
	const (
		rounds    = 5
		pageCount = 4
		pageBytes = 16 * 1024
	)
	e := newImageEnv(t, pageCount, false)
	e.site.pageSize = pageBytes
	e.site.chapters.Store(1 + rounds)
	if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
		t.Fatal(err)
	}
	chs, err := e.db.Chapters(e.ctx, e.manga)
	if err != nil || len(chs) != 1+rounds {
		t.Fatalf("chapters = %d, %v", len(chs), err)
	}
	keptID := chs[0].ID

	// Create an explicitly kept offline copy (retention = 2) and record its checksum.
	if n, err := e.m.EnqueueKeptDownloads(e.ctx, []model.ChapterID{keptID}); err != nil || n != 1 {
		t.Fatalf("EnqueueKeptDownloads = %d, %v", n, err)
	}
	var keptDL store.Download
	waitFor(t, "kept chapter done", func() bool {
		var derr error
		keptDL, derr = e.db.Download(e.ctx, keptID)
		return derr == nil && keptDL.State == store.DownloadDone
	})
	keptPath := filepath.Join(e.cfg.Downloads, keptDL.File)
	keptDataBefore, err := os.ReadFile(keptPath)
	if err != nil {
		t.Fatal(err)
	}
	keptSumBefore := sha256.Sum256(keptDataBefore)

	dirStats := func() (cbzCount int, totalBytes int64) {
		entries, err := os.ReadDir(e.cfg.Downloads)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), ".cbz") {
				cbzCount++
				if info, err := ent.Info(); err == nil {
					totalBytes += info.Size()
				}
			}
		}
		return cbzCount, totalBytes
	}
	totalPageHits := func() int {
		sum := 0
		for i := range pageCount {
			sum += e.site.hit(fmt.Sprintf("p%d.png", i))
		}
		return sum
	}

	cbzBefore, bytesBefore := dirStats()
	u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
	if err != nil {
		t.Fatal(err)
	}

	extraAfterRelease := 0
	var closeGateOnce sync.Once
	closeGate := func() { closeGateOnce.Do(func() { close(e.site.gate) }) }
	t.Cleanup(closeGate)
	e.site.gated.Store(true)

	for r := range rounds {
		chID := chs[1+r].ID
		beforeStartHits := totalPageHits()
		droppedBefore := e.site.dropped.Load()

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: chID}}); err != nil {
			t.Fatalf("round %d SetDownloadAhead: %v", r, err)
		}
		waitFor(t, fmt.Sprintf("round %d in-flight page fetches", r), func() bool {
			return totalPageHits() >= beforeStartHits+2
		})

		hitsAtRelease := totalPageHits()
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatalf("round %d release SetDownloadAhead: %v", r, err)
		}

		// Wait for the in-flight requests to be cancelled without opening the gate.
		deadline := time.Now().Add(5 * time.Second)
		cancelled := false
		for time.Now().Before(deadline) {
			if e.site.dropped.Load() >= droppedBefore+2 {
				cancelled = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !cancelled {
			closeGate()
			waitFor(t, fmt.Sprintf("round %d uncancelled download settled", r), func() bool {
				d, derr := e.db.Download(e.ctx, chID)
				return errors.Is(derr, model.ErrNotFound) || (derr == nil && d.State == store.DownloadDone)
			})
		} else {
			waitFor(t, fmt.Sprintf("round %d download row removed", r), func() bool {
				_, derr := e.db.Download(e.ctx, chID)
				return errors.Is(derr, model.ErrNotFound)
			})
			waitFor(t, fmt.Sprintf("round %d worker exited", r), func() bool {
				return !sources.IsRunningDownload(e.m, chID) && e.site.inImage.Load() == 0
			})
		}
		if delta := totalPageHits() - hitsAtRelease; delta > 0 {
			extraAfterRelease += delta
		}
	}

	cbzAfter, bytesAfter := dirStats()
	doneRows, err := e.db.Downloads(e.ctx, store.DownloadDone)
	if err != nil {
		t.Fatal(err)
	}
	orphanedDone := 0
	for _, d := range doneRows {
		if d.ChapterID != keptID {
			orphanedDone++
		}
	}
	keptDataAfter, err := os.ReadFile(keptPath)
	keptIntact := err == nil && sha256.Sum256(keptDataAfter) == keptSumBefore

	t.Logf("metrics: rounds=%d dropped=%d extra_after_release=%d cbz_files=%d->%d dl_bytes=%d->%d(+%d) orphaned_done_rows=%d offline_kept_intact=%v",
		rounds, e.site.dropped.Load(), extraAfterRelease, cbzBefore, cbzAfter, bytesBefore, bytesAfter, bytesAfter-bytesBefore, orphanedDone, keptIntact)

	if e.site.dropped.Load() < rounds {
		t.Errorf("upstream cancellations = %d, want >= %d", e.site.dropped.Load(), rounds)
	}
	if extraAfterRelease != 0 {
		t.Errorf("extra page requests after release = %d, want 0", extraAfterRelease)
	}
	if cbzAfter != cbzBefore {
		t.Errorf("cbz files = %d, want %d (delta +%d)", cbzAfter, cbzBefore, cbzAfter-cbzBefore)
	}
	if orphanedDone != 0 {
		t.Errorf("orphaned done rows = %d, want 0", orphanedDone)
	}
	if !keptIntact {
		t.Errorf("explicitly kept offline copy was modified or removed")
	}
}

func TestDownloadAheadCommitRaceRejectsUnreferenced(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
	if err != nil {
		t.Fatal(err)
	}
	var rep reports
	e.m.OnDownload(rep.add)

	var releaseOnce sync.Once
	syncEntered := make(chan struct{})
	var mark atomic.Int64
	// Release the download-ahead window inside syncDir: after commitDownload's
	// ctx.Err() check and os.Rename, right before DB.FinishDownload.
	sources.SetDownloadDirSync(e.m, func(string) error {
		releaseOnce.Do(func() {
			rep.mu.Lock()
			mark.Store(int64(len(rep.all)))
			rep.mu.Unlock()
			if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
				t.Errorf("release inside syncDir: %v", err)
			}
			close(syncEntered)
		})
		return nil
	})

	if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-syncEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not reach syncDir")
	}
	waitFor(t, "worker finishes commit race", func() bool {
		return !sources.IsRunningDownload(e.m, e.chapter)
	})
	if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("download row after commit race = %v, want ErrNotFound", err)
	}
	if files := e.files(t); len(files) != 0 {
		t.Fatalf("orphan files left after commit race: %v", files)
	}
	waitFor(t, "queue reload broadcast after commit race", func() bool {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		for _, p := range rep.all[int(mark.Load()):] {
			if p.ChapterID == 0 {
				return true
			}
		}
		return false
	})
}

func TestDownloadAheadCancelPreservesConcurrentReaderAndProtectedJobs(t *testing.T) {
	t.Parallel()

	t.Run("shared_page_fetch_reader_unaffected", func(t *testing.T) {
		e := newImageEnv(t, 2, true)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		e.site.gated.Store(true)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "download-ahead fetching p0.png", func() bool { return e.site.hit("p0.png") > 0 })

		readerDone := make(chan error, 1)
		go func() {
			im, err := e.m.PageImage(e.ctx, e.chapter, 0)
			if err != nil {
				readerDone <- err
				return
			}
			_, rerr := io.ReadAll(im.Body)
			im.Close()
			readerDone <- rerr
		}()
		waitFor(t, "reader joined shared flight", func() bool {
			return e.site.inImage.Load() >= 1
		})
		// Give the reader a moment to join m.fetches.Do before releasing download-ahead.
		time.Sleep(30 * time.Millisecond)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "download-ahead row removed", func() bool {
			_, err := e.db.Download(e.ctx, e.chapter)
			return errors.Is(err, model.ErrNotFound)
		})
		close(e.site.gate)
		select {
		case err := <-readerDone:
			if err != nil {
				t.Fatalf("reader PageImage failed after download-ahead cancel: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reader PageImage")
		}
	})

	t.Run("promoted_in_flight_unaffected", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		e.site.gated.Store(true)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "chapter downloading", func() bool { return e.site.hit("p0.png") > 0 })

		// Promote in-flight speculative download to explicitly kept (retention = 2).
		if n, err := e.m.EnqueueKeptDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 0 {
			t.Fatalf("EnqueueKeptDownloads = %d, %v", n, err)
		}
		// Releasing alice's download-ahead must not cancel the promoted download.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		if e.site.dropped.Load() != 0 {
			t.Fatalf("promoted download was cancelled: dropped=%d", e.site.dropped.Load())
		}
		close(e.site.gate)
		d := e.waitState(t, store.DownloadDone)
		if d.File == "" || len(e.files(t)) != 1 {
			t.Fatalf("promoted download file missing: %+v files=%v", d, e.files(t))
		}
	})

	t.Run("shared_user_window_unaffected", func(t *testing.T) {
		e := newImageEnv(t, 2, false)
		alice, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		bob, err := e.db.CreateUser(e.ctx, "bob", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}
		e.site.gated.Store(true)

		if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "chapter downloading", func() bool { return e.site.hit("p0.png") > 0 })
		if _, _, err := e.m.SetDownloadAhead(e.ctx, bob.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatal(err)
		}
		// Releasing alice while bob still holds download_ahead must not cancel.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, nil); err != nil {
			t.Fatal(err)
		}
		if e.site.dropped.Load() != 0 {
			t.Fatalf("shared download was cancelled: dropped=%d", e.site.dropped.Load())
		}
		close(e.site.gate)
		d := e.waitState(t, store.DownloadDone)
		if d.File == "" || len(e.files(t)) != 1 {
			t.Fatalf("shared download file missing: %+v files=%v", d, e.files(t))
		}
	})
}

func TestDownloadAheadOpeningInFlightChapterFinishesAndReuses(t *testing.T) {
	t.Parallel()

	t.Run("open_in_flight_chapter_finishes_and_avoids_refetch", func(t *testing.T) {
		const pageCount = 20
		e := newImageEnv(t, pageCount, false)
		e.site.chapters.Store(3)
		if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
			t.Fatal(err)
		}
		chs, err := e.db.Chapters(e.ctx, e.manga)
		if err != nil || len(chs) != 3 {
			t.Fatalf("chapters = %d, %v", len(chs), err)
		}
		c1, c2, c3 := chs[0].ID, chs[1].ID, chs[2].ID
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatal(err)
		}

		// Gate c2 deterministically at page 16 (after pages 0..15 have been fetched).
		reached16 := make(chan struct{})
		var gateOnce sync.Once
		e.site.latency = func(f string) time.Duration {
			if f == "p16.png" {
				gateOnce.Do(func() {
					e.site.gated.Store(true)
					close(reached16)
				})
			}
			return 0
		}
		var closeGateOnce sync.Once
		closeGate := func() { closeGateOnce.Do(func() { close(e.site.gate) }) }
		t.Cleanup(closeGate)

		// User is reading c1 with ahead window [c2].
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, c1, []store.DownloadChoice{{Chapter: c2}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-reached16:
		case <-time.After(5 * time.Second):
			t.Fatal("c2 did not reach page 16")
		}
		waitFor(t, "c2 blocked on remaining pages", func() bool {
			return e.site.inImage.Load() > 0 && sources.IsRunningDownload(e.m, c2)
		})

		// User flips to c2 (anchor = c2) and shifts the ahead window forward to c3.
		// Because c2 is the current anchor, it must NOT be cancelled.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, c2, []store.DownloadChoice{{Chapter: c3}}); err != nil {
			t.Fatal(err)
		}
		if e.site.dropped.Load() != 0 {
			t.Fatalf("in-flight anchor c2 was cancelled on open: dropped=%d", e.site.dropped.Load())
		}

		// Release the gate for c2 to finish, then read all 20 pages of c2 in order.
		// Pause after c2 finishes or count hits on c2 directly; first let c2 finish
		// while user reads pages sequentially.
		e.site.gated.Store(false)
		closeGate()

		waitFor(t, "c2 finished downloading", func() bool {
			d, derr := e.db.Download(e.ctx, c2)
			return derr == nil && d.State == store.DownloadDone
		})
		// Cancel c3 so we can verify c2's finished download stays on disk and
		// reading all 20 pages of c2 serves from local CBZ with zero extra hits.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, c2, nil); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "c3 settled", func() bool {
			return !sources.IsRunningDownload(e.m, c3)
		})

		totalHitsBeforeRead := 0
		for i := range pageCount {
			totalHitsBeforeRead += e.site.hit(fmt.Sprintf("p%d.png", i))
		}
		for i := range pageCount {
			im, err := e.m.PageImage(e.ctx, c2, i)
			if err != nil {
				t.Fatalf("PageImage(c2, %d): %v", i, err)
			}
			if _, err := io.ReadAll(im.Body); err != nil {
				im.Close()
				t.Fatalf("read page %d: %v", i, err)
			}
			im.Close()
		}
		totalHitsAfterRead := 0
		for i := range pageCount {
			totalHitsAfterRead += e.site.hit(fmt.Sprintf("p%d.png", i))
		}
		if totalHitsAfterRead != totalHitsBeforeRead {
			t.Fatalf("reading finished c2 fetched %d extra upstream pages, want 0", totalHitsAfterRead-totalHitsBeforeRead)
		}
		d, err := e.db.Download(e.ctx, c2)
		if err != nil || d.State != store.DownloadDone || d.File == "" {
			t.Fatalf("c2 download after reading = %+v, %v, want done", d, err)
		}
		if _, err := os.Stat(filepath.Join(e.cfg.Downloads, d.File)); err != nil {
			t.Fatalf("c2 CBZ missing on disk: %v", err)
		}
	})

	t.Run("subsequent_window_move_and_reader_close_cancel_anchor", func(t *testing.T) {
		for _, mode := range []string{"move_window", "close_reader"} {
			t.Run(mode, func(t *testing.T) {
				e := newImageEnv(t, 4, false)
				e.site.chapters.Store(3)
				if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
					t.Fatal(err)
				}
				chs, err := e.db.Chapters(e.ctx, e.manga)
				if err != nil || len(chs) != 3 {
					t.Fatalf("chapters = %d, %v", len(chs), err)
				}
				c1, c2, c3 := chs[0].ID, chs[1].ID, chs[2].ID
				u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
				if err != nil {
					t.Fatal(err)
				}
				e.site.gated.Store(true)
				t.Cleanup(func() { close(e.site.gate) })

				// Start pre-downloading c2 while on c1.
				if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, c1, []store.DownloadChoice{{Chapter: c2}}); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "c2 downloading", func() bool { return e.site.hit("p0.png") > 0 })

				// Open c2: anchor keeps c2 alive.
				if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, c2, nil); err != nil {
					t.Fatal(err)
				}
				if e.site.dropped.Load() != 0 {
					t.Fatalf("c2 cancelled when opened as anchor: dropped=%d", e.site.dropped.Load())
				}

				// Now move window again to c3 or close the reader before c2 finishes:
				// c2 must now be cancelled and removed with no orphan CBZ.
				nextAnchor := model.ChapterID(0)
				if mode == "move_window" {
					nextAnchor = c3
				}
				if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, nextAnchor, nil); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "c2 upstream cancelled", func() bool { return e.site.dropped.Load() > 0 })
				waitFor(t, "c2 download row removed", func() bool {
					_, derr := e.db.Download(e.ctx, c2)
					return errors.Is(derr, model.ErrNotFound)
				})
				if files := e.files(t); len(files) != 0 {
					t.Fatalf("orphan files after %s: %v", mode, files)
				}
			})
		}
	})
}

// TestVerifyRequeuesDamagedDownloadAhead verifies that a chapter originally
// downloaded via SetDownloadAhead (retention = 0) whose window has since moved
// away is repaired and kept on disk when VerifyDownloads requeues a damaged
// archive, even if another read-ahead window update occurs while repairing.
func TestVerifyRequeuesDamagedDownloadAhead(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, false)
	u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
	if err != nil {
		t.Fatal(err)
	}

	// Pre-download the chapter via SetDownloadAhead and wait for completion.
	if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
		t.Fatal(err)
	}
	old := e.waitState(t, store.DownloadDone)

	// Move/release the window so the finished chapter has no download_ahead refs.
	if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
		t.Fatal(err)
	}

	// Corrupt the finished CBZ on disk.
	file := filepath.Join(e.cfg.Downloads, old.File)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	flipFirstPage(t, data)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Gate upstream fetches so we can also exercise a window update mid-repair.
	hitsBeforeRepair := e.site.hit("p0.png")
	e.site.gated.Store(true)
	gateClosed := false
	closeGate := func() {
		if !gateClosed {
			gateClosed = true
			close(e.site.gate)
		}
	}
	t.Cleanup(closeGate)

	rep, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 1 || rep.Requeued != 1 || len(rep.Kept) != 0 || rep.Unreadable != 0 {
		t.Fatalf("VerifyDownloads = %+v, want Checked=1 Requeued=1", rep)
	}

	waitFor(t, "repair download in-flight", func() bool {
		return e.site.hit("p0.png") > hitsBeforeRepair && sources.IsRunningDownload(e.m, e.chapter)
	})
	// Moving/releasing the read-ahead window during repair must NOT cancel it.
	if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
		t.Fatal(err)
	}
	if e.site.dropped.Load() != 0 {
		t.Fatalf("repair download was cancelled by window update: dropped=%d", e.site.dropped.Load())
	}

	e.site.gated.Store(false)
	closeGate()

	d := e.waitState(t, store.DownloadDone)
	if d.File == "" || d.File == old.File || d.Pages != 3 {
		t.Fatalf("repaired download = %+v, old = %+v", d, old)
	}
	waitFor(t, "only repaired file on disk", func() bool {
		return slices.Equal(e.files(t), []string{d.File})
	})
	rep2, err := e.m.VerifyDownloads(e.ctx, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Checked != 1 || rep2.Requeued != 0 || len(rep2.Kept) != 0 || rep2.Unreadable != 0 {
		t.Fatalf("second VerifyDownloads = %+v, want Checked=1 Requeued=0", rep2)
	}
}

func TestDownloadReportOrdering(t *testing.T) {
	t.Parallel()

	snapshot := func(r *reports) []sources.DownloadProgress {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Clone(r.all)
	}

	assertNoChapterEventAfterReload := func(t *testing.T, events []sources.DownloadProgress, reloadIdx int, id model.ChapterID, forbidden store.DownloadState) {
		t.Helper()
		if reloadIdx < 0 || reloadIdx >= len(events) {
			t.Fatalf("invalid reload index %d in events %+v", reloadIdx, events)
		}
		for i := reloadIdx + 1; i < len(events); i++ {
			if events[i].ChapterID == id && events[i].State == forbidden {
				t.Fatalf("stale %s event for chapter %d revived after reload at index %d (events: %+v)", forbidden, id, reloadIdx, events)
			}
		}
	}

	lastReloadIndex := func(events []sources.DownloadProgress) int {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].ChapterID == 0 {
				return i
			}
		}
		return -1
	}

	t.Run("DownloadDone+DeleteDownloads", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		var rep reports
		e.m.OnDownload(rep.add)

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadDone {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadDone)")
		}

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after DeleteDownloads: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after delete = %v, want ErrNotFound", err)
		}
		if files := e.files(t); len(files) != 0 {
			t.Fatalf("leftover files after delete = %v, want none", files)
		}
		assertNoChapterEventAfterReload(t, snapshot(&rep), reloadIdx, e.chapter, store.DownloadDone)
	})

	t.Run("DownloadFailed+RemoveDownloads", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		e.cfg.DownloadRetries = []time.Duration{} // fail permanently on first error
		e.restart(t)
		var rep reports
		e.m.OnDownload(rep.add)
		sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: errors.New("synthetic write failure")}
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadFailed {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadFailed)")
		}

		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
			t.Fatalf("RemoveDownloads: %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after RemoveDownloads: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after remove = %v, want ErrNotFound", err)
		}
		assertNoChapterEventAfterReload(t, snapshot(&rep), reloadIdx, e.chapter, store.DownloadFailed)
	})

	t.Run("DownloadQueued+RemoveDownloads/requeue", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)
		t.Cleanup(func() {
			e.site.gated.Store(false)
			select {
			case <-e.site.gate:
			default:
				close(e.site.gate)
			}
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		waitFor(t, "page request in flight", func() bool { return e.site.hit("p0.png") > 0 })
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatalf("PauseDownloads: %v", err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadQueued)")
		}

		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
			t.Fatalf("RemoveDownloads: %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after RemoveDownloads: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after remove = %v, want ErrNotFound", err)
		}
		assertNoChapterEventAfterReload(t, snapshot(&rep), reloadIdx, e.chapter, store.DownloadQueued)
	})

	t.Run("DownloadQueued+RemoveDownloads/postpone", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		e.cfg.DiskFullRetry = time.Hour
		e.restart(t)
		var rep reports
		e.m.OnDownload(rep.add)
		sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: sources.ErrDiskFull}
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadQueued)")
		}

		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, false); err != nil {
			t.Fatalf("RemoveDownloads: %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after RemoveDownloads: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after remove = %v, want ErrNotFound", err)
		}
		assertNoChapterEventAfterReload(t, snapshot(&rep), reloadIdx, e.chapter, store.DownloadQueued)
	})

	t.Run("CrossChapterIsolation", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		c1, err := e.db.Chapter(e.ctx, e.chapter)
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.db.SyncChapters(e.ctx, e.manga, []model.ChapterInfo{
			{URL: c1.URL, Name: c1.Name, Number: c1.Number},
			{URL: strings.TrimSuffix(c1.URL, "c1") + "c2", Name: "Chapter 2", Number: 2},
		})
		if err != nil || len(res.IDs) != 2 {
			t.Fatalf("sync chapters = %+v, %v", res, err)
		}
		chA, chB := res.IDs[0], res.IDs[1]

		var rep reports
		e.m.OnDownload(rep.add)

		// Finish chapter B first so it exists as a deletable finished download.
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{chB}); err != nil || n != 1 {
			t.Fatalf("enqueue chB = %d, %v", n, err)
		}
		waitFor(t, "chB done", func() bool {
			d, err := e.db.Download(e.ctx, chB)
			return err == nil && d.State == store.DownloadDone
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == chA && p.State == store.DownloadDone {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{chA}); err != nil || n != 1 {
			t.Fatalf("enqueue chA = %d, %v", n, err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(chA DownloadDone)")
		}

		// Delete chapter B while chapter A is about to broadcast DownloadDone.
		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{chB}); err != nil {
			t.Fatalf("DeleteDownloads(chB): %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after DeleteDownloads(chB): %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "chA worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, chA)
		})

		if _, err := e.db.Download(e.ctx, chB); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("chB after delete = %v, want ErrNotFound", err)
		}
		if d, err := e.db.Download(e.ctx, chA); err != nil || d.State != store.DownloadDone {
			t.Fatalf("chA after chB delete = %+v, %v", d, err)
		}

		events := snapshot(&rep)
		assertNoChapterEventAfterReload(t, events, reloadIdx, chB, store.DownloadDone)
		foundA := false
		for i := reloadIdx + 1; i < len(events); i++ {
			if events[i].ChapterID == chA && events[i].State == store.DownloadDone {
				foundA = true
				break
			}
		}
		if !foundA {
			t.Fatalf("chA DownloadDone was mistakenly dropped when chB was deleted; events=%+v", events)
		}
	})

	t.Run("NormalDownload", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		var rep reports
		e.m.OnDownload(rep.add)

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		waitFor(t, "download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone
		})
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		events := snapshot(&rep)
		downloadingIdx, doneIdx := -1, -1
		for i, ev := range events {
			if ev.ChapterID != e.chapter {
				continue
			}
			if ev.State == store.DownloadDownloading && downloadingIdx < 0 {
				downloadingIdx = i
			}
			if ev.State == store.DownloadDone {
				doneIdx = i
				if ev.Done != 2 || ev.Total != 2 {
					t.Fatalf("DownloadDone progress = %d/%d, want 2/2", ev.Done, ev.Total)
				}
			}
		}
		if downloadingIdx < 0 || doneIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("unexpected normal download event sequence: downloadingIdx=%d doneIdx=%d events=%+v", downloadingIdx, doneIdx, events)
		}
	})

	t.Run("DeleteAndImmediateReenqueue", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		var rep reports
		e.m.OnDownload(rep.add)

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("initial enqueue = %d, %v", n, err)
		}
		waitFor(t, "initial download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone
		})
		waitFor(t, "initial worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		// Gate the re-enqueued download so it starts (registering a new
		// activeGen) while DeleteDownloads is paused before invalidateAndReload.
		e.site.gated.Store(true)
		t.Cleanup(func() {
			e.site.gated.Store(false)
			select {
			case <-e.site.gate:
			default:
				close(e.site.gate)
			}
		})

		var hookOnce sync.Once
		var reenqueueErr error
		sources.SetBeforeDownloadInvalidate(e.m, func(ids []model.ChapterID) {
			if !slices.Contains(ids, e.chapter) {
				return
			}
			hookOnce.Do(func() {
				var n int
				n, reenqueueErr = e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
				if reenqueueErr != nil || n != 1 {
					if reenqueueErr == nil {
						reenqueueErr = fmt.Errorf("re-enqueue count = %d, want 1", n)
					}
					return
				}
				// Wait until the new worker has started and registered its new generation.
				deadline := time.Now().Add(5 * time.Second)
				for !sources.IsRunningDownload(e.m, e.chapter) || e.site.hit("p0.png") < 2 {
					if time.Now().After(deadline) {
						reenqueueErr = errors.New("re-enqueued worker did not start before invalidate")
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			})
		})

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}
		if reenqueueErr != nil {
			t.Fatalf("re-enqueue during delete window: %v", reenqueueErr)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after DeleteDownloads: %+v", snapshot(&rep))
		}

		// Release the re-enqueued worker and confirm its DownloadDone is NOT dropped.
		e.site.gated.Store(false)
		close(e.site.gate)
		waitFor(t, "re-enqueued download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone
		})
		waitFor(t, "re-enqueued worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		events := snapshot(&rep)
		foundDone := false
		for i := reloadIdx + 1; i < len(events); i++ {
			if events[i].ChapterID == e.chapter && events[i].State == store.DownloadDone {
				foundDone = true
				break
			}
		}
		if !foundDone {
			t.Fatalf("re-enqueued worker DownloadDone was mistakenly dropped by old delete invalidation; reloadIdx=%d events=%+v", reloadIdx, events)
		}
		if hits := e.site.hit("p0.png"); hits != 2 {
			t.Fatalf("p0.png hits = %d, want 2 (re-enqueued worker should not be cancelled by old DeleteDownloads)", hits)
		}
	})

	t.Run("StartDuringDelete", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)

		// Pause the worker right before it broadcasts its initial Downloading
		// state, simulating a task that started right before DeleteDownloads
		// committed its DB deletion.
		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadDownloading {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadDownloading)")
		}

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after DeleteDownloads: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after delete = %v, want ErrNotFound", err)
		}
		events := snapshot(&rep)
		assertNoChapterEventAfterReload(t, events, reloadIdx, e.chapter, store.DownloadDownloading)
		assertNoChapterEventAfterReload(t, events, reloadIdx, e.chapter, store.DownloadDone)
		assertNoChapterEventAfterReload(t, events, reloadIdx, e.chapter, store.DownloadQueued)
	})

	t.Run("StartDuringDeleteThenReenqueue", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)

		// Gate page fetches so the legitimately re-enqueued worker stays in
		// flight until we release it.
		e.site.gated.Store(true)
		t.Cleanup(func() {
			e.site.gated.Store(false)
			select {
			case <-e.site.gate:
			default:
				close(e.site.gate)
			}
		})

		// Pause ONLY the first (old) worker right before its Downloading report.
		oldBlocked := make(chan struct{})
		oldRelease := make(chan struct{})
		oldResumed := make(chan struct{})
		var oldOnce sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadDownloading {
				oldOnce.Do(func() {
					close(oldBlocked)
					<-oldRelease
					close(oldResumed)
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-oldRelease:
			default:
				close(oldRelease)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("initial enqueue = %d, %v", n, err)
		}
		select {
		case <-oldBlocked:
		case <-time.After(5 * time.Second):
			t.Fatal("old worker did not reach beforeReport(DownloadDownloading)")
		}

		// During DeleteDownloads (after DB deletion + invalidation, before the
		// delete reload is broadcast), legitimately re-enqueue the chapter.
		var hookOnce sync.Once
		var reenqueueErr error
		sources.SetBeforeDownloadInvalidate(e.m, func(ids []model.ChapterID) {
			if !slices.Contains(ids, e.chapter) {
				return
			}
			hookOnce.Do(func() {
				var n int
				n, reenqueueErr = e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter})
				if reenqueueErr != nil || n != 1 {
					if reenqueueErr == nil {
						reenqueueErr = fmt.Errorf("re-enqueue count = %d, want 1", n)
					}
				}
			})
		})

		if _, _, err := e.m.DeleteDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
			t.Fatalf("DeleteDownloads: %v", err)
		}
		if reenqueueErr != nil {
			t.Fatalf("re-enqueue during delete: %v", reenqueueErr)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after DeleteDownloads: %+v", snapshot(&rep))
		}

		// Release the old worker: its stale DownloadDownloading must be dropped,
		// and once it exits the source slot frees for the re-enqueued worker.
		close(oldRelease)
		select {
		case <-oldResumed:
		case <-time.After(5 * time.Second):
			t.Fatal("old worker did not resume")
		}

		waitFor(t, "re-enqueued worker starts fetching p0.png", func() bool {
			return e.site.hit("p0.png") >= 1
		})

		// Release the new worker and wait for it to finish normally.
		e.site.gated.Store(false)
		close(e.site.gate)
		waitFor(t, "re-enqueued download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone
		})
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		events := snapshot(&rep)
		var initialDownloadingAfter, doneAfter int
		downloadingIdx, doneIdx := -1, -1
		for i := reloadIdx + 1; i < len(events); i++ {
			if events[i].ChapterID != e.chapter {
				continue
			}
			switch events[i].State {
			case store.DownloadDownloading:
				if events[i].Done == 0 && events[i].Total == 0 {
					initialDownloadingAfter++
				}
				if downloadingIdx < 0 {
					downloadingIdx = i
				}
			case store.DownloadDone:
				doneAfter++
				doneIdx = i
			}
		}
		if initialDownloadingAfter != 1 || doneAfter != 1 || downloadingIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("unexpected post-reload events for chapter %d: initialDownloading=%d done=%d (downloadingIdx=%d doneIdx=%d reloadIdx=%d events=%+v)",
				e.chapter, initialDownloadingAfter, doneAfter, downloadingIdx, doneIdx, reloadIdx, events)
		}
		if hits := e.site.hit("p0.png"); hits != 1 {
			t.Fatalf("p0.png hits = %d, want 1 (old worker cancelled before fetch, new worker fetched once)", hits)
		}
	})

	t.Run("CancelRunningConvergesToQueued", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)
		t.Cleanup(func() {
			e.site.gated.Store(false)
			select {
			case <-e.site.gate:
			default:
				close(e.site.gate)
			}
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		waitFor(t, "page request in flight", func() bool { return e.site.hit("p0.png") > 0 })

		// Cancel the running worker while its DB row remains (mirroring
		// downloadsAffected on source remap or CancelRunningDownloads when
		// another reference keeps the row). Pause first? No: call
		// CancelRunningDownloads so it invalidates activeGen and emits reload #1
		// while the DB row is still 'downloading', then pause so the requeued
		// row stays 'queued' once the worker settles.
		e.m.CancelRunningDownloads([]model.ChapterID{e.chapter})
		reloadAfterCancel := lastReloadIndex(snapshot(&rep))
		if reloadAfterCancel < 0 {
			t.Fatalf("missing reload event after CancelRunningDownloads: %+v", snapshot(&rep))
		}
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatalf("PauseDownloads: %v", err)
		}

		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadQueued) after cancel")
		}
		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		d, err := e.db.Download(e.ctx, e.chapter)
		if err != nil || d.State != store.DownloadQueued {
			t.Fatalf("DB download after cancel+requeue = %+v, %v; want queued", d, err)
		}
		events := snapshot(&rep)
		finalReloadIdx := lastReloadIndex(events)
		if finalReloadIdx <= reloadAfterCancel {
			t.Fatalf("no follow-up reload emitted after invalidated worker requeued row; reloadAfterCancel=%d finalReloadIdx=%d events=%+v", reloadAfterCancel, finalReloadIdx, events)
		}
	})

	t.Run("CancelBeforeWorkerLaunchConvergesToQueued", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)

		// Hold dispatch in afterStart (after StartDownload committed
		// 'downloading' to DB, before the worker goroutine is launched).
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetAfterDownloadStart(e.m, func(id model.ChapterID) {
			if id != e.chapter {
				return
			}
			once.Do(func() {
				close(entered)
				<-release
			})
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dispatch did not reach afterStart")
		}

		// Confirm DB is already 'downloading' when cancel/pause occurs.
		if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadDownloading {
			t.Fatalf("DB state while held in afterStart = %+v, %v; want downloading", d, err)
		}

		// CancelRunningDownloads invalidates activeGen and emits reload #1
		// while DB still shows 'downloading'; PauseDownloads then prevents
		// immediate re-dispatch after RequeueDownload.
		e.m.CancelRunningDownloads([]model.ChapterID{e.chapter})
		reloadAfterCancel := lastReloadIndex(snapshot(&rep))
		if reloadAfterCancel < 0 {
			t.Fatalf("missing reload event after CancelRunningDownloads: %+v", snapshot(&rep))
		}
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatalf("PauseDownloads: %v", err)
		}

		close(release)
		waitFor(t, "pre-launch cancel cleanup finishes", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		// DB must be back to queued with tries == 0 and zero page fetches.
		d, err := e.db.Download(e.ctx, e.chapter)
		if err != nil || d.State != store.DownloadQueued || d.Tries != 0 {
			t.Fatalf("DB download after pre-launch cancel+pause = %+v, %v; want queued tries=0", d, err)
		}
		if hits := e.site.hit("p0.png") + e.site.hit("p1.png"); hits != 0 {
			t.Fatalf("upstream page hits while paused = %d, want 0", hits)
		}

		// UI must have received a final refresh AFTER reloadAfterCancel so
		// clients converge to queued rather than staying stuck on downloading.
		events := snapshot(&rep)
		if states := rep.states(e.chapter); slices.Contains(states, store.DownloadDownloading) {
			t.Fatalf("unexpected DownloadDownloading emitted before worker launch: %+v", events)
		}
		finalReloadIdx := lastReloadIndex(events)
		if finalReloadIdx <= reloadAfterCancel {
			t.Fatalf("no final refresh emitted after pre-launch RequeueDownload(DownloadUpdated); reloadAfterCancel=%d finalReloadIdx=%d events=%+v", reloadAfterCancel, finalReloadIdx, events)
		}

		// Resume downloads and verify a legitimate new run is unaffected by
		// the old cancellation and broadcasts Downloading -> Done normally.
		markBeforeResume := len(events)
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		done := e.waitState(t, store.DownloadDone)
		if done.Tries != 1 {
			t.Fatalf("resumed download tries = %d, want 1", done.Tries)
		}
		waitFor(t, "resumed worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		postEvents := snapshot(&rep)[markBeforeResume:]
		downloadingIdx, doneIdx := -1, -1
		for i, ev := range postEvents {
			if ev.ChapterID != e.chapter {
				continue
			}
			if ev.State == store.DownloadDownloading && downloadingIdx < 0 {
				downloadingIdx = i
			}
			if ev.State == store.DownloadDone {
				doneIdx = i
			}
		}
		if downloadingIdx < 0 || doneIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("resumed legitimate task did not broadcast Downloading -> Done cleanly: downloadingIdx=%d doneIdx=%d postEvents=%+v", downloadingIdx, doneIdx, postEvents)
		}
	})

	t.Run("PauseBeforeWorkerLaunchConvergesToQueued", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		var rep reports
		e.m.OnDownload(rep.add)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetAfterDownloadStart(e.m, func(id model.ChapterID) {
			if id != e.chapter {
				return
			}
			once.Do(func() {
				close(entered)
				<-release
			})
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("dispatch did not reach afterStart")
		}
		if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadDownloading {
			t.Fatalf("DB state while held in afterStart = %+v, %v; want downloading", d, err)
		}

		// PauseDownloads cancels ctx without invalidating activeGen; releasing
		// afterStart must requeue in DB and emit DownloadQueued directly.
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatalf("PauseDownloads: %v", err)
		}
		close(release)
		waitFor(t, "pre-launch pause cleanup finishes", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		d, err := e.db.Download(e.ctx, e.chapter)
		if err != nil || d.State != store.DownloadQueued || d.Tries != 0 {
			t.Fatalf("DB download after pre-launch pause = %+v, %v; want queued tries=0", d, err)
		}
		events := snapshot(&rep)
		if len(events) == 0 || events[len(events)-1].ChapterID != e.chapter || events[len(events)-1].State != store.DownloadQueued {
			t.Fatalf("last notification after pre-launch pause = %+v, want ChapterID=%d State=queued", events, e.chapter)
		}
		if states := rep.states(e.chapter); slices.Contains(states, store.DownloadDownloading) {
			t.Fatalf("unexpected DownloadDownloading emitted before worker launch: %+v", events)
		}

		// Resume and verify the legitimate new task completes cleanly.
		markBeforeResume := len(events)
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		done := e.waitState(t, store.DownloadDone)
		if done.Tries != 1 {
			t.Fatalf("resumed download tries = %d, want 1", done.Tries)
		}
		waitFor(t, "resumed worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})
		postEvents := snapshot(&rep)[markBeforeResume:]
		downloadingIdx, doneIdx := -1, -1
		for i, ev := range postEvents {
			if ev.ChapterID != e.chapter {
				continue
			}
			if ev.State == store.DownloadDownloading && downloadingIdx < 0 {
				downloadingIdx = i
			}
			if ev.State == store.DownloadDone {
				doneIdx = i
			}
		}
		if downloadingIdx < 0 || doneIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("resumed legitimate task did not broadcast Downloading -> Done cleanly: downloadingIdx=%d doneIdx=%d postEvents=%+v", downloadingIdx, doneIdx, postEvents)
		}
	})

	t.Run("ReentrantCallbackNoDeadlock", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		var inCallback atomic.Bool
		var concurrent atomic.Bool
		var reentered atomic.Bool
		var reenterErr atomic.Value
		var reenterOnce sync.Once
		var rep reports

		e.m.OnDownload(func(p sources.DownloadProgress) {
			if !inCallback.CompareAndSwap(false, true) {
				concurrent.Store(true)
			}
			defer inCallback.Store(false)
			rep.add(p)
			if p.ChapterID == e.chapter && p.State == store.DownloadDone {
				reenterOnce.Do(func() {
					// Re-entrantly invoke Manager methods that broadcast
					// (CancelRunningDownloads and RemoveDownloads) from inside
					// OnDownload; must not self-deadlock on reportMu or dl.measure.
					e.m.CancelRunningDownloads([]model.ChapterID{e.chapter})
					if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, true); err != nil {
						reenterErr.Store(err)
					}
					reentered.Store(true)
				})
			}
		})

		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("enqueue = %d, %v", n, err)
		}
		waitFor(t, "reentrant callback completed", func() bool {
			return reentered.Load()
		})
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})
		if err, ok := reenterErr.Load().(error); ok && err != nil {
			t.Fatalf("reentrant RemoveDownloads failed: %v", err)
		}
		if concurrent.Load() {
			t.Fatal("OnDownload callback was invoked concurrently")
		}
		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download row after reentrant remove = %v, want ErrNotFound", err)
		}
		events := snapshot(&rep)
		doneIdx := -1
		for i, ev := range events {
			if ev.ChapterID == e.chapter && ev.State == store.DownloadDone {
				doneIdx = i
			}
		}
		if doneIdx < 0 || lastReloadIndex(events) <= doneIdx {
			t.Fatalf("expected reload queued by reentrant callback after DownloadDone; doneIdx=%d events=%+v", doneIdx, events)
		}

		// Close must return promptly without hanging.
		closed := make(chan struct{})
		go func() {
			e.m.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Manager.Close hung after reentrant OnDownload callback")
		}
	})

	t.Run("SpeculativeSettleQueuedReleasedBeforeReport", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, false)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		var rep reports
		e.m.OnDownload(rep.add)
		e.site.gated.Store(true)
		t.Cleanup(func() {
			e.site.gated.Store(false)
			select {
			case <-e.site.gate:
			default:
				close(e.site.gate)
			}
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadQueued {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatalf("SetDownloadAhead: %v", err)
		}
		waitFor(t, "page request in flight", func() bool { return e.site.hit("p0.png") > 0 })
		if err := e.m.PauseDownloads(); err != nil {
			t.Fatalf("PauseDownloads: %v", err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadQueued)")
		}

		// Confirm settle has committed queued while the reference still exists.
		if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadQueued {
			t.Fatalf("download before release = %+v, %v; want queued", d, err)
		}

		// Release the last speculative reference; migration 0037's
		// download_ahead_release trigger deletes the queued row.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatalf("SetDownloadAhead(release): %v", err)
		}
		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download after release = %v, want ErrNotFound", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after SetDownloadAhead release: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download after worker exit = %v, want ErrNotFound", err)
		}
		events := snapshot(&rep)
		assertNoChapterEventAfterReload(t, events, reloadIdx, e.chapter, store.DownloadQueued)
		if last := events[len(events)-1]; last.ChapterID != 0 {
			t.Fatalf("final event after release = %+v, want reload (ChapterID=0); events=%+v", last, events)
		}

		// Re-enqueuing the same chapter ID must run and broadcast normally.
		e.site.gated.Store(false)
		select {
		case <-e.site.gate:
		default:
			close(e.site.gate)
		}
		mark := len(snapshot(&rep))
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("re-enqueue = %d, %v", n, err)
		}
		if err := e.m.ResumeDownloads(); err != nil {
			t.Fatalf("ResumeDownloads: %v", err)
		}
		waitFor(t, "re-enqueued download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone && !sources.IsRunningDownload(e.m, e.chapter)
		})
		postEvents := snapshot(&rep)[mark:]
		downloadingIdx, doneIdx := -1, -1
		for i, ev := range postEvents {
			if ev.ChapterID != e.chapter {
				continue
			}
			if ev.State == store.DownloadDownloading && downloadingIdx < 0 {
				downloadingIdx = i
			}
			if ev.State == store.DownloadDone {
				doneIdx = i
			}
		}
		if downloadingIdx < 0 || doneIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("re-enqueued chapter did not broadcast Downloading -> Done cleanly: downloadingIdx=%d doneIdx=%d postEvents=%+v", downloadingIdx, doneIdx, postEvents)
		}
	})

	t.Run("SpeculativeSettleFailedReleasedBeforeReport", func(t *testing.T) {
		t.Parallel()
		e := newImageEnv(t, 2, true)
		e.cfg.DownloadRetries = []time.Duration{} // fail permanently on first error
		e.restart(t)
		u, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		var rep reports
		e.m.OnDownload(rep.add)

		var failWrite atomic.Bool
		failWrite.Store(true)
		sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
			if failWrite.Load() {
				return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: errors.New("synthetic write failure")}
			}
			return os.CreateTemp(dir, pattern)
		})

		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
			if p.ChapterID == e.chapter && p.State == store.DownloadFailed {
				once.Do(func() {
					close(blocked)
					<-release
				})
			}
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
			t.Fatalf("SetDownloadAhead: %v", err)
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach beforeReport(DownloadFailed)")
		}

		// Confirm settle has committed failed while the reference still exists.
		if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadFailed {
			t.Fatalf("download before release = %+v, %v; want failed", d, err)
		}

		// Release the last speculative reference; download_ahead_release deletes the failed row.
		if _, _, err := e.m.SetDownloadAhead(e.ctx, u.ID, 0, nil); err != nil {
			t.Fatalf("SetDownloadAhead(release): %v", err)
		}
		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download after release = %v, want ErrNotFound", err)
		}
		reloadIdx := lastReloadIndex(snapshot(&rep))
		if reloadIdx < 0 {
			t.Fatalf("missing reload event after SetDownloadAhead release: %+v", snapshot(&rep))
		}

		close(release)
		waitFor(t, "worker exits", func() bool {
			return !sources.IsRunningDownload(e.m, e.chapter)
		})

		if _, err := e.db.Download(e.ctx, e.chapter); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("download after worker exit = %v, want ErrNotFound", err)
		}
		events := snapshot(&rep)
		assertNoChapterEventAfterReload(t, events, reloadIdx, e.chapter, store.DownloadFailed)
		if last := events[len(events)-1]; last.ChapterID != 0 {
			t.Fatalf("final event after release = %+v, want reload (ChapterID=0); events=%+v", last, events)
		}

		// Re-enqueuing the same chapter ID must run and broadcast normally.
		failWrite.Store(false)
		mark := len(snapshot(&rep))
		if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil || n != 1 {
			t.Fatalf("re-enqueue = %d, %v", n, err)
		}
		waitFor(t, "re-enqueued download done", func() bool {
			d, err := e.db.Download(e.ctx, e.chapter)
			return err == nil && d.State == store.DownloadDone && !sources.IsRunningDownload(e.m, e.chapter)
		})
		postEvents := snapshot(&rep)[mark:]
		downloadingIdx, doneIdx := -1, -1
		for i, ev := range postEvents {
			if ev.ChapterID != e.chapter {
				continue
			}
			if ev.State == store.DownloadDownloading && downloadingIdx < 0 {
				downloadingIdx = i
			}
			if ev.State == store.DownloadDone {
				doneIdx = i
			}
		}
		if downloadingIdx < 0 || doneIdx < 0 || doneIdx <= downloadingIdx {
			t.Fatalf("re-enqueued chapter did not broadcast Downloading -> Done cleanly: downloadingIdx=%d doneIdx=%d postEvents=%+v", downloadingIdx, doneIdx, postEvents)
		}
	})

	t.Run("SpeculativeSettleSharedAndRetainedNotDeleted", func(t *testing.T) {
		t.Parallel()

		t.Run("shared_ref", func(t *testing.T) {
			t.Parallel()
			e := newImageEnv(t, 2, true)
			e.cfg.DownloadRetries = []time.Duration{}
			e.restart(t)
			alice, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
			if err != nil {
				t.Fatalf("CreateUser(alice): %v", err)
			}
			bob, err := e.db.CreateUser(e.ctx, "bob", model.RoleUser, "hash")
			if err != nil {
				t.Fatalf("CreateUser(bob): %v", err)
			}
			var rep reports
			e.m.OnDownload(rep.add)
			sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
				return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: errors.New("synthetic write failure")}
			})

			blocked := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
				if p.ChapterID == e.chapter && p.State == store.DownloadFailed {
					once.Do(func() {
						close(blocked)
						<-release
					})
				}
			})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})

			// Both alice and bob hold download_ahead on the chapter.
			if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
				t.Fatalf("SetDownloadAhead(alice): %v", err)
			}
			if _, _, err := e.m.SetDownloadAhead(e.ctx, bob.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
				t.Fatalf("SetDownloadAhead(bob): %v", err)
			}
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach beforeReport(DownloadFailed)")
			}

			// Alice releases her window while bob still holds a reference.
			if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, nil); err != nil {
				t.Fatalf("SetDownloadAhead(alice release): %v", err)
			}
			if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadFailed {
				t.Fatalf("shared download after alice release = %+v, %v; want failed", d, err)
			}

			close(release)
			waitFor(t, "worker exits", func() bool {
				return !sources.IsRunningDownload(e.m, e.chapter)
			})
			if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadFailed {
				t.Fatalf("shared download after worker exit = %+v, %v; want failed", d, err)
			}
			events := snapshot(&rep)
			sawFailed := false
			for _, ev := range events {
				if ev.ChapterID == e.chapter && ev.State == store.DownloadFailed {
					sawFailed = true
				}
			}
			if !sawFailed {
				t.Fatalf("expected DownloadFailed report for shared chapter, got %+v", events)
			}
		})

		t.Run("retained_download", func(t *testing.T) {
			t.Parallel()
			e := newImageEnv(t, 2, true)
			e.cfg.DownloadRetries = []time.Duration{}
			e.restart(t)
			alice, err := e.db.CreateUser(e.ctx, "alice", model.RoleUser, "hash")
			if err != nil {
				t.Fatalf("CreateUser(alice): %v", err)
			}
			var rep reports
			e.m.OnDownload(rep.add)
			sources.SetDownloadCreate(e.m, func(dir, pattern string) (*os.File, error) {
				return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: errors.New("synthetic write failure")}
			})

			blocked := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			sources.SetBeforeDownloadReport(e.m, func(p sources.DownloadProgress) {
				if p.ChapterID == e.chapter && p.State == store.DownloadFailed {
					once.Do(func() {
						close(blocked)
						<-release
					})
				}
			})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})

			if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, []store.DownloadChoice{{Chapter: e.chapter}}); err != nil {
				t.Fatalf("SetDownloadAhead(alice): %v", err)
			}
			// Promote the chapter to a kept download (retention = 2).
			if _, err := e.m.EnqueueKeptDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
				t.Fatalf("EnqueueKeptDownloads: %v", err)
			}
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach beforeReport(DownloadFailed)")
			}

			// Alice releases her window; retained row must NOT be deleted.
			if _, _, err := e.m.SetDownloadAhead(e.ctx, alice.ID, 0, nil); err != nil {
				t.Fatalf("SetDownloadAhead(alice release): %v", err)
			}
			if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadFailed {
				t.Fatalf("retained download after alice release = %+v, %v; want failed", d, err)
			}

			close(release)
			waitFor(t, "worker exits", func() bool {
				return !sources.IsRunningDownload(e.m, e.chapter)
			})
			if d, err := e.db.Download(e.ctx, e.chapter); err != nil || d.State != store.DownloadFailed {
				t.Fatalf("retained download after worker exit = %+v, %v; want failed", d, err)
			}
			events := snapshot(&rep)
			sawFailed := false
			for _, ev := range events {
				if ev.ChapterID == e.chapter && ev.State == store.DownloadFailed {
					sawFailed = true
				}
			}
			if !sawFailed {
				t.Fatalf("expected DownloadFailed report for retained chapter, got %+v", events)
			}
		})
	})
}

// The last image can be in transit when the user pauses. The chapter
// must remain resumable and must not count as an available file yet.
func TestPauseBeforeFinalPageKeepsPendingChapter(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, false)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	e.site.latency = func(file string) time.Duration {
		if file == "p2.png" {
			<-release
		}
		return 0
	}
	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); n != 1 || err != nil {
		t.Fatalf("enqueue: %d %v", n, err)
	}
	waitFor(t, "last image", func() bool { return e.site.hit("p2.png") > 0 })
	if err := e.m.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadQueued)
	unblock()
	q, err := e.m.Queue(e.ctx)
	if err != nil || len(q) != 1 || q[0].ChapterID != e.chapter || q[0].State != store.DownloadQueued {
		t.Fatalf("queue after pause: %+v %v", q, err)
	}
	if rows, _, err := e.db.CompletedDownloads(e.ctx, store.DownloadCursor{}, 10, 0); err != nil || len(rows) != 0 {
		t.Fatalf("incomplete download counted as available: %+v %v", rows, err)
	}
	if err := e.m.ResumeDownloads(); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, store.DownloadDone)
	if rows, _, err := e.db.CompletedDownloads(e.ctx, store.DownloadCursor{}, 10, 0); err != nil || len(rows) != 1 || rows[0].ChapterID != e.chapter {
		t.Fatalf("missing resumed file: %+v %v", rows, err)
	}
}

// At directory sync the archive has already been moved into its final
// location. This is past the last cancellation check on the commit path.
func TestPauseDuringCommitLeavesOneAvailableChapter(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 3, false)
	var paused atomic.Bool
	sources.SetDownloadDirSync(e.m, func(string) error {
		if err := e.m.PauseDownloads(); err != nil {
			t.Errorf("pause: %v", err)
		}
		paused.Store(true)
		return nil
	})
	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); n != 1 || err != nil {
		t.Fatalf("enqueue: %d %v", n, err)
	}
	d := e.waitState(t, store.DownloadDone)
	if !paused.Load() || !e.m.DownloadsPaused() {
		t.Fatal("download committed without the pause")
	}
	if q, err := e.m.Queue(e.ctx); err != nil || len(q) != 0 {
		t.Fatalf("phantom queue: %+v %v", q, err)
	}
	rows, _, err := e.db.CompletedDownloads(e.ctx, store.DownloadCursor{}, 10, 0)
	if err != nil || len(rows) != 1 || rows[0].ChapterID != e.chapter || !e.m.DownloadFileAvailable(d.File, d.Size) {
		t.Fatalf("committed chapter unavailable: %+v %v", rows, err)
	}
	if err := e.m.ResumeDownloads(); err != nil {
		t.Fatal(err)
	}
	if got := e.download(t); got.State != store.DownloadDone || got.File != d.File || got.Tries != d.Tries {
		t.Fatalf("resume replaced committed file: %+v", got)
	}
}
