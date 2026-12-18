package store

import (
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
	ctx := t.Context()
	f := newFixture(t)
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

func TestSyncDataAliasAndRollback(t *testing.T) {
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
