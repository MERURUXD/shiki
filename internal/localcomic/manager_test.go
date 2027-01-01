package localcomic

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func managerDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "fiction.db"))
	return db, dir
}

func mustOpen(t *testing.T, db *store.DB, dir string, embedded bool, allowed ...string) *Manager {
	t.Helper()
	m, err := Open(db, dir, embedded, allowed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func TestManagerCatalog(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	path := t.TempDir()
	png := fixturePNG(t)
	putFixture(t, path, "Fiction/1/1.png", png)
	putFixture(t, path, "Fiction/1/2.png", png)
	m := mustOpen(t, db, dir, true)
	if m.SourceID() != 0 {
		t.Fatal("early source")
	}
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	src, err := db.Source(ctx, m.SourceID())
	if err != nil || src.Key != SourceKey || src.Kind != model.SourceForeign || src.PluginID != "" {
		t.Fatal(src, err)
	}
	scan := func() {
		t.Helper()
		var reported int
		res, e := m.Rescan(ctx, root.ID, func(d, _ int) { reported = d })
		if res.Books != 1 || reported != 1 || res.Failed != 0 || e != nil {
			t.Fatal(res, reported, e)
		}
	}
	scan()
	books, more, err := m.Browse(ctx, "fiCt", 1)
	if err != nil || more || len(books) != 1 {
		t.Fatal(books, more, err)
	}
	b := books[0]
	chapters, err := db.Chapters(ctx, b.ID)
	if err != nil || len(chapters) != 1 {
		t.Fatal(chapters, err)
	}
	c := chapters[0]
	if strings.Contains(b.URL+b.ThumbnailURL+c.URL, "Fiction") || c.PageCount != 2 {
		t.Fatal(b, c)
	}
	u, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	page, mark := 1, true
	if err = db.PatchChapterStates(ctx, u.ID, []model.ChapterID{c.ID}, store.StatePatch{LastPage: &page, Bookmarked: &mark}); err != nil {
		t.Fatal(err)
	}
	scan()
	putFixture(t, path, "Fiction/2.cbz", packFixture(t, map[string][]byte{"page.png": png}))
	scan()
	chapters, err = db.Chapters(ctx, b.ID)
	if err != nil || len(chapters) != 2 || chapters[1].ID != c.ID {
		t.Fatal(chapters, err)
	}
	m = mustOpen(t, db, dir, true)
	if st, e := os.Stat(filepath.Join(dir, "localcomic.json")); e != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
	if im, e := m.Cover(ctx, b.ID); e != nil || im.Size != int64(len(png)) {
		t.Fatal(im, e)
	}
	if im, e := m.PageImage(ctx, chapters[0].ID, 0); e != nil || im.Size != int64(len(png)) {
		t.Fatal(im, e)
	}
	for _, i := range []int{-1, 2} {
		if _, e := m.PageImage(ctx, c.ID, i); e == nil {
			t.Fatal("bad index accepted")
		}
	}
	putFixture(t, path, "Fiction/1/2.png", []byte("damaged"))
	putFixture(t, path, "Other/1.png", png)
	if res, e := m.Rescan(ctx, root.ID, nil); res.Books != 1 || res.Failed == 0 || e != nil {
		t.Fatal(res, e)
	}
	if n, e := m.PageCount(ctx, c.ID); n != 2 || e != nil {
		t.Fatal(n, e)
	}
	if err = m.Remove(root.ID); err != nil {
		t.Fatal(err)
	}
	m = mustOpen(t, db, dir, true)
	if _, err = m.PageImage(ctx, c.ID, 0); err == nil {
		t.Fatal("removed grant read")
	}
	if _, err = os.Stat(filepath.Join(path, "Fiction/1/1.png")); err != nil {
		t.Fatal(err)
	}
	putFixture(t, path, "Fiction/1/2.png", png)
	again, err := m.Add(path)
	if err != nil || again.ID != root.ID {
		t.Fatal(again, err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); res.Books != 2 || res.Failed != 0 || e != nil {
		t.Fatal(res, e)
	}
	if _, err = m.PageImage(ctx, c.ID, 0); err != nil {
		t.Fatal(err)
	}
	states, err := db.ChapterStates(ctx, u.ID, b.ID)
	if err != nil || !states[c.ID].Bookmarked || states[c.ID].LastPage != page {
		t.Fatal(states, err)
	}
}

func TestManagerAuthorization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	base := t.TempDir()
	path := filepath.Join(base, "shelf")
	putFixture(t, path, "Book/1.png", fixturePNG(t))
	m := mustOpen(t, db, dir, false, path)
	for _, p := range []string{base, filepath.Join(path, "Book"), path + "/."} {
		if _, err := m.Add(p); err == nil {
			t.Fatal("allowed non-exact path")
		}
	}
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Rescan(ctx, root.ID, nil); err != nil {
		t.Fatal(err)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatal(books, err)
	}
	b := books[0]
	chapters, err := db.Chapters(ctx, b.ID)
	if err != nil || len(chapters) != 1 {
		t.Fatal(chapters, err)
	}
	c := chapters[0]
	foreign, err := db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourceForeign, Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := db.AddBrowsedManga(ctx, foreign, []model.MangaInfo{b.MangaInfo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.SyncChaptersByURL(ctx, copied[0].ID, []model.ChapterInfo{c.ChapterInfo}); err != nil {
		t.Fatal(err)
	}
	cc, err := db.Chapters(ctx, copied[0].ID)
	if err != nil || len(cc) != 1 {
		t.Fatal(cc, err)
	}
	if _, err = m.Cover(ctx, copied[0].ID); err == nil {
		t.Fatal("foreign cover")
	}
	if _, err = m.PageImage(ctx, cc[0].ID, 0); err == nil {
		t.Fatal("foreign page")
	}
	denied := mustOpen(t, db, dir, false, base)
	if rows, _, e := denied.Browse(ctx, "", 1); e != nil || len(rows) != 0 || len(denied.Roots()) != 0 {
		t.Fatal(rows, e)
	}
	if _, err = denied.PageCount(ctx, c.ID); err == nil {
		t.Fatal("revoked by startup list")
	}
	saved := filepath.Join(base, "saved")
	if err = os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}
	if roots := m.Roots(); len(roots) != 1 || !roots[0].Offline || roots[0].Books != 1 {
		t.Fatal(roots)
	}
	if _, err = m.Rescan(ctx, root.ID, nil); !errors.Is(err, errRoot) {
		t.Fatal(err)
	}
	if err = os.Symlink(saved, path); err == nil {
		if _, err = m.Cover(ctx, b.ID); err == nil {
			t.Fatal("symlink accepted")
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	putFixture(t, path, "Book/1.png", fixturePNG(t))
	for _, mgr := range []*Manager{m, mustOpen(t, db, dir, true), mustOpen(t, db, dir, false, path)} {
		if _, err = mgr.PageImage(ctx, c.ID, 0); err == nil {
			t.Fatal("replacement read")
		}
		if _, err = mgr.Add(path); err == nil {
			t.Fatal("replacement authorized")
		}
	}
}

func TestManagerOverlap(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	m := mustOpen(t, db, dir, true)
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, sub, filepath.Dir(dir)} {
		if _, err := m.Add(p); err == nil {
			t.Fatal("overlap accepted")
		}
	}
}

func TestManagerOfflineRestartAndRevocation(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	ctx := t.Context()
	base := t.TempDir()
	path := filepath.Join(base, "Shelf")
	saved := filepath.Join(base, "Away")
	putFixture(t, path, "Story/1.png", fixturePNG(t))
	m := mustOpen(t, db, dir, false, path)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Rescan(ctx, root.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}
	m = mustOpen(t, db, dir, false, path)
	if roots := m.Roots(); len(roots) != 1 || !roots[0].Offline || roots[0].Books != 1 {
		t.Fatal(roots)
	}
	if err = os.Rename(saved, path); err != nil {
		t.Fatal(err)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatal(books, err)
	}
	if _, err = m.Cover(ctx, books[0].ID); err != nil {
		t.Fatal(err)
	}
	paused, resume := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, e := m.Rescan(ctx, root.ID, func(done, failed int) {
			if done == 0 {
				close(paused)
				<-resume
			}
		})
		result <- e
	}()
	select {
	case <-paused:
	case e := <-result:
		t.Fatalf("scan ended early: %v", e)
	}
	err = m.Remove(root.ID)
	close(resume)
	if e := <-result; err != nil || e == nil {
		t.Fatal(err, e)
	}
	if len(mustOpen(t, db, dir, false, path).Roots()) != 0 {
		t.Fatal("scan resurrected removed grant")
	}
}

func TestManagerPaginationAndDeletion(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	ctx := t.Context()
	path := t.TempDir()
	png := fixturePNG(t)
	for i := 1; i <= 51; i++ {
		putFixture(t, path, fmt.Sprintf("Series %d/1.png", i), png)
	}
	m := mustOpen(t, db, dir, true)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); res.Books != 51 || res.Failed != 0 || e != nil {
		t.Fatal(res, e)
	}
	first, more, err := m.Browse(ctx, "series", 1)
	if err != nil || !more || len(first) != 50 || first[1].Title != "Series 2" {
		t.Fatal(len(first), more, err)
	}
	last, more, err := m.Browse(ctx, "series", 2)
	if err != nil || more || len(last) != 1 || last[0].Title != "Series 51" {
		t.Fatal(last, more, err)
	}
	if err = os.Remove(filepath.Join(path, "Series 51/1.png")); err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); res.Books != 50 || res.Failed != 0 || e != nil {
		t.Fatal(res, e)
	}
	if rows, more, e := m.Browse(ctx, "series", 1); e != nil || more || len(rows) != 50 {
		t.Fatal(len(rows), more, e)
	}
	if _, err = db.Manga(ctx, last[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestManagerIncrementalAcrossRoots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	m := mustOpen(t, db, dir, true)
	a, b := t.TempDir(), t.TempDir()
	png := fixturePNG(t)
	var first Root
	for _, path := range []string{a, b} {
		putFixture(t, path, "Story/1.png", png)
		r, err := m.Add(path)
		if err != nil {
			t.Fatal(err)
		}
		if path == a {
			first = r
		}
		if res, e := m.Rescan(ctx, r.ID, nil); res.Books != 1 || res.Failed != 0 || e != nil {
			t.Fatal(res, e)
		}
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 2 || books[0].ID == books[1].ID || books[0].SourceID != books[1].SourceID {
		t.Fatal(books, err)
	}
	for _, book := range books {
		if err = db.UpdateMangaDetails(ctx, book.ID, model.MangaInfo{Title: "Edited"}); err != nil {
			t.Fatal(err)
		}
	}
	m = mustOpen(t, db, dir, true)
	if res, e := m.Rescan(ctx, first.ID, nil); res.Books != 1 || res.Failed != 0 || e != nil {
		t.Fatal(res, e)
	}
	for _, book := range books {
		if row, e := db.Manga(ctx, book.ID); e != nil || row.Title != "Edited" {
			t.Fatal("unchanged book rewritten", row, e)
		}
	}
	putFixture(t, a, "Story/ComicInfo.xml", []byte("<ComicInfo><Series>New</Series></ComicInfo>"))
	if res, e := m.Rescan(ctx, first.ID, nil); res.Books != 1 || res.Failed != 0 || e != nil {
		t.Fatal(res, e)
	}
	if rows, _, e := m.Browse(ctx, "New", 1); e != nil || len(rows) != 1 || rows[0].Title != "New" {
		t.Fatal(rows, e)
	}
}

func TestManagerConfirmedRemoval(t *testing.T) {
	t.Parallel()
	for _, removed := range []string{"Story", "Story/1"} {
		t.Run(removed, func(t *testing.T) {
			ctx := t.Context()
			db, dir := managerDB(t)
			user, err := db.EnsureLocalUser(ctx)
			if err != nil {
				t.Fatal(err)
			}
			path := t.TempDir()
			putFixture(t, path, "Story/1/1.png", fixturePNG(t))
			m := mustOpen(t, db, dir, true)
			root, err := m.Add(path)
			if err != nil {
				t.Fatal(err)
			}
			scan := func(want int) {
				t.Helper()
				if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != want || res.Failed != 0 {
					t.Fatal(res, e)
				}
			}
			scan(1)
			rows, _, err := m.Browse(ctx, "", 1)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			mid := rows[0].ID
			if err = db.AddToLibrary(ctx, user.ID, mid); err != nil {
				t.Fatal(err)
			}
			chapters, err := db.Chapters(ctx, mid)
			if err != nil || len(chapters) != 1 {
				t.Fatal(chapters, err)
			}
			cid := chapters[0].ID
			mark := true
			if err = db.PatchChapterStates(ctx, user.ID, []model.ChapterID{cid}, store.StatePatch{Read: &mark, Bookmarked: &mark}); err != nil {
				t.Fatal(err)
			}
			check := func(missing bool) {
				t.Helper()
				c, e := db.Chapter(ctx, cid)
				if e != nil || c.MangaID != mid || c.MissingSince.IsZero() == missing {
					t.Fatalf("want missing=%v, chapter=%+v err=%v", missing, c, e)
				}
				v, e := db.MangaView(ctx, user.ID, mid)
				if e != nil || !v.InLibrary || !v.States[cid].Read || !v.States[cid].Bookmarked {
					t.Fatalf("lost library or state: %+v %v", v, e)
				}
			}
			target := filepath.Join(path, removed)
			saved := filepath.Join(t.TempDir(), "saved")
			if err = os.Rename(target, saved); err != nil {
				t.Fatal(err)
			}
			offline := filepath.Join(t.TempDir(), "offline")
			if err = os.Rename(path, offline); err != nil {
				t.Fatal(err)
			}
			if _, err = m.Rescan(ctx, root.ID, nil); !errors.Is(err, errRoot) {
				t.Fatal(err)
			}
			check(false)
			if err = os.Rename(offline, path); err != nil {
				t.Fatal(err)
			}
			putFixture(t, path, "bad.cbz", []byte("broken"))
			if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Failed == 0 {
				t.Fatal(res, e)
			}
			check(false)
			if err = os.Remove(filepath.Join(path, "bad.cbz")); err != nil {
				t.Fatal(err)
			}
			scan(0)
			check(true)
			if err = os.Rename(saved, target); err != nil {
				t.Fatal(err)
			}
			scan(1)
			check(false)
			if _, err = m.PageImage(ctx, cid, 0); err != nil {
				t.Fatal(err)
			}
			if err = os.Rename(target, saved); err != nil {
				t.Fatal(err)
			}
			_, err = m.Rescan(ctx, root.ID, func(int, int) {
				if e := m.Remove(root.ID); e != nil {
					t.Fatal(e)
				}
			})
			if !errors.Is(err, errRoot) {
				t.Fatal(err)
			}
			check(true)
		})
	}
}

func TestManagerReadErrorClassification(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	base := t.TempDir()
	path := filepath.Join(base, "Shelf")
	png := fixturePNG(t)
	putFixture(t, path, "FictionalBook/Ch01/1.png", png)

	m := mustOpen(t, db, dir, true)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	mid := books[0].ID
	chapters, err := db.Chapters(ctx, mid)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters: %+v %v", chapters, err)
	}
	cid := chapters[0].ID

	// Out-of-range page indices must return model.ErrNotFound.
	for _, idx := range []int{-1, 1, 99} {
		if _, err := m.PageImage(ctx, cid, idx); !errors.Is(err, model.ErrNotFound) {
			t.Errorf("PageImage(index=%d) = %v, want model.ErrNotFound", idx, err)
		}
	}

	// Offline root must return errRoot, not model.ErrNotFound.
	offline := filepath.Join(base, "Offline")
	if err := os.Rename(path, offline); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PageCount(ctx, cid); !errors.Is(err, errRoot) || errors.Is(err, model.ErrNotFound) {
		t.Errorf("offline PageCount = %v, want errRoot (not ErrNotFound)", err)
	}
	if _, err := m.PageImage(ctx, cid, 0); !errors.Is(err, errRoot) || errors.Is(err, model.ErrNotFound) {
		t.Errorf("offline PageImage = %v, want errRoot (not ErrNotFound)", err)
	}
	if _, err := m.Cover(ctx, mid); !errors.Is(err, errRoot) || errors.Is(err, model.ErrNotFound) {
		t.Errorf("offline Cover = %v, want errRoot (not ErrNotFound)", err)
	}
	if err := os.Rename(offline, path); err != nil {
		t.Fatal(err)
	}

	// Unreadable/corrupted file before rescan must remain errInvalid (not ErrNotFound).
	if err := os.WriteFile(filepath.Join(path, "FictionalBook/Ch01/1.png"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PageImage(ctx, cid, 0); !errors.Is(err, errInvalid) || errors.Is(err, model.ErrNotFound) {
		t.Errorf("corrupt PageImage = %v, want errInvalid (not ErrNotFound)", err)
	}
	if err := os.WriteFile(filepath.Join(path, "FictionalBook/Ch01/1.png"), png, 0600); err != nil {
		t.Fatal(err)
	}

	// Deleted chapter after rescan (MissingSince set) must return model.ErrNotFound.
	if err := os.RemoveAll(filepath.Join(path, "FictionalBook/Ch01")); err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 0 || res.Failed != 0 {
		t.Fatalf("rescan after removal: res=%+v err=%v", res, e)
	}
	if _, err := m.PageCount(ctx, cid); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("missing chapter PageCount = %v, want model.ErrNotFound", err)
	}
	if _, err := m.PageImage(ctx, cid, 0); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("missing chapter PageImage = %v, want model.ErrNotFound", err)
	}
	if _, err := m.Cover(ctx, mid); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("missing book Cover = %v, want model.ErrNotFound", err)
	}
}

func TestManagerRescanCancelCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	path := t.TempDir()
	png := fixturePNG(t)
	putFixture(t, path, "Alpha/1.png", png)
	putFixture(t, path, "Beta/1.png", png)
	m := mustOpen(t, db, dir, true)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	res, err := m.Rescan(scanCtx, root.ID, func(d, _ int) {
		if d == 1 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || res.Books != 1 || res.Failed != 0 || !res.Changed {
		t.Fatalf("want context.Canceled with Changed=true after 1 book, got res=%+v err=%v", res, err)
	}
	// Reopen manager to ensure the checkpoint was durably persisted to localcomic.json.
	m = mustOpen(t, db, dir, true)
	books, more, err := m.Browse(ctx, "", 1)
	if err != nil || more || len(books) != 1 {
		t.Fatalf("want 1 persisted book after cancel, got len=%d more=%v err=%v", len(books), more, err)
	}
	if im, err := m.Cover(ctx, books[0].ID); err != nil || im.Size != int64(len(png)) {
		t.Fatalf("cover unreadable after cancel checkpoint: im=%+v err=%v", im, err)
	}
	chapters, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters=%+v err=%v", chapters, err)
	}
	if n, err := m.PageCount(ctx, chapters[0].ID); err != nil || n != 1 {
		t.Fatalf("page count unreadable after cancel checkpoint: n=%d err=%v", n, err)
	}
}

func TestManagerRescanReconcilesSQLiteOrphans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	path := t.TempDir()
	png := fixturePNG(t)
	putFixture(t, path, "Keep/1.png", png)
	putFixture(t, path, "Gone/1.png", png)
	m := mustOpen(t, db, dir, true)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 2 || res.Failed != 0 {
		t.Fatalf("initial scan: res=%+v err=%v", res, e)
	}
	addOrphan := func(name string) model.ChapterID {
		t.Helper()
		url := key(root.ID, name)
		rows, err := db.AddBrowsedManga(ctx, m.SourceID(), []model.MangaInfo{{URL: url, Title: name}})
		if err != nil {
			t.Fatal(err)
		}
		chURL := key(url, name)
		if _, err := db.SyncChaptersByURL(ctx, rows[0].ID, []model.ChapterInfo{{URL: chURL, Name: "1", Number: 1}}); err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, rows[0].ID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("orphan chapters=%+v err=%v", chs, err)
		}
		return chs[0].ID
	}
	// Simulate an offline second root: its books must remain active when root1 reconciles.
	offlineBase := t.TempDir()
	path2 := filepath.Join(offlineBase, "disk2")
	putFixture(t, path2, "OfflineBook/1.png", png)
	root2, err := m.Add(path2)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root2.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("scan root2: res=%+v err=%v", res, e)
	}
	offlineBooks, _, err := m.Browse(ctx, "OfflineBook", 1)
	if err != nil || len(offlineBooks) != 1 {
		t.Fatalf("browse OfflineBook: %+v %v", offlineBooks, err)
	}
	offlineChs, err := db.Chapters(ctx, offlineBooks[0].ID)
	if err != nil || len(offlineChs) != 1 {
		t.Fatalf("offline chapters: %+v %v", offlineChs, err)
	}
	if err := os.Rename(path2, filepath.Join(offlineBase, "unmounted")); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash-only SQLite orphan that was never written to localcomic.json.
	orphan1 := addOrphan("CrashedBeforeIndex")
	if err := os.RemoveAll(filepath.Join(path, "Gone")); err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("reconcile scan: res=%+v err=%v", res, e)
	}
	c1, err := db.Chapter(ctx, orphan1)
	if err != nil || c1.MissingSince.IsZero() {
		t.Fatalf("want orphan1 marked missing, got chapter=%+v err=%v", c1, err)
	}
	offlineCh, err := db.Chapter(ctx, offlineChs[0].ID)
	if err != nil || !offlineCh.MissingSince.IsZero() {
		t.Fatalf("offline root chapter falsely marked missing: %+v err=%v", offlineCh, err)
	}
	// Even when localcomic.json has no changes (old.Books == next.Books), a full
	// rescan must still reconcile and mark SQLite-only orphans as missing.
	orphan2 := addOrphan("CrashedUnchangedIndex")
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("unchanged-index reconcile scan: res=%+v err=%v", res, e)
	}
	c2, err := db.Chapter(ctx, orphan2)
	if err != nil || c2.MissingSince.IsZero() {
		t.Fatalf("want orphan2 marked missing, got chapter=%+v err=%v", c2, err)
	}
	// Repeated full rescan is idempotent and preserves existing missing timestamps.
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("idempotent scan: res=%+v err=%v", res, e)
	}
	c2After, err := db.Chapter(ctx, orphan2)
	if err != nil || !c2After.MissingSince.Equal(c2.MissingSince) {
		t.Fatalf("missing timestamp changed on idempotent rescan: before=%v after=%v err=%v", c2.MissingSince, c2After.MissingSince, err)
	}
	books, _, err := m.Browse(ctx, "Keep", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("keep book missing: books=%+v err=%v", books, err)
	}
	keepChs, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(keepChs) != 1 || !keepChs[0].MissingSince.IsZero() {
		t.Fatalf("keep chapter should stay active: chs=%+v err=%v", keepChs, err)
	}
}

