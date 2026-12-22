package localcomic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func managerDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "fiction.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, dir
}

func mustOpen(t *testing.T, db *store.DB, dir string, embedded bool, allowed ...string) *Manager {
	t.Helper()
	m, err := Open(db, dir, embedded, allowed)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestManagerCatalog(t *testing.T) {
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
		n, f, e := m.Rescan(ctx, root.ID, func(d, _ int) { reported = d })
		if n != 1 || reported != 1 || f != 0 || e != nil {
			t.Fatal(n, reported, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); n != 1 || f == 0 || e != nil {
		t.Fatal(n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); n != 2 || f != 0 || e != nil {
		t.Fatal(n, f, e)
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
	if _, _, err = m.Rescan(ctx, root.ID, nil); err != nil {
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
	if _, _, err = m.Rescan(ctx, root.ID, nil); !errors.Is(err, errRoot) {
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
	if _, _, err = m.Rescan(ctx, root.ID, nil); err != nil {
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
		_, _, e := m.Rescan(ctx, root.ID, func(done, failed int) {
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); n != 51 || f != 0 || e != nil {
		t.Fatal(n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); n != 50 || f != 0 || e != nil {
		t.Fatal(n, f, e)
	}
	if rows, more, e := m.Browse(ctx, "series", 1); e != nil || more || len(rows) != 50 {
		t.Fatal(len(rows), more, e)
	}
	if _, err = db.Manga(ctx, last[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestManagerIncrementalAcrossRoots(t *testing.T) {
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
		if n, f, e := m.Rescan(ctx, r.ID, nil); n != 1 || f != 0 || e != nil {
			t.Fatal(n, f, e)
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
	if n, f, e := m.Rescan(ctx, first.ID, nil); n != 1 || f != 0 || e != nil {
		t.Fatal(n, f, e)
	}
	for _, book := range books {
		if row, e := db.Manga(ctx, book.ID); e != nil || row.Title != "Edited" {
			t.Fatal("unchanged book rewritten", row, e)
		}
	}
	putFixture(t, a, "Story/ComicInfo.xml", []byte("<ComicInfo><Series>New</Series></ComicInfo>"))
	if n, f, e := m.Rescan(ctx, first.ID, nil); n != 1 || f != 0 || e != nil {
		t.Fatal(n, f, e)
	}
	if rows, _, e := m.Browse(ctx, "New", 1); e != nil || len(rows) != 1 || rows[0].Title != "New" {
		t.Fatal(rows, e)
	}
}

func TestManagerConfirmedRemoval(t *testing.T) {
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
				if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != want || f != 0 {
					t.Fatal(n, f, e)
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
			if _, _, err = m.Rescan(ctx, root.ID, nil); !errors.Is(err, errRoot) {
				t.Fatal(err)
			}
			check(false)
			if err = os.Rename(offline, path); err != nil {
				t.Fatal(err)
			}
			putFixture(t, path, "bad.cbz", []byte("broken"))
			if _, f, e := m.Rescan(ctx, root.ID, nil); e != nil || f == 0 {
				t.Fatal(f, e)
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
			_, _, err = m.Rescan(ctx, root.ID, func(int, int) {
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("rescan: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 0 || f != 0 {
		t.Fatalf("rescan after removal: n=%d f=%d err=%v", n, f, e)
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
	done, failed, err := m.Rescan(scanCtx, root.ID, func(d, _ int) {
		if d == 1 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || done != 1 || failed != 0 {
		t.Fatalf("want context.Canceled after 1 book, got done=%d failed=%d err=%v", done, failed, err)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 2 || f != 0 {
		t.Fatalf("initial scan: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root2.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("scan root2: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("reconcile scan: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("unchanged-index reconcile scan: n=%d f=%d err=%v", n, f, e)
	}
	c2, err := db.Chapter(ctx, orphan2)
	if err != nil || c2.MissingSince.IsZero() {
		t.Fatalf("want orphan2 marked missing, got chapter=%+v err=%v", c2, err)
	}
	// Repeated full rescan is idempotent and preserves existing missing timestamps.
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("idempotent scan: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, rootA.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("scan A: n=%d f=%d err=%v", n, f, e)
	}
	if n, f, e := m.Rescan(ctx, rootB.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("scan B: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, rootA.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("rescan A: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, rootA.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("scan A: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, rootB.ID, func(done, _ int) {
		if done == 1 {
			once.Do(func() {
				if e := m.Remove(rootA.ID); e != nil {
					t.Errorf("Remove(rootA): %v", e)
				}
			})
		}
	}); e != nil || n != 1 || f != 0 {
		t.Fatalf("scan B: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, rootB.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("second scan B: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("initial scan: n=%d f=%d err=%v", n, f, e)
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
	if n, f, e := m.Rescan(ctx, root.ID, nil); e != nil || n != 1 || f != 0 {
		t.Fatalf("healing scan: n=%d f=%d err=%v", n, f, e)
	}
	c, err := db.Chapter(ctx, chs[0].ID)
	if err != nil || !c.MissingSince.IsZero() {
		t.Fatalf("want chapter healed after Rescan, got %+v err=%v", c, err)
	}
	if _, err := m.PageImage(ctx, c.ID, 0); err != nil {
		t.Fatalf("want healed chapter readable, got %v", err)
	}
}
