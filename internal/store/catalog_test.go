package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.CreateUser(ctx, "Alice", model.RoleAdmin, "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateUser(ctx, "alice", model.RoleUser, ""); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate name differing in case = %v, want ErrConflict", err)
	}
	if _, err := db.CreateUser(ctx, "carol", "owner", ""); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad role = %v, want ErrInvalid", err)
	}

	l1, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l1.ID != l2.ID || !l1.IsLocal || l1.Role != model.RoleAdmin {
		t.Fatalf("local users %+v and %+v", l1, l2)
	}
}

func TestLocalUserNameIsReserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	for _, name := range []string{LocalUserName, "Local", "LOCAL"} {
		if _, err := db.CreateUser(ctx, name, model.RoleUser, "h"); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("CreateUser(%q) = %v, want ErrInvalid", name, err)
		}
		if _, err := db.CreateFirstAdmin(ctx, name, "h"); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("CreateFirstAdmin(%q) = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := db.EnsureLocalUser(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureLocalUserRefusesNameTakenByRegularUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	// Possible only in databases written before the name was reserved.
	if _, err := db.w.ExecContext(ctx, `INSERT INTO users (name, role, created_at) VALUES ('Local', 'user', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureLocalUser(ctx); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("EnsureLocalUser = %v, want ErrConflict", err)
	}
}

func TestLocalUserCannotBeDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	local, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteUser(ctx, local.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("DeleteUser(local) = %v, want ErrNotFound", err)
	}
	if _, err := db.User(ctx, local.ID); err != nil {
		t.Fatalf("local user gone: %v", err)
	}
}

func TestConcurrentWritesAndReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 16 {
		wg.Go(func() {
			uid := []model.UserID{f.alice, f.bob}[i%2]
			if err := f.db.PatchChapterStates(ctx, uid, f.chapters, StatePatch{LastPage: ptr(i + 1)}); err != nil {
				errs <- err
			}
			if _, err := f.db.ChapterStates(ctx, uid, f.manga); err != nil {
				errs <- err
			}
			if err := f.db.SetMeta(ctx, uid, map[model.MetaKey]string{{Scope: model.MetaGlobal, Key: "k"}: "v"}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	// Alice wrote odd pages and bob even ones; none is the unset 0.
	for uid, wrote := range map[model.UserID][]int{f.alice: {1, 3, 5, 7, 9, 11, 13, 15}, f.bob: {2, 4, 6, 8, 10, 12, 14, 16}} {
		got, _ := f.db.ChapterStates(ctx, uid, f.manga)
		if len(got) != 2 || !slices.Contains(wrote, got[f.chapters[0]].LastPage) || got[f.chapters[0]].LastPage != got[f.chapters[1]].LastPage {
			t.Fatalf("user %d's states = %+v", uid, got)
		}
	}
}

func TestActiveLocalBooks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	localSrc, err := db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourceForeign, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	otherSrc, err := db.UpsertSource(ctx, model.Source{Key: "other-foreign", Kind: model.SourceForeign, Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	localManga, err := db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{
		{URL: "local:a", Title: "Book A"},
		{URL: "local:b", Title: "Book B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherManga, err := db.AddBrowsedManga(ctx, otherSrc, []model.MangaInfo{{URL: "other:1", Title: "Other"}})
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range append(slices.Clone(localManga), otherManga...) {
		if _, err := db.SyncChaptersByURL(ctx, m.ID, []model.ChapterInfo{{URL: "ch", Name: "1", Number: float64(i + 1)}}); err != nil {
			t.Fatal(err)
		}
	}

	active, err := db.ActiveLocalBooks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 || active["local:a"] != localManga[0].ID || active["local:b"] != localManga[1].ID {
		t.Fatalf("ActiveLocalBooks = %+v, want local:a and local:b only", active)
	}

	if err := db.MarkLocalBooksMissing(ctx, map[string]model.MangaID{"local:a": localManga[0].ID}); err != nil {
		t.Fatal(err)
	}
	active, err = db.ActiveLocalBooks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active["local:b"] != localManga[1].ID {
		t.Fatalf("ActiveLocalBooks after marking local:a missing = %+v, want local:b only", active)
	}
}

func TestHasChaptersAndMangaInSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	localSrc, err := db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourceForeign, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	remoteSrc, err := db.UpsertSource(ctx, model.Source{Key: "synthetic:remote", Kind: model.SourcePlugin, Name: "Remote"})
	if err != nil {
		t.Fatal(err)
	}
	localManga, err := db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "local:book1", Title: "Local Book 1"}})
	if err != nil {
		t.Fatal(err)
	}
	remoteManga, err := db.AddBrowsedManga(ctx, remoteSrc, []model.MangaInfo{
		{URL: "remote:book1", Title: "Remote Book 1"},
		{URL: "remote:book2", Title: "Remote Book 2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	localCh, err := db.SyncChapters(ctx, localManga[0].ID, []model.ChapterInfo{
		{URL: "local:ch1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "local:ch2", Name: "Ch 2", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteCh, err := db.SyncChapters(ctx, remoteManga[0].ID, []model.ChapterInfo{
		{URL: "remote:ch1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "remote:ch2", Name: "Ch 2", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	lm := localManga[0].ID
	rm1, rm2 := remoteManga[0].ID, remoteManga[1].ID
	lc1, lc2 := localCh.IDs[0], localCh.IDs[1]
	rc1, rc2 := remoteCh.IDs[0], remoteCh.IDs[1]

	chapterCases := []struct {
		name   string
		ids    []model.ChapterID
		source model.SourceID
		want   bool
	}{
		{"nil slice", nil, localSrc, false},
		{"empty slice", []model.ChapterID{}, localSrc, false},
		{"zero source", []model.ChapterID{lc1}, 0, false},
		{"unknown IDs", []model.ChapterID{0, 999999}, localSrc, false},
		{"remote only", []model.ChapterID{rc1, rc2}, localSrc, false},
		{"local only", []model.ChapterID{lc1}, localSrc, true},
		{"mixed remote and local", []model.ChapterID{rc1, lc2, rc2}, localSrc, true},
		{"mixed unknown and local", []model.ChapterID{0, 999999, lc1}, localSrc, true},
		{"duplicate remote", []model.ChapterID{rc1, rc1, rc2, rc2}, localSrc, false},
		{"duplicate local", []model.ChapterID{lc1, lc1}, localSrc, true},
		{"other source matches remote", []model.ChapterID{rc1}, remoteSrc, true},
		{"other source ignores local", []model.ChapterID{lc1}, remoteSrc, false},
	}
	for _, tc := range chapterCases {
		t.Run("chapters/"+tc.name, func(t *testing.T) {
			got, err := db.HasChaptersInSource(ctx, tc.ids, tc.source)
			if err != nil {
				t.Fatalf("HasChaptersInSource(%v, %d): %v", tc.ids, tc.source, err)
			}
			if got != tc.want {
				t.Fatalf("HasChaptersInSource(%v, %d) = %v, want %v", tc.ids, tc.source, got, tc.want)
			}
		})
	}

	mangaCases := []struct {
		name   string
		ids    []model.MangaID
		source model.SourceID
		want   bool
	}{
		{"nil slice", nil, localSrc, false},
		{"empty slice", []model.MangaID{}, localSrc, false},
		{"zero source", []model.MangaID{lm}, 0, false},
		{"unknown IDs", []model.MangaID{0, 999999}, localSrc, false},
		{"remote only", []model.MangaID{rm1, rm2}, localSrc, false},
		{"local only", []model.MangaID{lm}, localSrc, true},
		{"mixed remote and local", []model.MangaID{rm1, lm, rm2}, localSrc, true},
		{"mixed unknown and local", []model.MangaID{0, 999999, lm}, localSrc, true},
		{"duplicate remote", []model.MangaID{rm1, rm1, rm2}, localSrc, false},
		{"duplicate local", []model.MangaID{lm, lm}, localSrc, true},
		{"other source matches remote", []model.MangaID{rm2}, remoteSrc, true},
		{"other source ignores local", []model.MangaID{lm}, remoteSrc, false},
	}
	for _, tc := range mangaCases {
		t.Run("manga/"+tc.name, func(t *testing.T) {
			got, err := db.HasMangaInSource(ctx, tc.ids, tc.source)
			if err != nil {
				t.Fatalf("HasMangaInSource(%v, %d): %v", tc.ids, tc.source, err)
			}
			if got != tc.want {
				t.Fatalf("HasMangaInSource(%v, %d) = %v, want %v", tc.ids, tc.source, got, tc.want)
			}
		})
	}
}

type txCountConnector struct {
	drv   driver.Driver
	dsn   string
	txCnt atomic.Int64
}

func (c *txCountConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &txCountConn{Conn: conn, cnt: &c.txCnt}, nil
}

func (c *txCountConnector) Driver() driver.Driver { return c.drv }

type txCountConn struct {
	driver.Conn
	cnt *atomic.Int64
}

func (c *txCountConn) Begin() (driver.Tx, error) {
	c.cnt.Add(1)
	return c.Conn.Begin()
}

func (c *txCountConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.cnt.Add(1)
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func TestSetChapterPageCounts(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)

	spy := &txCountConnector{drv: db.w.Driver(), dsn: dsn(db.path, false)}
	spyW := sql.OpenDB(spy)
	spyW.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = spyW.Close() })
	origW := db.w
	db.w = spyW
	t.Cleanup(func() { db.w = origW })

	src, err := db.UpsertSource(ctx, model.Source{Key: "synthetic:batch", Kind: model.SourceForeign, Name: "Synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	manga, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "synthetic:book", Title: "Synthetic Book"}})
	if err != nil {
		t.Fatal(err)
	}
	syncRes, err := db.SyncChaptersByURL(ctx, manga[0].ID, []model.ChapterInfo{
		{URL: "ch:1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "ch:2", Name: "Ch 2", Number: 2, SourceOrder: 1},
		{URL: "ch:3", Name: "Ch 3", Number: 3, SourceOrder: 2},
		{URL: "ch:4", Name: "Ch 4", Number: 4, SourceOrder: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := syncRes.IDs

	// 1. Nil and empty map skip opening a transaction.
	spy.txCnt.Store(0)
	if err := db.SetChapterPageCounts(ctx, nil); err != nil {
		t.Fatalf("nil map: %v", err)
	}
	if err := db.SetChapterPageCounts(ctx, map[model.ChapterID]int{}); err != nil {
		t.Fatalf("empty map: %v", err)
	}
	if got := spy.txCnt.Load(); got != 0 {
		t.Fatalf("empty SetChapterPageCounts opened %d transactions, want 0", got)
	}

	// 2. Partial update opens a single write transaction.
	spy.txCnt.Store(0)
	if err := db.SetChapterPageCounts(ctx, map[model.ChapterID]int{
		ids[0]: 12,
		ids[2]: 34,
	}); err != nil {
		t.Fatalf("partial update: %v", err)
	}
	if got := spy.txCnt.Load(); got != 1 {
		t.Fatalf("partial update opened %d transactions, want 1", got)
	}
	gotChapters, err := db.Chapters(ctx, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	wantCounts := []int{12, 0, 34, 0}
	for i, want := range wantCounts {
		if gotChapters[i].PageCount != want {
			t.Fatalf("chapter %d page_count = %d, want %d", i, gotChapters[i].PageCount, want)
		}
	}

	// 3. Full update opens a single write transaction and is idempotent on repeat.
	full := map[model.ChapterID]int{
		ids[0]: 15,
		ids[1]: 20,
		ids[2]: 25,
		ids[3]: 30,
	}
	spy.txCnt.Store(0)
	if err := db.SetChapterPageCounts(ctx, full); err != nil {
		t.Fatalf("full update: %v", err)
	}
	if got := spy.txCnt.Load(); got != 1 {
		t.Fatalf("full update opened %d transactions, want 1", got)
	}
	if err := db.SetChapterPageCounts(ctx, full); err != nil {
		t.Fatalf("idempotent repeat update: %v", err)
	}
	gotChapters, err = db.Chapters(ctx, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{15, 20, 25, 30} {
		if gotChapters[i].PageCount != want {
			t.Fatalf("after full update, chapter %d page_count = %d, want %d", i, gotChapters[i].PageCount, want)
		}
	}

	// 4. Canceled context returns error and leaves all rows unchanged.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.SetChapterPageCounts(canceledCtx, map[model.ChapterID]int{
		ids[0]: 99,
		ids[1]: 99,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context error = %v, want context.Canceled", err)
	}
	gotChapters, err = db.Chapters(ctx, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{15, 20, 25, 30} {
		if gotChapters[i].PageCount != want {
			t.Fatalf("after canceled ctx, chapter %d page_count = %d, want %d", i, gotChapters[i].PageCount, want)
		}
	}

	// 5. Mid-batch database error rolls back the entire transaction atomically.
	failTrigger := fmt.Sprintf(`CREATE TEMP TRIGGER fail_page_count BEFORE UPDATE ON chapter
		WHEN NEW.id = %d BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`, ids[2])
	if _, err := db.w.ExecContext(ctx, failTrigger); err != nil {
		t.Fatal(err)
	}
	err = db.SetChapterPageCounts(ctx, map[model.ChapterID]int{
		ids[0]: 111,
		ids[1]: 222,
		ids[2]: 333,
		ids[3]: 444,
	})
	if err == nil {
		t.Fatal("expected error from trigger, got nil")
	}
	gotChapters, err = db.Chapters(ctx, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{15, 20, 25, 30} {
		if gotChapters[i].PageCount != want {
			t.Fatalf("after mid-batch rollback, chapter %d page_count = %d, want %d", i, gotChapters[i].PageCount, want)
		}
	}

	// 6. Equivalence with per-chapter SetChapterPageCount on a clean DB.
	dbLegacy := openTest(t)
	dbBatch := openTest(t)
	setupEquiv := func(d *DB) (model.MangaID, []model.ChapterID) {
		s, err := d.UpsertSource(ctx, model.Source{Key: "synthetic:equiv", Kind: model.SourceForeign, Name: "Equiv"})
		if err != nil {
			t.Fatal(err)
		}
		m, err := d.AddBrowsedManga(ctx, s, []model.MangaInfo{{URL: "synthetic:eq", Title: "Equiv"}})
		if err != nil {
			t.Fatal(err)
		}
		chs := make([]model.ChapterInfo, 10)
		for i := range chs {
			chs[i] = model.ChapterInfo{URL: fmt.Sprintf("eq:%d", i), Name: fmt.Sprintf("Ch %d", i+1), Number: float64(i + 1), SourceOrder: i}
		}
		res, err := d.SyncChaptersByURL(ctx, m[0].ID, chs)
		if err != nil {
			t.Fatal(err)
		}
		return m[0].ID, res.IDs
	}
	mLegacy, idsLegacy := setupEquiv(dbLegacy)
	mBatch, idsBatch := setupEquiv(dbBatch)
	batchMap := make(map[model.ChapterID]int, len(idsBatch))
	for i := range idsLegacy {
		n := (i + 1) * 7
		if err := dbLegacy.SetChapterPageCount(ctx, idsLegacy[i], n); err != nil {
			t.Fatal(err)
		}
		batchMap[idsBatch[i]] = n
	}
	if err := dbBatch.SetChapterPageCounts(ctx, batchMap); err != nil {
		t.Fatal(err)
	}
	wantCh, err := dbLegacy.Chapters(ctx, mLegacy)
	if err != nil {
		t.Fatal(err)
	}
	gotCh, err := dbBatch.Chapters(ctx, mBatch)
	if err != nil {
		t.Fatal(err)
	}
	for i := range wantCh {
		wantCh[i].FetchedAt = time.Time{}
	}
	for i := range gotCh {
		gotCh[i].FetchedAt = time.Time{}
	}
	if !reflect.DeepEqual(gotCh, wantCh) {
		t.Fatalf("SetChapterPageCounts result differs from per-chapter SetChapterPageCount:\ngot:  %+v\nwant: %+v", gotCh, wantCh)
	}
}

func TestMangaByIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	src, err := db.UpsertSource(ctx, model.Source{Key: "batch-src", Kind: model.SourceForeign, Name: "Batch"})
	if err != nil {
		t.Fatal(err)
	}
	added, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{
		{URL: "/m/1", Title: "Alpha", Author: "A", Genres: []string{"Action", "Comedy"}},
		{URL: "/m/2", Title: "Beta", Author: "B", Genres: []string{"Drama"}},
		{URL: "/m/3", Title: "Gamma", Author: "C"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateMangaDetails(ctx, added[0].ID, model.MangaInfo{
		Title: "Alpha", Author: "A", Description: "desc", Genres: []string{"Action", "Comedy"},
	}); err != nil {
		t.Fatal(err)
	}

	// Empty input returns empty map with no error.
	got, err := db.MangaByIDs(ctx, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("MangaByIDs(nil) = %+v, %v", got, err)
	}

	// Single existing ID matches DB.Manga.
	want0, err := db.Manga(ctx, added[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err = db.MangaByIDs(ctx, []model.MangaID{added[0].ID})
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[added[0].ID], want0) {
		t.Fatalf("MangaByIDs(single) = %+v, %v; want %+v", got, err, want0)
	}

	// Single missing ID returns empty map, not ErrNotFound.
	got, err = db.MangaByIDs(ctx, []model.MangaID{99999})
	if err != nil || len(got) != 0 {
		t.Fatalf("MangaByIDs(single missing) = %+v, %v; want empty map", got, err)
	}

	// Multiple IDs with missing and duplicate entries match individual DB.Manga reads.
	got, err = db.MangaByIDs(ctx, []model.MangaID{added[2].ID, 99999, added[0].ID, added[2].ID})
	if err != nil || len(got) != 2 {
		t.Fatalf("MangaByIDs(multi) = %+v, %v; want 2 entries", got, err)
	}
	for _, id := range []model.MangaID{added[0].ID, added[2].ID} {
		want, err := db.Manga(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[id], want) {
			t.Fatalf("MangaByIDs[%d] = %+v, want %+v", id, got[id], want)
		}
	}
}

func TestSourceActiveCatalog(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	// Source 0 returns empty snapshot without error.
	snap, err := db.SourceActiveCatalog(ctx, 0)
	if err != nil || len(snap.MangaURLs) != 0 || len(snap.ActiveChapters) != 0 {
		t.Fatalf("SourceActiveCatalog(0) = %+v, %v", snap, err)
	}

	src1, err := db.UpsertSource(ctx, model.Source{Key: "snap-src-1", Kind: model.SourceForeign, Name: "S1"})
	if err != nil {
		t.Fatal(err)
	}
	src2, err := db.UpsertSource(ctx, model.Source{Key: "snap-src-2", Kind: model.SourceForeign, Name: "S2"})
	if err != nil {
		t.Fatal(err)
	}

	// Empty source returns empty snapshot.
	snap, err = db.SourceActiveCatalog(ctx, src1)
	if err != nil || len(snap.MangaURLs) != 0 || len(snap.ActiveChapters) != 0 {
		t.Fatalf("SourceActiveCatalog(empty) = %+v, %v", snap, err)
	}

	m1, err := db.AddBrowsedManga(ctx, src1, []model.MangaInfo{
		{URL: "local:a", Title: "A"},
		{URL: "local:b", Title: "B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := db.AddBrowsedManga(ctx, src2, []model.MangaInfo{
		{URL: "other:x", Title: "X"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := db.SyncChaptersByURL(ctx, m1[0].ID, []model.ChapterInfo{
		{URL: "local:a/1", Name: "1", Number: 1, SourceOrder: 1},
		{URL: "local:a/2", Name: "2", Number: 2, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}
	// Mark local:a/1 missing.
	if _, err := db.w.ExecContext(ctx, `UPDATE chapter SET missing_since = 12345 WHERE manga_id = ? AND url = ?`, m1[0].ID, "local:a/1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SyncChaptersByURL(ctx, m1[1].ID, []model.ChapterInfo{
		{URL: "local:b/1", Name: "1", Number: 1, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}
	// Mark all chapters of m1[1] missing.
	if _, err := db.w.ExecContext(ctx, `UPDATE chapter SET missing_since = 12345 WHERE manga_id = ?`, m1[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SyncChaptersByURL(ctx, m2[0].ID, []model.ChapterInfo{
		{URL: "other:x/1", Name: "1", Number: 1, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}

	snap, err = db.SourceActiveCatalog(ctx, src1)
	if err != nil {
		t.Fatal(err)
	}
	wantManga := map[model.MangaID]string{
		m1[0].ID: "local:a",
		m1[1].ID: "local:b",
	}
	if !reflect.DeepEqual(snap.MangaURLs, wantManga) {
		t.Fatalf("MangaURLs = %+v, want %+v", snap.MangaURLs, wantManga)
	}
	if _, ok := snap.MangaURLs[m2[0].ID]; ok {
		t.Fatalf("snapshot leaked manga from other source: %+v", snap.MangaURLs)
	}
	if len(snap.ActiveChapters[m1[0].ID]) != 1 {
		t.Fatalf("m1[0] active chapters = %+v, want only local:a/2", snap.ActiveChapters[m1[0].ID])
	}
	if _, ok := snap.ActiveChapters[m1[0].ID]["local:a/2"]; !ok {
		t.Fatalf("m1[0] missing active chapter local:a/2: %+v", snap.ActiveChapters[m1[0].ID])
	}
	if len(snap.ActiveChapters[m1[1].ID]) != 0 {
		t.Fatalf("m1[1] active chapters = %+v, want empty", snap.ActiveChapters[m1[1].ID])
	}
}