func TestManagerRemoveMarksMissingAndRestores(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	user, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pathA, pathB := t.TempDir(), t.TempDir()
	png := fixturePNG(t)
	putFixture(t, pathA, "StoryA/1.png", png)
	putFixture(t, pathB, "StoryB/1.png", png)
	m := mustOpen(t, db, dir, true)
	rootA, err := m.Add(pathA)
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := m.Add(pathB)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, rootA.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("scan A: res=%+v err=%v", res, e)
	}
	if res, e := m.Rescan(ctx, rootB.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("scan B: res=%+v err=%v", res, e)
	}
	booksA, _, err := m.Browse(ctx, "StoryA", 1)
	if err != nil || len(booksA) != 1 {
		t.Fatalf("browse A: %+v %v", booksA, err)
	}
	booksB, _, err := m.Browse(ctx, "StoryB", 1)
	if err != nil || len(booksB) != 1 {
		t.Fatalf("browse B: %+v %v", booksB, err)
	}
	midA, midB := booksA[0].ID, booksB[0].ID
	chsA, err := db.Chapters(ctx, midA)
	if err != nil || len(chsA) != 1 {
		t.Fatalf("chapters A: %+v %v", chsA, err)
	}
	chsB, err := db.Chapters(ctx, midB)
	if err != nil || len(chsB) != 1 {
		t.Fatalf("chapters B: %+v %v", chsB, err)
	}
	cidA, cidB := chsA[0].ID, chsB[0].ID
	if err := db.AddToLibrary(ctx, user.ID, midA); err != nil {
		t.Fatal(err)
	}
	mark := true
	if err := db.PatchChapterStates(ctx, user.ID, []model.ChapterID{cidA}, store.StatePatch{Read: &mark, Bookmarked: &mark}); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(rootA.ID); err != nil {
		t.Fatal(err)
	}
	cA, err := db.Chapter(ctx, cidA)
	if err != nil || cA.MissingSince.IsZero() {
		t.Fatalf("want StoryA chapter marked missing after Remove(rootA), got %+v err=%v", cA, err)
	}
	if _, err := m.Cover(ctx, midA); err == nil {
		t.Fatal("want StoryA cover unreadable after Remove(rootA)")
	}
	cB, err := db.Chapter(ctx, cidB)
	if err != nil || !cB.MissingSince.IsZero() {
		t.Fatalf("want StoryB chapter still active after Remove(rootA), got %+v err=%v", cB, err)
	}
	if im, err := m.Cover(ctx, midB); err != nil || im.Size != int64(len(png)) {
		t.Fatalf("want StoryB cover still readable, got im=%+v err=%v", im, err)
	}
	// Re-add rootA and rescan: chapters should be restored and reading state preserved.
	againA, err := m.Add(pathA)
	if err != nil || againA.ID != rootA.ID {
		t.Fatalf("re-add rootA: %+v %v", againA, err)
	}
	if res, e := m.Rescan(ctx, rootA.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan A: res=%+v err=%v", res, e)
	}
	cA, err = db.Chapter(ctx, cidA)
	if err != nil || !cA.MissingSince.IsZero() {
		t.Fatalf("want StoryA chapter restored after re-add+rescan, got %+v err=%v", cA, err)
	}
	if _, err := m.PageImage(ctx, cidA, 0); err != nil {
		t.Fatalf("want StoryA page readable after restore, got %v", err)
	}
	v, err := db.MangaView(ctx, user.ID, midA)
	if err != nil || !v.InLibrary || !v.States[cidA].Read || !v.States[cidA].Bookmarked {
		t.Fatalf("lost library or reading state after restore: %+v %v", v, err)
	}
}

