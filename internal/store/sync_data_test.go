package store

import (
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

func syncDataTx(t *testing.T, db *DB, uid model.UserID) SyncTx {
	t.Helper()
	tx, err := db.w.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return SyncTx{tx: tx, userID: uid}
}

func syncDataSnapshot(t *testing.T, s SyncTx, unmapped int) *mihon.Backup {
	t.Helper()
	b, n, err := s.Snapshot(t.Context())
	if err != nil || n != unmapped {
		t.Fatalf("Snapshot unmapped=%d, want %d, error=%v", n, unmapped, err)
	}
	return b
}

func TestSyncDataPersonalProjection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	if _, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: "/shared", Title: "Shared"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	s := syncDataTx(t, f.db, f.alice)
	bob := SyncTx{tx: s.tx, userID: f.bob}
	if b := syncDataSnapshot(t, bob, 1); len(b.Manga) != 0 {
		t.Fatal("exported unmapped manga")
	}
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id) VALUES(7,?1),(0,?1)`, f.source); err != nil {
		t.Fatal(err)
	}
	if b := syncDataSnapshot(t, s, 0); len(b.Manga) != 0 || len(b.Sources) != 0 {
		t.Fatal("exported shared catalog or another user's library")
	}
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO chapter_state(user_id,chapter_id,updated_at,residue,history_residue)
 VALUES(?,?,123456,x'5001',x'5002')`, f.alice, f.chapters[0]); err != nil {
		t.Fatal(err)
	}
	b := syncDataSnapshot(t, s, 0)
	if len(b.Manga) != 1 || b.Manga[0].Favorite || b.Manga[0].Source != 0 || len(b.Manga[0].Chapters) != 2 || len(b.Manga[0].History) != 0 {
		t.Fatalf("unexpected personal projection: %+v", b)
	}
	for _, c := range b.Manga[0].Chapters {
		var want []byte
		if c.URL == "fiction/1" {
			want = mihon.SetSyncVersion(nil, "chapter", 0, 123, "")
		}
		if !slices.Equal(c.Unknown, want) {
			t.Errorf("unexpected sync fields for %s", c.URL)
		}
	}
	for _, c := range syncDataSnapshot(t, bob, 0).Manga[0].Chapters {
		if len(c.Unknown) != 0 {
			t.Fatal("another user's chapter state leaked")
		}
	}
}

func TestSyncDataAuthoritativeEdits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	clearSyncPresets(t, f)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Fiction")
	if err != nil {
		t.Fatal(err)
	}
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id) VALUES(42,?)`, f.source); err != nil {
		t.Fatal(err)
	}
	m := mihon.Manga{Source: 42, URL: "/comic/fiction", Title: "Remote", Favorite: true, DateAdded: 123, Categories: []int64{int64(cat.ID)},
		Chapters: []mihon.Chapter{{URL: "fiction/1", Read: true, Bookmark: true, LastPageRead: 10}, {URL: "fiction/2", Bookmark: true}},
		History:  []mihon.History{{URL: "fiction/1", LastRead: 9000, ReadDuration: 100}}}
	apply := func(m mihon.Manga, skip bool) {
		t.Helper()
		if err := s.applySync(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}, map[string]bool{"42|/comic/fiction": skip}); err != nil {
			t.Fatal(err)
		}
	}
	apply(m, false)
	delta := mihon.Manga{Source: m.Source, URL: m.URL, Chapters: []mihon.Chapter{{URL: "fiction/1"}}}
	apply(delta, true)
	b := syncDataSnapshot(t, s, 0)
	got := b.Manga[0]
	if len(b.Categories) != 1 || b.Categories[0].Order != int64(cat.ID) || !got.Favorite || got.DateAdded != 123 || !slices.Equal(got.Categories, m.Categories) || got.Title != "Fiction" {
		t.Fatalf("membership or catalog changed: %+v", b)
	}
	if len(got.Chapters) != 2 || !got.Chapters[0].Bookmark || got.Chapters[1].Read || got.Chapters[1].Bookmark || got.Chapters[1].LastPageRead != 0 || len(got.History) != 1 || got.History[0].LastRead != 9000 {
		t.Fatalf("chapter delta: %+v", got)
	}
	delta.Chapters = nil
	delta.History = []mihon.History{{URL: "fiction/1", LastRead: 4000, ReadDuration: 20}}
	apply(delta, false)
	apply(delta, false)
	got = syncDataSnapshot(t, s, 0).Manga[0]
	if got.Favorite || len(got.Categories) != 0 || len(got.History) != 1 || got.History[0].LastRead != 4000 || got.History[0].ReadDuration != 100 || !got.Chapters[0].Bookmark {
		t.Fatalf("history replacement: %+v", got)
	}
	other := syncDataSnapshot(t, SyncTx{tx: s.tx, userID: f.bob}, 0).Manga[0]
	if !other.Favorite || len(other.History) != 0 || other.Chapters[0].Bookmark {
		t.Fatal("other user modified")
	}
}

func TestSyncDataRestoresDecimalNumbers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id) VALUES(42,?)`, f.source); err != nil {
		t.Fatal(err)
	}
	m := mihon.Manga{Source: 42, URL: "/comic/fiction", Title: "Remote", Favorite: true,
		Chapters: []mihon.Chapter{{URL: "fiction/63.2", Name: "第63.2话", ChapterNumber: 63.2, Read: true}}}
	if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
		t.Fatal(err)
	}
	var got float64
	if err := s.tx.QueryRowContext(ctx, `SELECT number FROM chapter WHERE url = 'fiction/63.2'`).Scan(&got); err != nil || got != 63.2 {
		t.Fatalf("chapter number = %v, %v", got, err)
	}
}

func TestSyncDataAliasAndRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id,chapter_url_rule) VALUES(3,?1,'comic-uuid-path'),(9,?1,'')`, f.source); err != nil {
		t.Fatal(err)
	}
	const url = "fiction/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00"
	if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{{Source: 3, URL: "/comic/fiction", History: []mihon.History{{URL: "/comic/" + url, LastRead: 1000}}}}}); err != nil {
		t.Fatal(err)
	}
	got := syncDataSnapshot(t, s, 0).Manga[0]
	if got.Source != 9 || len(got.History) != 1 || got.History[0].URL != url || len(got.Chapters) != 3 {
		t.Fatalf("history alias: %+v", got)
	}
	if err := s.tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if b := syncDataSnapshot(t, syncDataTx(t, f.db, f.alice), 1); len(b.Manga) != 0 {
		t.Fatal("transaction not rolled back")
	}
}

func TestSyncDataForeignSourceAndCategoryOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	other, err := f.db.CreateCategory(ctx, f.bob, "Other")
	if err != nil {
		t.Fatal(err)
	}
	s := syncDataTx(t, f.db, f.alice)
	b := &mihon.Backup{
		Sources: []mihon.Source{{SourceID: 99, Name: "Fictional"}},
		Manga: []mihon.Manga{{Source: 99, URL: "/new", Title: "New", Favorite: true, Unknown: []byte{0x50, 1},
			Meta: map[string]string{"note": "private"}, Chapters: []mihon.Chapter{{URL: "/first", Read: true}}}},
	}
	if err := s.Apply(ctx, b); err != nil {
		t.Fatal(err)
	}
	out := syncDataSnapshot(t, s, 1)
	if len(out.Sources) != 1 || out.Sources[0].Name != "Fictional" || len(out.Manga) != 1 || out.Manga[0].Source != 99 || len(out.Manga[0].Chapters) != 1 || !out.Manga[0].Chapters[0].Read {
		t.Fatalf("new manga: %+v", out)
	}
	b.Manga[0].Categories = []int64{int64(other.ID)}
	if err := s.Apply(ctx, b); !isForeignKeyViolation(err) {
		t.Fatalf("other user's category: %v", err)
	}
}

func TestSyncDataSnapshotReadDurationAndOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	s := syncDataTx(t, f.db, f.alice)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO source_alias(mihon_id, source_id) VALUES (42, ?)`, f.source)
	// Add extra chapters with tied source_order values to verify (source_order, id) sorting.
	exec(`UPDATE chapter SET source_order = 2 WHERE id = ?`, f.chapters[0])
	exec(`UPDATE chapter SET source_order = 1 WHERE id = ?`, f.chapters[1])
	exec(`INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at) VALUES
		(9001, ?1, 'fiction/a', 'A', 3, 1, 1000),
		(9002, ?1, 'fiction/b', 'B', 4, 2, 1000),
		(9003, ?1, 'fiction/c', 'C', 5, 0, 1000)`, f.manga)

	// f.chapters[0]: local before, at same read_at, and after imported => 200 + 300 + (800-500) + 400 = 1200.
	// f.chapters[1]: chapter_state.last_read_at set, no read_event => ReadDuration 0.
	// 9001: imported smaller than local before it => 600 + max(0, 400-600) + 100 = 700.
	// 9002: chapter_state with NULL last_read_at + read_event => omitted from History.
	// 9003: last_read_at set with zero-duration read_event => ReadDuration 0.
	exec(`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at) VALUES
		(?1, ?2, 1, 0, 5, 1500, 2000),
		(?1, ?3, 1, 0, 5, 2500, 2000),
		(?1, 9001, 1, 0, 5, 3500, 2000),
		(?1, 9002, 0, 1, 0, NULL, 2000),
		(?1, 9003, 1, 0, 5, 4500, 2000)`, f.alice, f.chapters[0], f.chapters[1])
	exec(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES
		(?1, ?2, 1000, 200, 0),
		(?1, ?2, 2000, 300, 0),
		(?1, ?2, 2000, 800, 1),
		(?1, ?2, 3000, 400, 0),
		(?1, 9001, 1000, 600, 0),
		(?1, 9001, 2000, 400, 1),
		(?1, 9001, 3000, 100, 0),
		(?1, 9002, 5000, 999, 0),
		(?1, 9003, 4500, 0, 0)`, f.alice, f.chapters[0])

	got := syncDataSnapshot(t, s, 0).Manga[0]
	wantChapters := []string{"fiction/c", "fiction/2", "fiction/a", "fiction/1", "fiction/b"}
	if len(got.Chapters) != len(wantChapters) {
		t.Fatalf("got %d chapters, want %d: %+v", len(got.Chapters), len(wantChapters), got.Chapters)
	}
	for i, url := range wantChapters {
		if got.Chapters[i].URL != url {
			t.Errorf("chapter[%d].URL = %q, want %q", i, got.Chapters[i].URL, url)
		}
	}
	wantHistory := []mihon.History{
		{URL: "fiction/c", LastRead: 4500, ReadDuration: 0},
		{URL: "fiction/2", LastRead: 2500, ReadDuration: 0},
		{URL: "fiction/a", LastRead: 3500, ReadDuration: 700},
		{URL: "fiction/1", LastRead: 1500, ReadDuration: 1200},
	}
	if !reflect.DeepEqual(got.History, wantHistory) {
		t.Fatalf("History =\n %+v\nwant\n %+v", got.History, wantHistory)
	}
}