func TestManagerRemoveSerializedWithRescan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	pathA, pathB := t.TempDir(), t.TempDir()
	png := fixturePNG(t)
	putFixture(t, pathA, "StoryA/1.png", png)
	putFixture(t, pathB, "StoryB/1.png", png)
	m := mustOpen(t, db, dir, true)
	rootA, err := m.Add(pathA)
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := m.Add(pathB)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, rootA.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("scan A: res=%+v err=%v", res, e)
	}
	booksA, _, err := m.Browse(ctx, "StoryA", 1)
	if err != nil || len(booksA) != 1 {
		t.Fatalf("browse A: %+v %v", booksA, err)
	}
	chsA, err := db.Chapters(ctx, booksA[0].ID)
	if err != nil || len(chsA) != 1 {
		t.Fatalf("chapters A: %+v %v", chsA, err)
	}
	cidA := chsA[0].ID

	var once sync.Once
	if res, e := m.Rescan(ctx, rootB.ID, func(done, _ int) {
		if done == 1 {
			once.Do(func() {
				if e := m.Remove(rootA.ID); e != nil {
					t.Errorf("Remove(rootA): %v", e)
				}
			})
		}
	}); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("scan B: res=%+v err=%v", res, e)
	}
	cA, err := db.Chapter(ctx, cidA)
	if err != nil || cA.MissingSince.IsZero() {
		t.Fatalf("want StoryA chapter marked missing after Remove(rootA), got %+v err=%v", cA, err)
	}
	booksB, _, err := m.Browse(ctx, "StoryB", 1)
	if err != nil || len(booksB) != 1 {
		t.Fatalf("browse B: %+v %v", booksB, err)
	}
	chsB, err := db.Chapters(ctx, booksB[0].ID)
	if err != nil || len(chsB) != 1 {
		t.Fatalf("chapters B: %+v %v", chsB, err)
	}
	if !chsB[0].MissingSince.IsZero() {
		t.Fatalf("want StoryB chapter active after concurrent Remove(rootA), got MissingSince=%v", chsB[0].MissingSince)
	}
	if res, e := m.Rescan(ctx, rootB.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("second scan B: res=%+v err=%v", res, e)
	}
	cB, err := db.Chapter(ctx, chsB[0].ID)
	if err != nil || !cB.MissingSince.IsZero() {
		t.Fatalf("want StoryB chapter still active after second Rescan(B), got %+v err=%v", cB, err)
	}
	if _, err := m.PageImage(ctx, cB.ID, 0); err != nil {
		t.Fatalf("want StoryB page readable, got %v", err)
	}
}

func TestManagerRescanFastPathHealsMissingChapters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	path := t.TempDir()
	png := fixturePNG(t)
	putFixture(t, path, "Story/1.png", png)
	m := mustOpen(t, db, dir, true)
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("initial scan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "Story", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	mid := books[0].ID
	row, err := db.Manga(ctx, mid)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MarkLocalBooksMissing(ctx, map[string]model.MangaID{row.URL: mid}); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, mid)
	if err != nil || len(chs) != 1 || chs[0].MissingSince.IsZero() {
		t.Fatalf("want chapter marked missing before heal, got %+v err=%v", chs, err)
	}
	// Files on disk are untouched (same fingerprint), yet Rescan must skip the
	// fast path and re-sync to clear the erroneous missing_since timestamp.
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("healing scan: res=%+v err=%v", res, e)
	}
	c, err := db.Chapter(ctx, chs[0].ID)
	if err != nil || !c.MissingSince.IsZero() {
		t.Fatalf("want chapter healed after Rescan, got %+v err=%v", c, err)
	}
	if _, err := m.PageImage(ctx, c.ID, 0); err != nil {
		t.Fatalf("want healed chapter readable, got %v", err)
	}
}

func syntheticPNG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 7) & 0xff), G: uint8((y * 13) & 0xff), B: uint8((x + y) & 0xff), A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func syntheticJPEG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 5) & 0xff), G: uint8((y * 11) & 0xff), B: uint8(((x ^ y) * 3) & 0xff), A: 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 75}); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func syntheticGIF(tb testing.TB, w, h int) []byte {
	tb.Helper()
	palette := color.Palette{color.Black, color.White, color.RGBA{R: 200, G: 80, B: 40, A: 255}}
	img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
	for y := range h {
		for x := range w {
			img.SetColorIndex(x, y, uint8((x+y)%len(palette)))
		}
	}
	var b bytes.Buffer
	if err := gif.Encode(&b, img, nil); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func syntheticCBZ(tb testing.TB, pages int, ext string, imgData []byte) []byte {
	tb.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for i := range pages {
		hdr := &zip.FileHeader{
			Name:   fmt.Sprintf("%04d.%s", i+1, ext),
			Method: zip.Store,
		}
		f, err := w.CreateHeader(hdr)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := f.Write(imgData); err != nil {
			tb.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func TestManagerCBZPageReadAvoidsRedundantIndexAndFullDecode(t *testing.T) {
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()
	jpg := syntheticJPEG(t, 400, 600)
	cbz := syntheticCBZ(t, 50, "jpg", jpg)
	putFixture(t, rootDir, "FictionalSeries/Vol01.cbz", cbz)

	m := mustOpen(t, db, dir, true)
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	chs, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters: %+v %v", chs, err)
	}
	cid := chs[0].ID

	// Warm first read of page 0.
	im, err := m.PageImage(ctx, cid, 0)
	if err != nil {
		t.Fatal(err)
	}
	firstBytes, err := io.ReadAll(im.Body)
	im.Close()
	if err != nil || !bytes.Equal(firstBytes, jpg) {
		t.Fatalf("first read mismatch: err=%v len=%d want=%d", err, len(firstBytes), len(jpg))
	}
	if got := m.cache.archiveOpens.Load(); got != 1 {
		t.Fatalf("want 1 archive open after first read, got %d", got)
	}
	if got := m.cache.fullDecodes.Load(); got != 1 {
		t.Fatalf("want 1 full decode after first read, got %d", got)
	}

	// Second read of the same unchanged CBZ page must reuse the cached archive
	// index and skip full pixel decoding, keeping heap allocations far below the
	// ~360KB decoded YCbCr frame + 50-entry ZIP central directory overhead.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const reps = 5
	for range reps {
		im, err := m.PageImage(ctx, cid, 0)
		if err != nil {
			t.Fatal(err)
		}
		im.Close()
	}
	runtime.ReadMemStats(&after)
	bytesPerRead := (after.TotalAlloc - before.TotalAlloc) / reps
	// Decoded 400x600 YCbCr alone is ~360KB; cached read should be well under 150KB.
	if bytesPerRead > 150<<10 {
		t.Fatalf("repeated CBZ page read allocated %d B/read (want <= %d B/read); archive index or full pixel decode is not cached", bytesPerRead, 150<<10)
	}
	if got := m.cache.archiveOpens.Load(); got != 1 {
		t.Fatalf("want archive open count unchanged at 1 on cache hits, got %d", got)
	}
	if got := m.cache.fullDecodes.Load(); got != 1 {
		t.Fatalf("want full decode count unchanged at 1 on cache hits, got %d", got)
	}
}

func syntheticWebP() []byte {
	// Minimal valid 1x1 lossless VP8L WebP (34 bytes: RIFF header + 26-byte payload).
	return []byte{
		'R', 'I', 'F', 'F', 0x1a, 0x00, 0x00, 0x00,
		'W', 'E', 'B', 'P', 'V', 'P', '8', 'L',
		0x0e, 0x00, 0x00, 0x00,
		0x2f, 0x00, 0x00, 0x00, 0x00, 0x07, 0x10, 0x11,
		0x11, 0x88, 0x88, 0xfe, 0x07, 0x00,
	}
}

func TestManagerReadCacheEquivalenceAndSecurity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()

	pngBytes := syntheticPNG(t, 12, 16)
	loosePNG := syntheticPNG(t, 14, 18)
	jpgBytes := syntheticJPEG(t, 24, 32)
	gifBytes := syntheticGIF(t, 12, 16)
	webpBytes := syntheticWebP()

	cbz := packFixture(t, map[string][]byte{
		"01.png":  pngBytes,
		"02.jpg":  jpgBytes,
		"03.gif":  gifBytes,
		"04.webp": webpBytes,
	})
	putFixture(t, rootDir, "MultiFormat/Ch01.cbz", cbz)
	putFixture(t, rootDir, "LooseSeries/Ch01/01.png", loosePNG)
	putFixture(t, rootDir, "LooseSeries/Ch01/02.jpg", jpgBytes)

	m := mustOpen(t, db, dir, true)
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 2 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 2 {
		t.Fatalf("browse: %+v %v", books, err)
	}

	var cbzBook, looseBook model.Manga
	for _, b := range books {
		switch b.Title {
		case "MultiFormat":
			cbzBook = b
		case "LooseSeries":
			looseBook = b
		}
	}
	cbzChs, err := db.Chapters(ctx, cbzBook.ID)
	if err != nil || len(cbzChs) != 1 {
		t.Fatalf("cbz chapters: %+v %v", cbzChs, err)
	}
	looseChs, err := db.Chapters(ctx, looseBook.ID)
	if err != nil || len(looseChs) != 1 {
		t.Fatalf("loose chapters: %+v %v", looseChs, err)
	}

	wantCBZ := []struct {
		data []byte
		mime string
	}{
		{pngBytes, "image/png"},
		{jpgBytes, "image/jpeg"},
		{gifBytes, "image/gif"},
		{webpBytes, "image/webp"},
	}

	readAll := func(cid model.ChapterID, idx int) ([]byte, string, string) {
		t.Helper()
		im, err := m.PageImage(ctx, cid, idx)
		if err != nil {
			t.Fatalf("PageImage(%d, %d): %v", cid, idx, err)
		}
		data, err := io.ReadAll(im.Body)
		im.Close()
		if err != nil {
			t.Fatal(err)
		}
		return data, im.ContentType, im.ETag
	}

	// Verify byte, ContentType, and ETag equivalence across cold and warm reads for all 4 formats.
	for i, w := range wantCBZ {
		b1, ct1, et1 := readAll(cbzChs[0].ID, i)
		b2, ct2, et2 := readAll(cbzChs[0].ID, i)
		if !bytes.Equal(b1, w.data) || !bytes.Equal(b2, w.data) {
			t.Fatalf("page %d bytes mismatch", i)
		}
		if ct1 != w.mime || ct2 != w.mime {
			t.Fatalf("page %d content-type cold=%q warm=%q want=%q", i, ct1, ct2, w.mime)
		}
		if et1 == "" || et1 != et2 {
			t.Fatalf("page %d etag cold=%q warm=%q", i, et1, et2)
		}
	}
	if got := m.cache.archiveOpens.Load(); got != 1 {
		t.Fatalf("want 1 archive open across all 4 CBZ pages, got %d", got)
	}
	if got := m.cache.fullDecodes.Load(); got != 4 {
		t.Fatalf("want 4 full decodes across 4 unique CBZ pages, got %d", got)
	}

	// Cover read for CBZ book reuses the already-cached archive and verified page 0.
	cov, err := m.Cover(ctx, cbzBook.ID)
	if err != nil {
		t.Fatal(err)
	}
	covBytes, err := io.ReadAll(cov.Body)
	cov.Close()
	if err != nil || !bytes.Equal(covBytes, pngBytes) {
		t.Fatalf("cover mismatch: err=%v len=%d", err, len(covBytes))
	}
	if got := m.cache.archiveOpens.Load(); got != 1 || m.cache.fullDecodes.Load() != 4 {
		t.Fatalf("cover read missed cache: opens=%d decodes=%d", m.cache.archiveOpens.Load(), m.cache.fullDecodes.Load())
	}

	// Loose image cold + warm read equivalence.
	lb1, lct1, let1 := readAll(looseChs[0].ID, 0)
	lb2, lct2, let2 := readAll(looseChs[0].ID, 0)
	if !bytes.Equal(lb1, loosePNG) || !bytes.Equal(lb2, loosePNG) || lct1 != "image/png" || lct2 != "image/png" || let1 != let2 {
		t.Fatalf("loose image mismatch: ct=%q/%q etag=%q/%q", lct1, lct2, let1, let2)
	}
	if got := m.cache.fullDecodes.Load(); got != 5 {
		t.Fatalf("want 5 full decodes after loose page warm hit, got %d", got)
	}

	// Security: overwriting a cached loose image in-place with same-length corrupted
	// bytes and preserving its mtime must still trigger full decode and return errInvalid.
	loosePath := filepath.Join(rootDir, "LooseSeries", "Ch01", "01.png")
	origStat, err := os.Stat(loosePath)
	if err != nil {
		t.Fatal(err)
	}
	sameLenCorrupt := append([]byte(nil), loosePNG...)
	for i := len(sameLenCorrupt) - 16; i < len(sameLenCorrupt); i++ {
		sameLenCorrupt[i] ^= 0xff
	}
	if err := os.WriteFile(loosePath, sameLenCorrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(loosePath, origStat.ModTime(), origStat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PageImage(ctx, looseChs[0].ID, 0); !errors.Is(err, errInvalid) {
		t.Fatalf("same-size same-mtime corrupted loose image = %v, want errInvalid", err)
	}

	// Security: replacing CBZ after scan with truncated image must fail with errInvalid and not cache.
	truncated := pngBytes[:len(pngBytes)-12]
	putFixture(t, rootDir, "MultiFormat/Ch01.cbz", packFixture(t, map[string][]byte{
		"01.png": truncated,
		"02.jpg": []byte("not-a-jpeg"),
	}))
	for _, idx := range []int{0, 1} {
		if _, err := m.PageImage(ctx, cbzChs[0].ID, idx); !errors.Is(err, errInvalid) {
			t.Fatalf("replaced invalid CBZ page %d = %v, want errInvalid", idx, err)
		}
		// Repeat to ensure failed decode was never added to verified set.
		if _, err := m.PageImage(ctx, cbzChs[0].ID, idx); !errors.Is(err, errInvalid) {
			t.Fatalf("repeated invalid CBZ page %d = %v, want errInvalid", idx, err)
		}
	}

	// Security: replacing CBZ with path-traversal entry must be rejected during re-indexing.
	putFixture(t, rootDir, "MultiFormat/Ch01.cbz", packFixture(t, map[string][]byte{
		"01.png":    pngBytes,
		"../escape": pngBytes,
	}))
	if _, err := m.PageImage(ctx, cbzChs[0].ID, 0); !errors.Is(err, errInvalid) {
		t.Fatalf("unsafe replacement archive = %v, want errInvalid", err)
	}

	// Replacing loose image with truncated/corrupt bytes must be rejected with errInvalid.
	putFixture(t, rootDir, "LooseSeries/Ch01/01.png", truncated)
	if _, err := m.PageImage(ctx, looseChs[0].ID, 0); !errors.Is(err, errInvalid) {
		t.Fatalf("corrupted loose image = %v, want errInvalid", err)
	}
	// Replacing loose image with a new valid PNG must serve the new content.
	newPNG := syntheticPNG(t, 20, 20)
	putFixture(t, rootDir, "LooseSeries/Ch01/01.png", newPNG)
	gotNew, gotCT, _ := readAll(looseChs[0].ID, 0)
	if !bytes.Equal(gotNew, newPNG) || gotCT != "image/png" {
		t.Fatalf("replaced valid loose image not served: len=%d want=%d ct=%q", len(gotNew), len(newPNG), gotCT)
	}
}

func TestManagerArchiveCacheEvictionAndClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()
	pngBytes := syntheticPNG(t, 8, 8)
	const totalArchives = archiveCacheLimit + 4
	for i := range totalArchives {
		putFixture(t, rootDir, fmt.Sprintf("Series/Ch%02d.cbz", i+1), packFixture(t, map[string][]byte{"1.png": pngBytes}))
	}
	m := mustOpen(t, db, dir, true)
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	chs, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(chs) != totalArchives {
		t.Fatalf("chapters: len=%d want=%d err=%v", len(chs), totalArchives, err)
	}
	for _, ch := range chs {
		im, err := m.PageImage(ctx, ch.ID, 0)
		if err != nil {
			t.Fatalf("PageImage(%d): %v", ch.ID, err)
		}
		im.Close()
	}
	m.cache.mu.Lock()
	cached := len(m.cache.archives)
	m.cache.mu.Unlock()
	if cached > archiveCacheLimit {
		t.Fatalf("archive cache exceeded limit: got %d > %d", cached, archiveCacheLimit)
	}
	// Close must be idempotent and release all cached entries.
	m.Close()
	m.Close()
	m.cache.mu.Lock()
	afterClose := len(m.cache.archives)
	afterVerified := len(m.cache.verified)
	m.cache.mu.Unlock()
	if afterClose != 0 || afterVerified != 0 {
		t.Fatalf("cache not empty after Close: archives=%d verified=%d", afterClose, afterVerified)
	}
	// Reading after Close still succeeds without repopulating the closed cache.
	im, err := m.PageImage(ctx, chs[0].ID, 0)
	if err != nil {
		t.Fatalf("PageImage after Close: %v", err)
	}
	im.Close()
	m.cache.mu.Lock()
	repop := len(m.cache.archives)
	m.cache.mu.Unlock()
	if repop != 0 {
		t.Fatalf("closed cache was repopulated: len=%d", repop)
	}
}

func TestManagerConcurrentReadRescanRemoveClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()
	jpg := syntheticJPEG(t, 64, 64)
	cbz := syntheticCBZ(t, 8, "jpg", jpg)
	putFixture(t, rootDir, "RaceSeries/Vol01.cbz", cbz)

	m := mustOpen(t, db, dir, true)
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	mid := books[0].ID
	chs, err := db.Chapters(ctx, mid)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters: %+v %v", chs, err)
	}
	cid := chs[0].ID

	var wg sync.WaitGroup
	// Concurrent page and cover readers.
	for worker := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				im, err := m.PageImage(ctx, cid, (id+i)%8)
				if err == nil {
					_, _ = io.ReadAll(im.Body)
					im.Close()
				}
				cov, err := m.Cover(ctx, mid)
				if err == nil {
					_, _ = io.ReadAll(cov.Body)
					cov.Close()
				}
			}
		}(worker)
	}
	// Concurrent rescan, remove, and close.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = m.Rescan(ctx, root.ID, nil)
		_ = m.Remove(root.ID)
		m.Close()
	}()
	wg.Wait()
}

func countOpenFDsForPath(target string) (int, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		resolvedTarget = target
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	count := 0
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err != nil {
			continue
		}
		if link == resolvedTarget || link == target {
			count++
		}
	}
	return count, true
}

func TestManagerArchiveIdleCloseReleasesHandle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()
	jpg := syntheticJPEG(t, 32, 32)
	cbz := syntheticCBZ(t, 4, "jpg", jpg)
	putFixture(t, rootDir, "IdleSeries/Vol01.cbz", cbz)
	cbzPath := filepath.Join(rootDir, "IdleSeries", "Vol01.cbz")

	m := mustOpen(t, db, dir, true)
	m.cache.idleTTL = 40 * time.Millisecond

	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	chs, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters: %+v %v", chs, err)
	}
	cid := chs[0].ID

	im, err := m.PageImage(ctx, cid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(im.Body); err != nil {
		im.Close()
		t.Fatal(err)
	}
	im.Close()

	var cachedFile *os.File
	m.cache.mu.Lock()
	for _, entry := range m.cache.archives {
		cachedFile = entry.archive.file
	}
	m.cache.mu.Unlock()
	if cachedFile == nil {
		t.Fatal("expected archive entry in cache right after PageImage")
	}
	if _, err := cachedFile.Stat(); err != nil {
		t.Fatalf("expected cached archive handle open before idle timeout: %v", err)
	}
	if fds, ok := countOpenFDsForPath(cbzPath); ok && fds == 0 {
		t.Fatalf("expected open fd for %s before idle timeout, got 0", cbzPath)
	}

	deadline := time.Now().Add(2 * time.Second)
	var probe [1]byte
	for {
		m.cache.mu.Lock()
		nArchives := len(m.cache.archives)
		nByPath := len(m.cache.byPath)
		m.cache.mu.Unlock()
		if nArchives == 0 && nByPath == 0 {
			_, err := cachedFile.ReadAt(probe[:], 0)
			if errors.Is(err, os.ErrClosed) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected cached archive handle closed after idle TTL, got err=%v", err)
			}
		} else if time.Now().After(deadline) {
			t.Fatalf("archive not evicted after idle TTL: archives=%d byPath=%d", nArchives, nByPath)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fds, ok := countOpenFDsForPath(cbzPath); ok && fds != 0 {
		t.Fatalf("expected 0 open fds for %s after idle timeout, got %d", cbzPath, fds)
	}

	// Reading again after idle eviction must transparently reopen the archive.
	im2, err := m.PageImage(ctx, cid, 1)
	if err != nil {
		t.Fatalf("PageImage after idle eviction: %v", err)
	}
	im2.Close()
	if got := m.cache.archiveOpens.Load(); got != 2 {
		t.Fatalf("want 2 archive opens after idle reopen, got %d", got)
	}
}

func TestManagerConcurrentPageImageAndRemoveLeavesNoRootCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Part 1: Deterministic reproduction of the exact window between m.mu.RUnlock()
	// and acquireArchive when Remove runs in between.
	t.Run("remove_between_unlock_and_read", func(t *testing.T) {
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		jpg := syntheticJPEG(t, 32, 32)
		cbz := syntheticCBZ(t, 4, "jpg", jpg)
		putFixture(t, rootDir, "RemovedSeries/Vol01.cbz", cbz)
		cbzPath := filepath.Join(rootDir, "RemovedSeries", "Vol01.cbz")

		m := mustOpen(t, db, dir, true)
		root, err := m.Add(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
			t.Fatalf("rescan: res=%+v err=%v", res, e)
		}
		books, _, err := m.Browse(ctx, "", 1)
		if err != nil || len(books) != 1 {
			t.Fatalf("browse: %+v %v", books, err)
		}
		chs, err := db.Chapters(ctx, books[0].ID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("chapters: %+v %v", chs, err)
		}

		// Simulate PageImage releasing m.mu.RLock() before calling readPage/acquireArchive.
		m.mu.RLock()
		rootID, r, pages, err := m.pages(ctx, chs[0].ID)
		if err != nil {
			m.mu.RUnlock()
			t.Fatal(err)
		}
		page := pages[0]
		m.mu.RUnlock()
		defer r.Close()

		// Remove executes while PageImage is in-flight after RUnlock.
		if err := m.Remove(root.ID); err != nil {
			t.Fatal(err)
		}

		im, err := m.readPage(ctx, rootID, r, page)
		if err != nil {
			t.Fatalf("in-flight readPage after Remove failed: %v", err)
		}
		im.Close()

		m.cache.mu.Lock()
		for k := range m.cache.archives {
			if k.rootID == root.ID {
				m.cache.mu.Unlock()
				t.Fatalf("found cached archive for removed root %q", root.ID)
			}
		}
		for pk := range m.cache.byPath {
			if pk.rootID == root.ID {
				m.cache.mu.Unlock()
				t.Fatalf("found byPath entry for removed root %q", root.ID)
			}
		}
		m.cache.mu.Unlock()

		if fds, ok := countOpenFDsForPath(cbzPath); ok && fds != 0 {
			t.Fatalf("expected 0 open fds for removed root %s, got %d", cbzPath, fds)
		}
	})

	// Part 2: Repeated concurrent PageImage and Remove goroutines.
	t.Run("concurrent_pageimage_and_remove", func(t *testing.T) {
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		jpg := syntheticJPEG(t, 32, 32)
		cbz := syntheticCBZ(t, 6, "jpg", jpg)
		putFixture(t, rootDir, "RaceRemove/Vol01.cbz", cbz)
		cbzPath := filepath.Join(rootDir, "RaceRemove", "Vol01.cbz")

		m := mustOpen(t, db, dir, true)
		for round := range 15 {
			root, err := m.Add(rootDir)
			if err != nil {
				t.Fatalf("round %d add: %v", round, err)
			}
			if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
				t.Fatalf("round %d rescan: res=%+v err=%v", round, res, e)
			}
			books, _, err := m.Browse(ctx, "", 1)
			if err != nil || len(books) != 1 {
				t.Fatalf("round %d browse: %+v %v", round, books, err)
			}
			chs, err := db.Chapters(ctx, books[0].ID)
			if err != nil || len(chs) != 1 {
				t.Fatalf("round %d chapters: %+v %v", round, chs, err)
			}
			cid := chs[0].ID

			start := make(chan struct{})
			var wg sync.WaitGroup
			for worker := range 6 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					<-start
					for i := range 6 {
						im, err := m.PageImage(ctx, cid, (id+i)%6)
						if err == nil {
							im.Close()
						}
					}
				}(worker)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = m.Remove(root.ID)
			}()
			close(start)
			wg.Wait()

			m.cache.mu.Lock()
			for k := range m.cache.archives {
				if k.rootID == root.ID {
					m.cache.mu.Unlock()
					t.Fatalf("round %d: found cached archive for removed root %q", round, root.ID)
				}
			}
			for pk := range m.cache.byPath {
				if pk.rootID == root.ID {
					m.cache.mu.Unlock()
					t.Fatalf("round %d: found byPath entry for removed root %q", round, root.ID)
				}
			}
			m.cache.mu.Unlock()

			if fds, ok := countOpenFDsForPath(cbzPath); ok && fds != 0 {
				t.Fatalf("round %d: expected 0 open fds for removed root %s, got %d", round, cbzPath, fds)
			}
		}
	})
}

func TestManagerColdCacheSingleFlightAndReplacedPathEviction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	rootDir := t.TempDir()
	jpg := syntheticJPEG(t, 48, 48)
	cbz := syntheticCBZ(t, 8, "jpg", jpg)
	putFixture(t, rootDir, "CoalesceSeries/Vol01.cbz", cbz)

	m := mustOpen(t, db, dir, true)
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: res=%+v err=%v", res, e)
	}
	books, _, err := m.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	chs, err := db.Chapters(ctx, books[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters: %+v %v", chs, err)
	}
	cid := chs[0].ID

	// Concurrent cold reads of the same archive coalesce into a single openArchive call.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for worker := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			im, err := m.PageImage(ctx, cid, idx)
			if err != nil {
				errs <- err
				return
			}
			im.Close()
		}(worker)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent cold read failed: %v", err)
	}
	if got := m.cache.archiveOpens.Load(); got != 1 {
		t.Fatalf("want 1 archive open with single-flight, got %d", got)
	}

	var oldFile *os.File
	m.cache.mu.Lock()
	for _, entry := range m.cache.archives {
		oldFile = entry.archive.file
	}
	m.cache.mu.Unlock()
	if oldFile == nil {
		t.Fatal("expected cached archive handle")
	}

	// Replacing the CBZ with a different-sized file must immediately evict and close the old handle.
	jpg2 := syntheticJPEG(t, 64, 64)
	putFixture(t, rootDir, "CoalesceSeries/Vol01.cbz", syntheticCBZ(t, 8, "jpg", jpg2))
	im, err := m.PageImage(ctx, cid, 0)
	if err != nil {
		t.Fatalf("read replaced CBZ: %v", err)
	}
	im.Close()

	m.cache.mu.Lock()
	nArchives := len(m.cache.archives)
	m.cache.mu.Unlock()
	if nArchives != 1 {
		t.Fatalf("want 1 cached archive after path replacement, got %d", nArchives)
	}
	var probe [1]byte
	if _, err := oldFile.ReadAt(probe[:], 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected old replaced archive handle closed, got err=%v", err)
	}
}

func BenchmarkLocalComicPageRead(b *testing.B) {
	setup := func(b *testing.B, pages int, ext string, imgData []byte) (*Manager, model.ChapterID) {
		b.Helper()
		ctx := b.Context()
		dir := b.TempDir()
		db, err := store.Open(ctx, filepath.Join(dir, "bench.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { db.Close() })
		rootDir := b.TempDir()
		cbz := syntheticCBZ(b, pages, ext, imgData)
		p := filepath.Join(rootDir, "BenchSeries", "Vol01.cbz")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, cbz, 0o600); err != nil {
			b.Fatal(err)
		}
		m, err := Open(db, dir, true, nil)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { m.Close() })
		root, err := m.Add(rootDir)
		if err != nil {
			b.Fatal(err)
		}
		if res, e := m.Rescan(ctx, root.ID, nil); e != nil || res.Books != 1 || res.Failed != 0 {
			b.Fatalf("rescan: res=%+v err=%v", res, e)
		}
		books, _, err := m.Browse(ctx, "", 1)
		if err != nil || len(books) != 1 {
			b.Fatalf("browse: %+v %v", books, err)
		}
		chs, err := db.Chapters(ctx, books[0].ID)
		if err != nil || len(chs) != 1 {
			b.Fatalf("chapters: %+v %v", chs, err)
		}
		return m, chs[0].ID
	}

	b.Run("1p_16x16_png", func(b *testing.B) {
		m, cid := setup(b, 1, "png", syntheticPNG(b, 16, 16))
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			im, err := m.PageImage(ctx, cid, 0)
			if err != nil {
				b.Fatal(err)
			}
			im.Close()
		}
	})

	b.Run("10p_400x600_jpeg", func(b *testing.B) {
		m, cid := setup(b, 10, "jpg", syntheticJPEG(b, 400, 600))
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			im, err := m.PageImage(ctx, cid, 5)
			if err != nil {
				b.Fatal(err)
			}
			im.Close()
		}
	})

	b.Run("50p_1200x1800_jpeg_single", func(b *testing.B) {
		m, cid := setup(b, 50, "jpg", syntheticJPEG(b, 1200, 1800))
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			im, err := m.PageImage(ctx, cid, 25)
			if err != nil {
				b.Fatal(err)
			}
			im.Close()
		}
	})

	b.Run("50p_1200x1800_jpeg_seq10", func(b *testing.B) {
		m, cid := setup(b, 50, "jpg", syntheticJPEG(b, 1200, 1800))
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			for i := range 10 {
				im, err := m.PageImage(ctx, cid, i)
				if err != nil {
					b.Fatal(err)
				}
				im.Close()
			}
		}
	})

	b.Run("500p_1600x2400_jpeg", func(b *testing.B) {
		m, cid := setup(b, 500, "jpg", syntheticJPEG(b, 1600, 2400))
		ctx := b.Context()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			im, err := m.PageImage(ctx, cid, 250)
			if err != nil {
				b.Fatal(err)
			}
			im.Close()
		}
	})
}

func walCommitCount(t testing.TB, dbPath string) int {
	t.Helper()
	data, err := os.ReadFile(dbPath + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 32 {
		return 0
	}
	pageSize := int(binary.BigEndian.Uint32(data[8:12]))
	if pageSize <= 0 {
		t.Fatalf("unexpected wal page size: %d", pageSize)
	}
	salt := data[16:24]
	frameSize := 24 + pageSize
	commits := 0
	for off := 32; off+frameSize <= len(data); off += frameSize {
		if !bytes.Equal(data[off+8:off+16], salt) {
			break
		}
		if binary.BigEndian.Uint32(data[off+4:off+8]) > 0 {
			commits++
		}
	}
	return commits
}

func syntheticBook(chapterCount int, pagesFor func(i int) int) Book {
	cover := Page{Path: "cover.png"}
	b := Book{
		Path:     "SyntheticBook",
		Title:    "Synthetic Book",
		Cover:    &cover,
		Chapters: make([]Chapter, chapterCount),
	}
	for i := range chapterCount {
		n := pagesFor(i)
		pages := make([]Page, n)
		for p := range n {
			pages[p] = Page{Path: fmt.Sprintf("ch-%04d/%03d.png", i+1, p+1)}
		}
		b.Chapters[i] = Chapter{
			Path:   fmt.Sprintf("ch-%04d", i+1),
			Name:   fmt.Sprintf("Chapter %d", i+1),
			Number: float64(i + 1),
			Pages:  pages,
		}
	}
	return b
}

func TestSyncBookBatchesPageCountWrites(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fiction.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	m := mustOpen(t, db, dir, true)
	rootDir := t.TempDir()
	root, err := m.Add(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.RLock()
	g := m.roots[root.ID]
	m.mu.RUnlock()

	bookURL := key(root.ID, "SyntheticBook")
	book := syntheticBook(20, func(i int) int { return i + 2 })

	// 1. Initial sync: AddBrowsedManga + UpdateMangaDetails + SyncChaptersByURL + 1 batched page-count tx = 4.
	before := walCommitCount(t, dbPath)
	indexed, _, err := m.syncBook(ctx, root.ID, g, bookURL, "stamp-1", book)
	if err != nil {
		t.Fatal(err)
	}
	if got := walCommitCount(t, dbPath) - before; got != 4 {
		t.Fatalf("initial syncBook committed %d write transactions, want 4 (batched page counts)", got)
	}

	stored, err := db.Chapters(ctx, indexed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 20 {
		t.Fatalf("stored chapters = %d, want 20", len(stored))
	}
	for _, c := range stored {
		want := len(indexed.Chapters[c.URL])
		if c.PageCount != want {
			t.Fatalf("chapter %s page_count = %d, want %d", c.Name, c.PageCount, want)
		}
	}

	// 2. Repeat sync with unchanged page counts: only UpdateMangaDetails modifies a page (new stamp), 0 page-count tx.
	before = walCommitCount(t, dbPath)
	if _, _, err := m.syncBook(ctx, root.ID, g, bookURL, "stamp-2", book); err != nil {
		t.Fatal(err)
	}
	if got := walCommitCount(t, dbPath) - before; got != 1 {
		t.Fatalf("unchanged syncBook committed %d write transactions, want 1 (no page-count tx)", got)
	}

	// 3. Partial page-count change across 3 chapters: UpdateMangaDetails + 1 batched page-count tx = 2.
	for _, idx := range []int{0, 7, 19} {
		book.Chapters[idx].Pages = append(book.Chapters[idx].Pages, Page{Path: fmt.Sprintf("ch-%04d/extra.png", idx+1)})
	}
	before = walCommitCount(t, dbPath)
	indexed, _, err = m.syncBook(ctx, root.ID, g, bookURL, "stamp-3", book)
	if err != nil {
		t.Fatal(err)
	}
	if got := walCommitCount(t, dbPath) - before; got != 2 {
		t.Fatalf("partial-update syncBook committed %d write transactions, want 2", got)
	}
	stored, err = db.Chapters(ctx, indexed.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range stored {
		want := len(indexed.Chapters[c.URL])
		if c.PageCount != want {
			t.Fatalf("after partial update, chapter %s page_count = %d, want %d", c.Name, c.PageCount, want)
		}
	}

	// 4. Equivalence with legacy per-chapter SetChapterPageCount across 0, 5, and 100 chapters.
	for _, n := range []int{0, 5, 100} {
		t.Run(fmt.Sprintf("equiv_%d_chapters", n), func(t *testing.T) {
			dbBatch, dirBatch := managerDB(t)
			mBatch := mustOpen(t, dbBatch, dirBatch, true)
			rBatch, err := mBatch.Add(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			mBatch.mu.RLock()
			gBatch := mBatch.roots[rBatch.ID]
			mBatch.mu.RUnlock()

			u := key(rBatch.ID, fmt.Sprintf("EquivBook-%d", n))
			bk := syntheticBook(n, func(i int) int { return (i % 15) + 1 })
			idx, _, err := mBatch.syncBook(ctx, rBatch.ID, gBatch, u, "stamp-eq", bk)
			if err != nil {
				t.Fatal(err)
			}
			gotChapters, err := dbBatch.Chapters(ctx, idx.ID)
			if err != nil {
				t.Fatal(err)
			}

			dbLegacy, dirLegacy := managerDB(t)
			mLegacy := mustOpen(t, dbLegacy, dirLegacy, true)
			if _, err := mLegacy.Add(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			info := model.MangaInfo{URL: u, Title: bk.Title, Author: bk.Author, Description: bk.Description, ThumbnailURL: key(u, "stamp-eq")}
			rows, err := dbLegacy.AddBrowsedManga(ctx, mLegacy.SourceID(), []model.MangaInfo{info})
			if err != nil {
				t.Fatal(err)
			}
			if err := dbLegacy.UpdateMangaDetails(ctx, rows[0].ID, info); err != nil {
				t.Fatal(err)
			}
			chInfos := make([]model.ChapterInfo, len(bk.Chapters))
			chPages := make(map[string]int, len(bk.Chapters))
			for i, c := range bk.Chapters {
				cu := key(u, c.Path)
				order := len(chInfos) - 1 - i
				chInfos[order] = model.ChapterInfo{URL: cu, Name: c.Name, Number: c.Number, SourceOrder: order}
				chPages[cu] = len(c.Pages)
			}
			if _, err := dbLegacy.SyncChaptersByURL(ctx, rows[0].ID, chInfos); err != nil {
				t.Fatal(err)
			}
			legacyStored, err := dbLegacy.Chapters(ctx, rows[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range legacyStored {
				if pc := chPages[c.URL]; pc > 0 && pc != c.PageCount {
					if err := dbLegacy.SetChapterPageCount(ctx, c.ID, pc); err != nil {
						t.Fatal(err)
					}
				}
			}
			wantChapters, err := dbLegacy.Chapters(ctx, rows[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range gotChapters {
				gotChapters[i].FetchedAt = time.Time{}
			}
			for i := range wantChapters {
				wantChapters[i].FetchedAt = time.Time{}
			}
			if !reflect.DeepEqual(gotChapters, wantChapters) {
				t.Fatalf("batched chapters differ from legacy per-chapter updates for n=%d", n)
			}
		})
	}
}

func BenchmarkSyncBookPageCounts(b *testing.B) {
	for _, n := range []int{0, 5, 100, 500} {
		b.Run(fmt.Sprintf("%d_chapters", n), func(b *testing.B) {
			ctx := b.Context()
			dir := b.TempDir()
			db, err := store.Open(ctx, filepath.Join(dir, "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			m, err := Open(db, dir, true, nil)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { m.Close() })
			root, err := m.Add(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			m.mu.RLock()
			g := m.roots[root.ID]
			m.mu.RUnlock()

			bk := syntheticBook(n, func(i int) int { return (i % 20) + 5 })
			b.ReportAllocs()
			b.ResetTimer()
			iter := 0
			for b.Loop() {
				iter++
				u := key(root.ID, fmt.Sprintf("BenchBook-%d", iter))
				if _, _, err := m.syncBook(ctx, root.ID, g, u, "stamp", bk); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestManagerRescanChangedTracking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	png := fixturePNG(t)

	t.Run("early_exits_not_changed", func(t *testing.T) {
		db, dir := managerDB(t)
		base := t.TempDir()
		path := filepath.Join(base, "Shelf")
		putFixture(t, path, "Alpha/1.png", png)
		m := mustOpen(t, db, dir, true)
		root, err := m.Add(path)
		if err != nil {
			t.Fatal(err)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		res, err := m.Rescan(canceledCtx, root.ID, nil)
		if !errors.Is(err, context.Canceled) || res.Changed || res.Books != 0 {
			t.Fatalf("pre-canceled rescan = (%+v, %v), want Changed=false Canceled", res, err)
		}

		offline := filepath.Join(base, "ShelfOffline")
		if err := os.Rename(path, offline); err != nil {
			t.Fatal(err)
		}
		res, err = m.Rescan(ctx, root.ID, nil)
		if !errors.Is(err, errRoot) || res.Changed || res.Books != 0 {
			t.Fatalf("offline rescan = (%+v, %v), want Changed=false errRoot", res, err)
		}
	})

	t.Run("fast_path_cancel_not_changed", func(t *testing.T) {
		db, dir := managerDB(t)
		path := t.TempDir()
		putFixture(t, path, "Alpha/1.png", png)
		putFixture(t, path, "Beta/1.png", png)
		m := mustOpen(t, db, dir, true)
		root, err := m.Add(path)
		if err != nil {
			t.Fatal(err)
		}

		res, err := m.Rescan(ctx, root.ID, nil)
		if err != nil || res.Books != 2 || !res.Changed {
			t.Fatalf("initial rescan = (%+v, %v), want Books=2 Changed=true", res, err)
		}

		res, err = m.Rescan(ctx, root.ID, nil)
		if err != nil || res.Books != 2 || res.Changed {
			t.Fatalf("idempotent rescan = (%+v, %v), want Books=2 Changed=false", res, err)
		}

		scanCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		res, err = m.Rescan(scanCtx, root.ID, func(d, _ int) {
			if d == 1 {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) || res.Books != 1 || res.Changed {
			t.Fatalf("fast-path canceled rescan = (%+v, %v), want Books=1 Changed=false Canceled", res, err)
		}
	})

	t.Run("concurrent_remove_marks_missing_changed", func(t *testing.T) {
		db, dir := managerDB(t)
		path := t.TempDir()
		putFixture(t, path, "Alpha/1.png", png)
		m := mustOpen(t, db, dir, true)
		root, err := m.Add(path)
		if err != nil {
			t.Fatal(err)
		}

		var once sync.Once
		res, err := m.Rescan(ctx, root.ID, func(d, _ int) {
			if d == 1 {
				once.Do(func() {
					if e := m.Remove(root.ID); e != nil {
						t.Errorf("concurrent Remove: %v", e)
					}
				})
			}
		})
		if !errors.Is(err, errRoot) || !res.Changed {
			t.Fatalf("concurrent remove rescan = (%+v, %v), want Changed=true errRoot", res, err)
		}
	})

	t.Run("all_books_deleted_changed", func(t *testing.T) {
		db, dir := managerDB(t)
		path := t.TempDir()
		putFixture(t, path, "Alpha/1.png", png)
		m := mustOpen(t, db, dir, true)
		root, err := m.Add(path)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 1 || !res.Changed {
			t.Fatalf("initial rescan = (%+v, %v)", res, err)
		}
		if err := os.RemoveAll(filepath.Join(path, "Alpha")); err != nil {
			t.Fatal(err)
		}
		res, err := m.Rescan(ctx, root.ID, nil)
		if err != nil || res.Books != 0 || !res.Changed {
			t.Fatalf("delete rescan = (%+v, %v), want Books=0 Changed=true", res, err)
		}
	})
}

func TestManagerAddSourceCreated(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	m := mustOpen(t, db, dir, true)

	firstDir := t.TempDir()
	secondDir := t.TempDir()

	r1, err := m.Add(firstDir)
	if err != nil {
		t.Fatal(err)
	}
	if !r1.SourceCreated {
		t.Fatalf("first Add SourceCreated = false, want true")
	}
	raw, err := json.Marshal(r1)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["SourceCreated"]; ok {
		t.Fatalf("Root JSON leaked SourceCreated: %s", raw)
	}
	if _, ok := fields["sourceCreated"]; ok {
		t.Fatalf("Root JSON leaked sourceCreated: %s", raw)
	}

	r1Again, err := m.Add(firstDir)
	if err != nil {
		t.Fatal(err)
	}
	if r1Again.SourceCreated {
		t.Fatalf("re-add same dir SourceCreated = true, want false")
	}

	r2, err := m.Add(secondDir)
	if err != nil {
		t.Fatal(err)
	}
	if r2.SourceCreated {
		t.Fatalf("second Add SourceCreated = true, want false")
	}
}

func TestManagerAddSourceCreatedFailurePaths(t *testing.T) {
	t.Parallel()

	t.Run("unreadable_index_leaves_no_orphan_source", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		index := filepath.Join(dir, "localcomic.json")
		// A directory at the index path fails to read on every platform, also as root.
		if err := os.Mkdir(index, 0o700); err != nil {
			t.Fatal(err)
		}

		m := mustOpen(t, db, dir, true)
		if m.Problem() == nil {
			t.Fatal("expected unread index problem")
		}
		r, err := m.Add(rootDir)
		if err == nil {
			t.Fatal("Add succeeded with unreadable index")
		}
		if r.SourceCreated {
			t.Fatal("Add with unreadable index reported SourceCreated = true, want false")
		}
		if m.SourceID() != 0 {
			t.Fatalf("SourceID after unreadable index Add = %d, want 0", m.SourceID())
		}
		sources, err := db.Sources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range sources {
			if s.Key == SourceKey {
				t.Fatalf("unreadable index Add left orphan local source in DB: %+v", s)
			}
		}

		// After fixing the index and restarting, the first successful Add creates the source.
		if err := os.Remove(index); err != nil {
			t.Fatal(err)
		}
		m = mustOpen(t, db, dir, true)
		r, err = m.Add(rootDir)
		if err != nil {
			t.Fatalf("Add after fixing unreadable index: %v", err)
		}
		if !r.SourceCreated {
			t.Fatal("first Add after fixing unreadable index reported SourceCreated = false, want true")
		}
		if m.SourceID() == 0 {
			t.Fatal("SourceID = 0 after successful Add")
		}
	})

	t.Run("index_write_failure_reports_source_created", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		m := mustOpen(t, db, dir, true)

		// Block fsutil.WriteFileAtomic after Open so m.unread is false but replace fails.
		index := filepath.Join(dir, "localcomic.json")
		if err := os.Mkdir(index, 0o700); err != nil {
			t.Fatal(err)
		}

		r, err := m.Add(rootDir)
		if err == nil {
			t.Fatal("Add succeeded despite blocked index write")
		}
		if !r.SourceCreated {
			t.Fatal("Add with post-upsert index write failure reported SourceCreated = false, want true")
		}
		if m.SourceID() == 0 {
			t.Fatal("SourceID = 0 after UpsertSource succeeded")
		}

		// Unblock index write; retry succeeds without claiming SourceCreated a second time.
		if err := os.Remove(index); err != nil {
			t.Fatal(err)
		}
		r2, err := m.Add(rootDir)
		if err != nil {
			t.Fatalf("retry Add after unblocking index write: %v", err)
		}
		if r2.SourceCreated {
			t.Fatal("retry Add reported SourceCreated = true, want false")
		}
	})
}
