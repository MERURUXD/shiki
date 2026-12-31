package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/syncyomi"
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

func TestSyncDataSnapshotSanitizesLegacyNonFiniteNumbers(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id) VALUES (42, ?)`, f.source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at) VALUES
		(9101, ?1, 'fiction/legacy-posinf', 'Legacy +Inf', 9e999, 10, 1000),
		(9102, ?1, 'fiction/legacy-neginf', 'Legacy -Inf', -9e999, 11, 1000),
		(9103, ?1, 'fiction/legacy-ok', 'Legacy OK', 63.2, 12, 1000)`, f.manga); err != nil {
		t.Fatal(err)
	}

	b := syncDataSnapshot(t, s, 0)
	byURL := make(map[string]float32, len(b.Manga[0].Chapters))
	for _, c := range b.Manga[0].Chapters {
		byURL[c.URL] = c.ChapterNumber
	}
	for _, tc := range []struct {
		url  string
		want float32
	}{
		{"fiction/legacy-posinf", -1},
		{"fiction/legacy-neginf", -1},
		{"fiction/legacy-ok", 63.2},
	} {
		got := byURL[tc.url]
		if math.IsNaN(float64(got)) || math.IsInf(float64(got), 0) || got != tc.want {
			t.Errorf("Snapshot chapter %q number = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestSyncDataSanitizesOutOfRangeTimestamps(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	clearSyncPresets(t, f)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Bounds")
	if err != nil {
		t.Fatal(err)
	}
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id) VALUES (42, ?)`, f.source); err != nil {
		t.Fatal(err)
	}
	overMax := maxMillis + 1000
	m := mihon.Manga{
		Source:     42,
		URL:        "/comic/fiction",
		Title:      "Fiction",
		Favorite:   true,
		DateAdded:  overMax,
		Categories: []int64{int64(cat.ID)},
		Chapters: []mihon.Chapter{
			{URL: "fiction/over-ts", Name: "Over", ChapterNumber: 10, DateFetch: overMax, DateUpload: overMax},
			{URL: "fiction/neg-ts", Name: "Neg", ChapterNumber: 11, DateFetch: -500, DateUpload: -500},
			{URL: "fiction/ok-ts", Name: "OK", ChapterNumber: 12, DateFetch: 1700000000000, DateUpload: 1700000000000},
		},
	}
	beforeOver := now()
	if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
		t.Fatal(err)
	}
	afterOver := now()

	var addedAt, catAddedAt int64
	if err := s.tx.QueryRowContext(ctx, `SELECT added_at FROM library_entry WHERE user_id = ? AND manga_id = ?`, f.alice, f.manga).Scan(&addedAt); err != nil {
		t.Fatal(err)
	}
	if addedAt < beforeOver || addedAt > afterOver {
		t.Errorf("library_entry.added_at for >maxMillis = %d, want within [%d, %d]", addedAt, beforeOver, afterOver)
	}
	if err := s.tx.QueryRowContext(ctx, `SELECT added_at FROM category_manga WHERE user_id = ? AND category_id = ? AND manga_id = ?`, f.alice, cat.ID, f.manga).Scan(&catAddedAt); err != nil {
		t.Fatal(err)
	}
	if catAddedAt < beforeOver || catAddedAt > afterOver {
		t.Errorf("category_manga.added_at for >maxMillis = %d, want within [%d, %d]", catAddedAt, beforeOver, afterOver)
	}

	// Negative DateAdded also falls back to stamp.
	m.DateAdded = -12345
	m.Chapters = nil
	beforeNeg := now()
	if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
		t.Fatal(err)
	}
	afterNeg := now()
	if err := s.tx.QueryRowContext(ctx, `SELECT added_at FROM library_entry WHERE user_id = ? AND manga_id = ?`, f.alice, f.manga).Scan(&addedAt); err != nil {
		t.Fatal(err)
	}
	if addedAt < beforeNeg || addedAt > afterNeg {
		t.Errorf("library_entry.added_at for <0 = %d, want within [%d, %d]", addedAt, beforeNeg, afterNeg)
	}

	// DateAdded == 0 preserves existing behavior.
	m.DateAdded = 0
	if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
		t.Fatal(err)
	}
	if err := s.tx.QueryRowContext(ctx, `SELECT added_at FROM library_entry WHERE user_id = ? AND manga_id = ?`, f.alice, f.manga).Scan(&addedAt); err != nil {
		t.Fatal(err)
	}
	if addedAt != 0 {
		t.Errorf("library_entry.added_at for 0 = %d, want 0", addedAt)
	}

	// Check chapter fetched_at and uploaded_at bounds.
	for _, tc := range []struct {
		url        string
		wantUpload sql.NullInt64
		wantFetch  int64 // 0 means must be within (0, maxMillis]
	}{
		{"fiction/over-ts", sql.NullInt64{}, 0},
		{"fiction/neg-ts", sql.NullInt64{}, 0},
		{"fiction/ok-ts", sql.NullInt64{Int64: 1700000000000, Valid: true}, 1700000000000},
	} {
		var fetched int64
		var uploaded sql.NullInt64
		if err := s.tx.QueryRowContext(ctx, `SELECT fetched_at, uploaded_at FROM chapter WHERE manga_id = ? AND url = ?`, f.manga, tc.url).Scan(&fetched, &uploaded); err != nil {
			t.Fatalf("query %q: %v", tc.url, err)
		}
		if uploaded != tc.wantUpload {
			t.Errorf("%q uploaded_at = %+v, want %+v", tc.url, uploaded, tc.wantUpload)
		}
		if tc.wantFetch != 0 {
			if fetched != tc.wantFetch {
				t.Errorf("%q fetched_at = %d, want %d", tc.url, fetched, tc.wantFetch)
			}
		} else if fetched <= 0 || fetched > maxMillis {
			t.Errorf("%q fetched_at = %d, want within (0, %d]", tc.url, fetched, maxMillis)
		}
	}

	if err := s.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	chs, _, err := f.db.ChaptersOf(ctx, f.alice, []model.MangaID{f.manga})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(chs); err != nil {
		t.Fatalf("json.Marshal(chapters) failed: %v", err)
	}
}

func TestMigrationSanitizesNonFiniteChapterNumbers(t *testing.T) {
	beforeMig := now()
	db := upgradeFrom(t, 43,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0), (2, 'bob', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fiction', 'plugin', 'Fiction')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/a', 'A', 0), (2, 1, '/b', 'B', 0), (3, 1, '/c', 'C', 0)`,
		`INSERT INTO category (id, user_id, name, sort) VALUES (10, 1, 'Shelf', 0)`,
		`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES
			(1, 1, 253402300800999),
			(1, 2, -5000),
			(1, 3, 1700000000000)`,
		`INSERT INTO category_manga (user_id, category_id, manga_id, added_at) VALUES
			(1, 10, 1, 253402300800999),
			(1, 10, 2, -5000),
			(1, 10, 3, 1700000000000)`,
		`INSERT INTO chapter (id, manga_id, url, name, number, fetched_at, uploaded_at) VALUES
			(1, 1, '/posinf', '+Inf', 9e999, 253402300800999, 253402300800999),
			(2, 1, '/neginf', '-Inf', -9e999, -100, -100),
			(3, 1, '/dec', '63.2', 63.2, 1000, 0),
			(4, 1, '/unknown', 'Extra', -1, 1000, 1700000000000),
			(5, 1, '/zero', 'Zero', 0, 0, NULL)`,
	)
	afterMig := now()
	type wantChapter struct {
		num      float64
		fetched  int64
		uploaded sql.NullInt64
	}
	want := map[int]wantChapter{
		1: {-1, 0, sql.NullInt64{}},
		2: {-1, 0, sql.NullInt64{}},
		3: {63.2, 1000, sql.NullInt64{}},
		4: {-1, 1000, sql.NullInt64{Int64: 1700000000000, Valid: true}},
		5: {0, 0, sql.NullInt64{}},
	}
	checkRows := func(label string) {
		t.Helper()
		rows, err := db.r.Query(`SELECT id, number, fetched_at, uploaded_at FROM chapter ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var id int
			var num float64
			var fetched int64
			var uploaded sql.NullInt64
			if err := rows.Scan(&id, &num, &fetched, &uploaded); err != nil {
				t.Fatal(err)
			}
			n++
			w := want[id]
			if math.IsNaN(num) || math.IsInf(num, 0) || num != w.num {
				t.Errorf("%s: chapter %d number = %v, want %v", label, id, num, w.num)
			}
			if fetched != w.fetched {
				t.Errorf("%s: chapter %d fetched_at = %d, want %d", label, id, fetched, w.fetched)
			}
			if uploaded != w.uploaded {
				t.Errorf("%s: chapter %d uploaded_at = %+v, want %+v", label, id, uploaded, w.uploaded)
			}
		}
		if err := rows.Err(); err != nil || n != len(want) {
			t.Fatalf("%s: read %d rows, err=%v", label, n, err)
		}

		for _, table := range []string{"library_entry", "category_manga"} {
			for _, mid := range []int{1, 2} {
				var added int64
				if err := db.r.QueryRow(`SELECT added_at FROM `+table+` WHERE user_id = 1 AND manga_id = ?`, mid).Scan(&added); err != nil {
					t.Fatalf("%s: query %s manga %d: %v", label, table, mid, err)
				}
				if added < beforeMig || added > afterMig {
					t.Errorf("%s: %s manga %d added_at = %d, want within [%d, %d]", label, table, mid, added, beforeMig, afterMig)
				}
			}
			var okAdded int64
			if err := db.r.QueryRow(`SELECT added_at FROM ` + table + ` WHERE user_id = 1 AND manga_id = 3`).Scan(&okAdded); err != nil {
				t.Fatalf("%s: query %s manga 3: %v", label, table, err)
			}
			if okAdded != 1700000000000 {
				t.Errorf("%s: %s manga 3 added_at = %d, want 1700000000000", label, table, okAdded)
			}
		}
	}
	checkRows("after migration 0044")

	// Capture sanitized added_at values to confirm idempotent replay leaves them unchanged.
	var lib1Before, cat1Before int64
	if err := db.r.QueryRow(`SELECT added_at FROM library_entry WHERE user_id = 1 AND manga_id = 1`).Scan(&lib1Before); err != nil {
		t.Fatal(err)
	}
	if err := db.r.QueryRow(`SELECT added_at FROM category_manga WHERE user_id = 1 AND manga_id = 1`).Scan(&cat1Before); err != nil {
		t.Fatal(err)
	}

	// Re-running the migration SQL must be a no-op (idempotent).
	sqlBytes, err := migrationFS.ReadFile("migrations/0044_sanitize_chapter_number.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.w.Exec(string(sqlBytes)); err != nil {
		t.Fatal(err)
	}
	checkRows("after idempotent replay")
	var lib1After, cat1After int64
	if err := db.r.QueryRow(`SELECT added_at FROM library_entry WHERE user_id = 1 AND manga_id = 1`).Scan(&lib1After); err != nil {
		t.Fatal(err)
	}
	if err := db.r.QueryRow(`SELECT added_at FROM category_manga WHERE user_id = 1 AND manga_id = 1`).Scan(&cat1After); err != nil {
		t.Fatal(err)
	}
	if lib1After != lib1Before || cat1After != cat1Before {
		t.Errorf("idempotent replay modified added_at: library_entry %d->%d, category_manga %d->%d", lib1Before, lib1After, cat1Before, cat1After)
	}

	// Sanitized chapters must not flood Updates.
	updates, _, err := db.Updates(t.Context(), 1, UpdateCursor{}, 20)
	if err != nil {
		t.Fatalf("Updates after migration 0044: %v", err)
	}
	if len(updates) != 0 {
		t.Errorf("Updates after migration 0044 returned %d entries, want 0", len(updates))
	}

	// Cross-account chapter read and JSON marshaling must succeed.
	chs, _, err := db.ChaptersOf(t.Context(), 2, []model.MangaID{1})
	if err != nil {
		t.Fatalf("bob ChaptersOf after migration 0044: %v", err)
	}
	if _, err := json.Marshal(chs); err != nil {
		t.Fatalf("bob json.Marshal(chapters) after migration 0044: %v", err)
	}
}

func TestReplaceCategoryMembersNilSlice(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	clearSyncPresets(t, f)

	catA, err := f.db.CreateCategory(ctx, f.alice, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{catA.ID}); err != nil {
		t.Fatal(err)
	}

	// Passing a nil category slice must clear all memberships without error.
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, nil); err != nil {
		t.Fatalf("SetMangaCategories(nil): %v", err)
	}
	if got := mangaCategoryRows(t, f.db, f.alice, f.manga); len(got) != 0 {
		t.Fatalf("SetMangaCategories(nil) left category_manga rows: %+v", got)
	}

	// Calling replaceCategoryMembers directly with nil when the user owns zero categories
	// must also succeed (must not misclassify NULL from json_each('null') as a missing category).
	if err := f.db.DeleteCategory(ctx, f.alice, catA.ID); err != nil {
		t.Fatal(err)
	}
	err = f.db.tx(ctx, func(tx *sql.Tx) error {
		_, err := replaceCategoryMembers(ctx, tx, f.alice, []model.MangaID{f.manga}, nil)
		return err
	})
	if err != nil {
		t.Fatalf("replaceCategoryMembers(nil) with zero user categories: %v", err)
	}
}

func TestSyncCanonicalKeysMergesMultiAliasAndGuardsWireDuplicates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	s := syncDataTx(t, f.db, f.alice)
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id,chapter_url_rule) VALUES(100,?1,''),(200,?1,'comic-uuid-path')`, f.source); err != nil {
		t.Fatal(err)
	}
	const chCanon = "fiction/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00"
	const chAlias = "/comic/" + chCanon

	t.Run("merges distinct aliases deterministically", func(t *testing.T) {
		aliasEntry := mihon.Manga{
			Source:     200,
			URL:        "/comic/fiction",
			Title:      "Alias Title",
			Author:     "Alias Author",
			Artist:     "Alias Artist",
			Favorite:   true,
			DateAdded:  1700000001000,
			Categories: []int64{2, 1},
			Unknown:    mihon.SetSyncVersion(nil, "manga", 1, 100, ""),
			Chapters: []mihon.Chapter{{
				URL:          chAlias,
				Name:         "Alias Ch 1",
				Read:         false,
				Bookmark:     true,
				LastPageRead: 15,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, 400, ""),
			}},
			History: []mihon.History{{URL: chAlias, LastRead: 1700000008000, ReadDuration: 250}},
		}
		canonEntry := mihon.Manga{
			Source:     100,
			URL:        "/comic/fiction",
			Title:      "Canon Title",
			Author:     "Canon Author",
			Favorite:   true,
			DateAdded:  1700000003000,
			Categories: []int64{3, 2},
			Unknown:    mihon.SetSyncVersion(nil, "manga", 2, 200, ""),
			Chapters: []mihon.Chapter{{
				URL:          chCanon,
				Name:         "Canon Ch 1",
				Read:         true,
				Bookmark:     false,
				LastPageRead: 7,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 200, ""),
			}},
			History: []mihon.History{{URL: chCanon, LastRead: 1700000004000, ReadDuration: 600}},
		}
		for _, order := range [][]mihon.Manga{
			{aliasEntry, canonEntry},
			{canonEntry, aliasEntry},
		} {
			b := &mihon.SyncBackup{
				Backup: mihon.Backup{Manga: slices.Clone(order)},
				Deletions: []mihon.Deletion{
					{Kind: "manga", Key: "200|/comic/fiction", At: 300},
					{Kind: "history", Key: "200|/comic/fiction\x1f" + chAlias, At: 150},
					{Kind: "history", Key: "100|/comic/fiction\x1f" + chCanon, At: 250},
				},
			}
			if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
				t.Fatalf("canonicalSyncKeys: %v", err)
			}
			if len(b.Manga) != 1 {
				t.Fatalf("merged manga count = %d, want 1", len(b.Manga))
			}
			got := b.Manga[0]
			if got.Source != 100 || !got.Favorite || got.DateAdded != 1700000001000 {
				t.Fatalf("merged manga header = %+v", got)
			}
			// Canonical catalog metadata must win regardless of arrival order, while missing fields fall back to alias.
			if got.Title != "Canon Title" || got.Author != "Canon Author" || got.Artist != "Alias Artist" {
				t.Fatalf("merged catalog metadata = (Title=%q Author=%q Artist=%q), want Canon Title / Canon Author / Alias Artist",
					got.Title, got.Author, got.Artist)
			}
			if !slices.Equal(got.Categories, []int64{1, 2, 3}) {
				t.Fatalf("merged categories = %v, want [1 2 3]", got.Categories)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "manga"); v != 2 || mod != 200 {
				t.Fatalf("merged manga sync version = (%d, %d), want (2, 200)", v, mod)
			}
			if len(got.Chapters) != 1 {
				t.Fatalf("merged chapters count = %d, want 1", len(got.Chapters))
			}
			ch := got.Chapters[0]
			if ch.URL != chCanon || ch.Name != "Canon Ch 1" || !ch.Read || !ch.Bookmark || ch.LastPageRead != 15 {
				t.Fatalf("merged chapter = %+v", ch)
			}
			if v, mod, _ := mihon.SyncVersion(ch.Unknown, "chapter"); v != 4 || mod != 400 {
				t.Fatalf("merged chapter sync version = (%d, %d), want (4, 400)", v, mod)
			}
			if len(got.History) != 1 || got.History[0].URL != chCanon || got.History[0].LastRead != 1700000008000 || got.History[0].ReadDuration != 600 {
				t.Fatalf("merged history = %+v", got.History)
			}
			// Stale manga deletion for live favorite must be dropped; duplicate history deletions must collapse to max At=250.
			wantDel := []mihon.Deletion{{Kind: "history", Key: "100|/comic/fiction\x1f" + chCanon, At: 250}}
			if !reflect.DeepEqual(b.Deletions, wantDel) {
				t.Fatalf("merged deletions = %+v, want %+v", b.Deletions, wantDel)
			}
		}
	})

	t.Run("adopts unfavorite only when canonical source has strictly newer Modified", func(t *testing.T) {
		for _, order := range [][]mihon.Manga{
			{
				{Source: 200, URL: "/comic/fiction", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 9, 200, "")},
				{Source: 100, URL: "/comic/fiction", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 300, "")},
			},
			{
				{Source: 100, URL: "/comic/fiction", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 300, "")},
				{Source: 200, URL: "/comic/fiction", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 9, 200, "")},
			},
		} {
			b := &mihon.SyncBackup{Backup: mihon.Backup{Manga: order}}
			if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
				t.Fatalf("canonicalSyncKeys: %v", err)
			}
			if len(b.Manga) != 1 || b.Manga[0].Favorite {
				t.Fatalf("expected canonical newer-Modified unfavorite to win, got %+v", b.Manga)
			}
			if v, mod, _ := mihon.SyncVersion(b.Manga[0].Unknown, "manga"); v != 9 || mod != 300 {
				t.Fatalf("merged version = (%d, %d), want (9, 300)", v, mod)
			}
		}
	})

	t.Run("keeps favorite over non-canonical, equal-Modified, or older-Modified canonical unfavorite", func(t *testing.T) {
		cases := [][]mihon.Manga{
			{
				{Source: 100, URL: "/comic/fiction", Title: "Canon Title", Favorite: true, Categories: []int64{4}, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 100, "")},
				{Source: 200, URL: "/comic/fiction", Title: "Alias Title", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 9, 900, "")},
			},
			{
				{Source: 200, URL: "/comic/fiction", Title: "Alias Title", Favorite: true, Categories: []int64{4}, Unknown: mihon.SetSyncVersion(nil, "manga", 2, 200, "")},
				{Source: 100, URL: "/comic/fiction", Title: "Canon Title", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 2, 200, "")},
			},
			// Canonical unfavorite has higher per-key Version (9) but older Modified (100 < 500): alias favorite survives.
			{
				{Source: 200, URL: "/comic/fiction", Title: "Alias Title", Favorite: true, Categories: []int64{4}, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 500, "")},
				{Source: 100, URL: "/comic/fiction", Title: "Canon Title", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 9, 100, "")},
			},
			{
				{Source: 100, URL: "/comic/fiction", Title: "Canon Title", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 9, 100, "")},
				{Source: 200, URL: "/comic/fiction", Title: "Alias Title", Favorite: true, Categories: []int64{4}, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 500, "")},
			},
		}
		for _, manga := range cases {
			b := &mihon.SyncBackup{Backup: mihon.Backup{Manga: manga}}
			if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
				t.Fatalf("canonicalSyncKeys: %v", err)
			}
			if len(b.Manga) != 1 || !b.Manga[0].Favorite || !slices.Equal(b.Manga[0].Categories, []int64{4}) || b.Manga[0].Title != "Canon Title" {
				t.Fatalf("expected live favorite with canonical metadata to survive, got %+v", b.Manga)
			}
		}
	})

	t.Run("rejects true wire duplicates with same raw source and url", func(t *testing.T) {
		b := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{
					{Source: 100, URL: "/comic/fiction", Favorite: true},
					{Source: 100, URL: "/comic/fiction", Favorite: true},
				},
			},
		}
		if err := s.canonicalSyncKeys(ctx, b, nil); err == nil {
			t.Fatal("expected ambiguous sync identity error for duplicate raw wire manga")
		}
	})

	t.Run("rejects intra-manga duplicate chapters and history", func(t *testing.T) {
		bCh := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   200,
					URL:      "/comic/fiction",
					Favorite: true,
					Chapters: []mihon.Chapter{{URL: chAlias}, {URL: chCanon}},
				}},
			},
		}
		if err := s.canonicalSyncKeys(ctx, bCh, nil); err == nil {
			t.Fatal("expected ambiguous sync chapter error")
		}
		bHist := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   200,
					URL:      "/comic/fiction",
					Favorite: true,
					History:  []mihon.History{{URL: chAlias, LastRead: 1000}, {URL: chCanon, LastRead: 2000}},
				}},
			},
		}
		if err := s.canonicalSyncKeys(ctx, bHist, nil); err == nil {
			t.Fatal("expected ambiguous sync history error")
		}
	})

	t.Run("filters stale alias chapter and history superseded by deletion tombstones", func(t *testing.T) {
		b := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   200,
					URL:      "/comic/fiction",
					Favorite: true,
					Chapters: []mihon.Chapter{
						{URL: chAlias, Read: true, LastPageRead: 12, Unknown: mihon.SetSyncVersion(nil, "chapter", 1, 500, "")},
						{URL: "/comic/fiction/ch2", Read: true, LastPageRead: 8, Unknown: mihon.SetSyncVersion(nil, "chapter", 2, 900, "")},
					},
					History: []mihon.History{
						{URL: chAlias, LastRead: 500_000},
						{URL: "/comic/fiction/ch2", LastRead: 900_000},
					},
				}},
			},
			Deletions: []mihon.Deletion{
				{Kind: "chapter", Key: "100|/comic/fiction\x1f" + chCanon, At: 600},
				{Kind: "chapter", Key: "100|/comic/fiction\x1f/comic/fiction/ch2", At: 600},
				{Kind: "history", Key: "100|/comic/fiction\x1f" + chCanon, At: 600},
				{Kind: "history", Key: "100|/comic/fiction\x1f/comic/fiction/ch2", At: 600},
			},
		}
		if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
			t.Fatalf("canonicalSyncKeys: %v", err)
		}
		if len(b.Manga) != 1 {
			t.Fatalf("expected 1 manga, got %+v", b.Manga)
		}
		// Stale chCanon (mod=500 <= at=600) must be stripped; newer ch2 (mod=900 > at=600) must be kept.
		if len(b.Manga[0].Chapters) != 1 || b.Manga[0].Chapters[0].URL != "/comic/fiction/ch2" {
			t.Fatalf("chapters = %+v, want only /comic/fiction/ch2", b.Manga[0].Chapters)
		}
		if len(b.Manga[0].History) != 1 || b.Manga[0].History[0].URL != "/comic/fiction/ch2" {
			t.Fatalf("history = %+v, want only /comic/fiction/ch2", b.Manga[0].History)
		}

		// Live canonical chapter (100|, older mod=500, high ver=7) + newer alias deletion (200|, at=600):
		// dirty canonical chapter must be spared so accept() inherits the canonical version floor,
		// non-dirty chapter remains pruned, and history is always pruned (no wire Version; remove()
		// already preserves dirty local history and preflight r.sent guarantees next-round emission).
		bDirtyCanon := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   100,
					URL:      "/comic/fiction",
					Favorite: true,
					Chapters: []mihon.Chapter{
						{URL: chCanon, Read: true, LastPageRead: 12, Unknown: mihon.SetSyncVersion(nil, "chapter", 7, 500, "")},
						{URL: "/comic/fiction/ch3", Read: true, LastPageRead: 4, Unknown: mihon.SetSyncVersion(nil, "chapter", 2, 500, "")},
					},
					History: []mihon.History{
						{URL: chCanon, LastRead: 500_000},
						{URL: "/comic/fiction/ch3", LastRead: 500_000},
					},
				}},
			},
			Deletions: []mihon.Deletion{
				{Kind: "chapter", Key: "200|/comic/fiction\x1f" + chAlias, At: 600},
				{Kind: "chapter", Key: "200|/comic/fiction\x1f/comic/fiction/ch3", At: 600},
				{Kind: "history", Key: "200|/comic/fiction\x1f" + chAlias, At: 600},
				{Kind: "history", Key: "200|/comic/fiction\x1f/comic/fiction/ch3", At: 600},
			},
		}
		dirty := map[string]bool{
			"c100|/comic/fiction\x1f" + chCanon: true,
			"h100|/comic/fiction\x1f" + chCanon: true,
		}
		if err := s.canonicalSyncKeys(ctx, bDirtyCanon, dirty); err != nil {
			t.Fatalf("canonicalSyncKeys dirty canonical: %v", err)
		}
		if len(bDirtyCanon.Manga[0].Chapters) != 1 || bDirtyCanon.Manga[0].Chapters[0].URL != chCanon {
			t.Fatalf("dirty canonical chapters = %+v, want only %s preserved", bDirtyCanon.Manga[0].Chapters, chCanon)
		}
		if v, mod, _ := mihon.SyncVersion(bDirtyCanon.Manga[0].Chapters[0].Unknown, "chapter"); v != 7 || mod != 500 {
			t.Fatalf("dirty canonical chapter version = (%d, %d), want (7, 500)", v, mod)
		}
		if len(bDirtyCanon.Manga[0].History) != 0 {
			t.Fatalf("dirty history = %+v, want pruned (history has no wire Version)", bDirtyCanon.Manga[0].History)
		}

		// Stale alias-only chapter (200|, ver=9, mod=500) + canonical deletion (100|, at=600):
		// must be pruned even when dirty so alias 200|'s Version=9 and Value never pollute canonical 100|.
		bDirtyAliasOnly := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   200,
					URL:      "/comic/fiction",
					Favorite: true,
					Chapters: []mihon.Chapter{
						{URL: chAlias, Read: true, LastPageRead: 12, Unknown: mihon.SetSyncVersion(nil, "chapter", 9, 500, "")},
					},
					History: []mihon.History{
						{URL: chAlias, LastRead: 500_000},
					},
				}},
			},
			Deletions: []mihon.Deletion{
				{Kind: "chapter", Key: "100|/comic/fiction\x1f" + chCanon, At: 600},
				{Kind: "history", Key: "100|/comic/fiction\x1f" + chCanon, At: 600},
			},
		}
		if err := s.canonicalSyncKeys(ctx, bDirtyAliasOnly, dirty); err != nil {
			t.Fatalf("canonicalSyncKeys dirty alias-only: %v", err)
		}
		if len(bDirtyAliasOnly.Manga[0].Chapters) != 0 {
			t.Fatalf("dirty alias-only chapters = %+v, want pruned", bDirtyAliasOnly.Manga[0].Chapters)
		}
		if len(bDirtyAliasOnly.Manga[0].History) != 0 {
			t.Fatalf("dirty alias-only history = %+v, want pruned", bDirtyAliasOnly.Manga[0].History)
		}

		// When both live canonical (100|, ver=5, mod=500) and stale alias (200|, ver=9, mod=500)
		// coexist with a newer deletion (at=600) and dirty=true, the spared chapter must keep
		// canonical ver=5 rather than mixing alias ver=9.
		bDirtyBoth := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{
					{
						Source:   100,
						URL:      "/comic/fiction",
						Favorite: true,
						Chapters: []mihon.Chapter{
							{URL: chCanon, Read: false, LastPageRead: 10, Unknown: mihon.SetSyncVersion(nil, "chapter", 5, 500, "")},
						},
					},
					{
						Source:   200,
						URL:      "/comic/fiction",
						Favorite: true,
						Chapters: []mihon.Chapter{
							{URL: chAlias, Read: true, LastPageRead: 15, Unknown: mihon.SetSyncVersion(nil, "chapter", 9, 500, "")},
						},
					},
				},
			},
			Deletions: []mihon.Deletion{
				{Kind: "chapter", Key: "200|/comic/fiction\x1f" + chAlias, At: 600},
			},
		}
		if err := s.canonicalSyncKeys(ctx, bDirtyBoth, dirty); err != nil {
			t.Fatalf("canonicalSyncKeys dirty both: %v", err)
		}
		if len(bDirtyBoth.Manga) != 1 || len(bDirtyBoth.Manga[0].Chapters) != 1 {
			t.Fatalf("dirty both chapters = %+v, want 1 spared canonical chapter", bDirtyBoth.Manga)
		}
		if v, mod, _ := mihon.SyncVersion(bDirtyBoth.Manga[0].Chapters[0].Unknown, "chapter"); v != 5 || mod != 500 {
			t.Fatalf("dirty both spared version = (%d, %d), want canonical (5, 500) without alias ver=9", v, mod)
		}
	})

	t.Run("canonical newer chapter state supersedes stale alias read bookmark and page", func(t *testing.T) {
		aliasEntry := mihon.Manga{
			Source:   200,
			URL:      "/comic/fiction",
			Title:    "Alias Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 200, ""),
			Chapters: []mihon.Chapter{{
				URL:          chAlias,
				Name:         "Alias Ch 1",
				Scanlator:    "Alias Scan",
				Read:         true,
				Bookmark:     true,
				LastPageRead: 20,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, 200, ""),
			}},
		}
		canonEntry := mihon.Manga{
			Source:   100,
			URL:      "/comic/fiction",
			Title:    "Canon Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 2, 500, ""),
			Chapters: []mihon.Chapter{{
				URL:          chCanon,
				Name:         "Canon Ch 1",
				Read:         false,
				Bookmark:     false,
				LastPageRead: 3,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
			}},
		}
		for _, order := range [][]mihon.Manga{
			{aliasEntry, canonEntry},
			{canonEntry, aliasEntry},
		} {
			b := &mihon.SyncBackup{Backup: mihon.Backup{Manga: slices.Clone(order)}}
			if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
				t.Fatalf("canonicalSyncKeys: %v", err)
			}
			if len(b.Manga) != 1 || len(b.Manga[0].Chapters) != 1 {
				t.Fatalf("unexpected merged backup: %+v", b.Manga)
			}
			ch := b.Manga[0].Chapters[0]
			if ch.URL != chCanon || ch.Read || ch.Bookmark || ch.LastPageRead != 3 {
				t.Fatalf("merged chapter = %+v, want Read=false Bookmark=false LastPageRead=3", ch)
			}
			if ch.Name != "Canon Ch 1" || ch.Scanlator != "Alias Scan" {
				t.Fatalf("merged chapter catalog = (Name=%q Scanlator=%q), want Canon Ch 1 / Alias Scan", ch.Name, ch.Scanlator)
			}
			if v, mod, _ := mihon.SyncVersion(ch.Unknown, "chapter"); v != 2 || mod != 500 {
				t.Fatalf("merged chapter version = (%d, %d), want (2, 500)", v, mod)
			}
		}

		// Equal Modified keeps monotonic union so same-second concurrent progress is never dropped.
		tieCanon := canonEntry
		tieCanon.Chapters = []mihon.Chapter{{
			URL:          chCanon,
			Name:         "Canon Ch 1",
			Read:         false,
			Bookmark:     false,
			LastPageRead: 3,
			Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 200, ""),
		}}
		bTie := &mihon.SyncBackup{Backup: mihon.Backup{Manga: []mihon.Manga{aliasEntry, tieCanon}}}
		if err := s.canonicalSyncKeys(ctx, bTie, nil); err != nil {
			t.Fatalf("canonicalSyncKeys tie: %v", err)
		}
		chTie := bTie.Manga[0].Chapters[0]
		if !chTie.Read || !chTie.Bookmark || chTie.LastPageRead != 20 {
			t.Fatalf("equal-Modified tie chapter = %+v, want monotonic union Read=true Bookmark=true LastPageRead=20", chTie)
		}
	})

	t.Run("three mihon_ids OR-union non-canonical aliases for chapter missing from canonical", func(t *testing.T) {
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id,source_id,chapter_url_rule) VALUES(300,?1,'comic-uuid-path')`, f.source); err != nil {
			t.Fatal(err)
		}
		const chMissingCanon = "fiction/chapter/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
		const chMissingAlias = "/comic/" + chMissingCanon

		canonEntry := mihon.Manga{
			Source:   100,
			URL:      "/comic/fiction",
			Title:    "Canon Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 2, 500, ""),
			Chapters: []mihon.Chapter{{
				URL:          chCanon,
				Name:         "Canon Ch 1",
				Read:         false,
				Bookmark:     false,
				LastPageRead: 3,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
			}},
		}
		aliasA := mihon.Manga{
			Source:   200,
			URL:      "/comic/fiction",
			Title:    "Alias A Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 200, ""),
			Chapters: []mihon.Chapter{
				{
					URL:          chAlias,
					Name:         "Alias A Ch 1",
					Read:         true,
					Bookmark:     true,
					LastPageRead: 20,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 8, 200, ""),
				},
				{
					URL:          chMissingAlias,
					Name:         "Alias A Ch 2",
					Read:         false,
					Bookmark:     true,
					LastPageRead: 18,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 5, 400, ""),
				},
			},
		}
		aliasB := mihon.Manga{
			Source:   300,
			URL:      "/comic/fiction",
			Title:    "Alias B Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 300, ""),
			Chapters: []mihon.Chapter{
				{
					URL:          chAlias,
					Name:         "Alias B Ch 1",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 15,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, 300, ""),
				},
				{
					URL:          chMissingAlias,
					Name:         "Alias B Ch 2",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 10,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 6, 300, ""),
				},
			},
		}

		perms := [][]mihon.Manga{
			{canonEntry, aliasA, aliasB},
			{canonEntry, aliasB, aliasA},
			{aliasA, canonEntry, aliasB},
			{aliasA, aliasB, canonEntry},
			{aliasB, canonEntry, aliasA},
			{aliasB, aliasA, canonEntry},
		}
		for pi, order := range perms {
			b := &mihon.SyncBackup{Backup: mihon.Backup{Manga: slices.Clone(order)}}
			if err := s.canonicalSyncKeys(ctx, b, nil); err != nil {
				t.Fatalf("perm %d canonicalSyncKeys: %v", pi, err)
			}
			if len(b.Manga) != 1 || len(b.Manga[0].Chapters) != 2 {
				t.Fatalf("perm %d unexpected merged backup: %+v", pi, b.Manga)
			}
			byURL := make(map[string]mihon.Chapter, 2)
			for _, ch := range b.Manga[0].Chapters {
				byURL[ch.URL] = ch
			}
			ch1, ok := byURL[chCanon]
			if !ok {
				t.Fatalf("perm %d missing canonical chapter %s", pi, chCanon)
			}
			if ch1.Read || ch1.Bookmark || ch1.LastPageRead != 3 {
				t.Fatalf("perm %d canonical chapter = %+v, want Read=false Bookmark=false LastPageRead=3", pi, ch1)
			}
			if v, mod, _ := mihon.SyncVersion(ch1.Unknown, "chapter"); v != 2 || mod != 500 {
				t.Fatalf("perm %d canonical chapter version = (%d, %d), want (2, 500)", pi, v, mod)
			}
			ch2, ok := byURL[chMissingCanon]
			if !ok {
				t.Fatalf("perm %d missing alias-only chapter %s", pi, chMissingCanon)
			}
			if !ch2.Read || !ch2.Bookmark || ch2.LastPageRead != 18 {
				t.Fatalf("perm %d alias-only chapter = %+v, want OR-union Read=true Bookmark=true LastPageRead=18", pi, ch2)
			}
			if v, mod, _ := mihon.SyncVersion(ch2.Unknown, "chapter"); v != 6 || mod != 400 {
				t.Fatalf("perm %d alias-only chapter version = (%d, %d), want (6, 400)", pi, v, mod)
			}
		}

		// Canonical entry with zero chapters must still OR-union subsequent non-canonical aliases.
		emptyCanon := canonEntry
		emptyCanon.Chapters = nil
		bEmpty := &mihon.SyncBackup{Backup: mihon.Backup{Manga: []mihon.Manga{emptyCanon, aliasA, aliasB}}}
		if err := s.canonicalSyncKeys(ctx, bEmpty, nil); err != nil {
			t.Fatalf("empty canonical canonicalSyncKeys: %v", err)
		}
		byURL := make(map[string]mihon.Chapter, len(bEmpty.Manga[0].Chapters))
		for _, ch := range bEmpty.Manga[0].Chapters {
			byURL[ch.URL] = ch
		}
		ch2 := byURL[chMissingCanon]
		if !ch2.Read || !ch2.Bookmark || ch2.LastPageRead != 18 {
			t.Fatalf("empty canonical alias-only chapter = %+v, want OR-union Read=true Bookmark=true LastPageRead=18", ch2)
		}
	})

	t.Run("three mihon_ids chapter merge is order-independent across straddling timestamps and tombstones", func(t *testing.T) {
		const (
			chStraddleNewer = "fiction/chapter/22222222-1111-4111-8111-111111111111"
			chStraddleEqual = "fiction/chapter/33333333-1111-4111-8111-111111111111"
			chBothNewer     = "fiction/chapter/44444444-1111-4111-8111-111111111111"
			chRevoked       = "fiction/chapter/55555555-1111-4111-8111-111111111111"
			chMissing       = "fiction/chapter/66666666-1111-4111-8111-111111111111"
			chDirtyTomb     = "fiction/chapter/77777777-1111-4111-8111-111111111111"
			chPrunedTomb    = "fiction/chapter/88888888-1111-4111-8111-111111111111"
		)
		aliasURL := func(u string) string { return "/comic/" + u }

		// Construct completely independent input structs for each permutation.
		makeEntries := func() [3]mihon.Manga {
			canon := mihon.Manga{
				Source:   100,
				URL:      "/comic/fiction",
				Title:    "Canon Title",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 2, 500, ""),
				Chapters: []mihon.Chapter{
					{
						URL:          chStraddleNewer,
						Name:         "Canon Straddle Newer",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 3,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
					},
					{
						URL:          chStraddleEqual,
						Name:         "Canon Straddle Equal",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 4,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
					},
					{
						URL:          chBothNewer,
						Name:         "Canon Both Newer",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 2,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
					},
					{
						URL:          chRevoked,
						Name:         "Canon Revoked",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 1,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 500, ""),
					},
					// chMissing intentionally absent from canonical.
					{
						URL:          chDirtyTomb,
						Name:         "Canon Dirty Tomb",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 5,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 5, 500, ""),
					},
					{
						URL:          chPrunedTomb,
						Name:         "Canon Pruned Tomb",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 9,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, 500, ""),
					},
				},
			}
			aliasOld := mihon.Manga{
				Source:   200,
				URL:      "/comic/fiction",
				Title:    "Alias 200 Title",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 200, ""),
				Chapters: []mihon.Chapter{
					{
						URL:          aliasURL(chStraddleNewer),
						Name:         "Alias200 Straddle Newer",
						Scanlator:    "Scan200",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 20,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 8, 200, ""),
					},
					{
						URL:          aliasURL(chStraddleEqual),
						Name:         "Alias200 Straddle Equal",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 21,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 8, 200, ""),
					},
					{
						URL:          aliasURL(chBothNewer),
						Name:         "Alias200 Both Newer",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 12,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, 700, ""),
					},
					{
						URL:          aliasURL(chRevoked),
						Name:         "Alias200 Revoked",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 19,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 7, 200, ""),
					},
					{
						URL:          aliasURL(chMissing),
						Name:         "Alias200 Missing",
						Read:         false,
						Bookmark:     true,
						LastPageRead: 18,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 5, 400, ""),
					},
					{
						URL:          aliasURL(chDirtyTomb),
						Name:         "Alias200 Dirty Tomb",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 22,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, 200, ""),
					},
					{
						URL:          aliasURL(chPrunedTomb),
						Name:         "Alias200 Pruned Tomb",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 23,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, 200, ""),
					},
				},
			}
			aliasNew := mihon.Manga{
				Source:   300,
				URL:      "/comic/fiction",
				Title:    "Alias 300 Title",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 600, ""),
				Chapters: []mihon.Chapter{
					{
						URL:          aliasURL(chStraddleNewer),
						Name:         "Alias300 Straddle Newer",
						Read:         false,
						Bookmark:     false,
						LastPageRead: 10,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 3, 600, ""),
					},
					{
						URL:          aliasURL(chStraddleEqual),
						Name:         "Alias300 Straddle Equal",
						Read:         false,
						Bookmark:     true,
						LastPageRead: 9,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, 500, ""),
					},
					{
						URL:          aliasURL(chBothNewer),
						Name:         "Alias300 Both Newer",
						Read:         false,
						Bookmark:     true,
						LastPageRead: 15,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 5, 600, ""),
					},
					{
						URL:          aliasURL(chRevoked),
						Name:         "Alias300 Revoked",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 14,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, 300, ""),
					},
					{
						URL:          aliasURL(chMissing),
						Name:         "Alias300 Missing",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 10,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 6, 300, ""),
					},
					{
						URL:          aliasURL(chDirtyTomb),
						Name:         "Alias300 Dirty Tomb",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 17,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 8, 600, ""),
					},
					{
						URL:          aliasURL(chPrunedTomb),
						Name:         "Alias300 Pruned Tomb",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 16,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 8, 600, ""),
					},
				},
			}
			return [3]mihon.Manga{canon, aliasOld, aliasNew}
		}

		permOrders := [][3]int{
			{0, 1, 2},
			{0, 2, 1},
			{1, 0, 2},
			{1, 2, 0},
			{2, 0, 1},
			{2, 1, 0},
		}
		dirty := map[string]bool{
			"c100|/comic/fiction\x1f" + chDirtyTomb: true,
		}
		for _, ord := range permOrders {
			entries := makeEntries()
			b := &mihon.SyncBackup{
				Backup: mihon.Backup{
					Manga: []mihon.Manga{entries[ord[0]], entries[ord[1]], entries[ord[2]]},
				},
				Deletions: []mihon.Deletion{
					{Kind: "chapter", Key: "200|/comic/fiction\x1f" + aliasURL(chDirtyTomb), At: 650},
					{Kind: "chapter", Key: "200|/comic/fiction\x1f" + aliasURL(chPrunedTomb), At: 650},
				},
			}
			if err := s.canonicalSyncKeys(ctx, b, dirty); err != nil {
				t.Fatalf("perm %v canonicalSyncKeys: %v", ord, err)
			}
			if len(b.Manga) != 1 {
				t.Fatalf("perm %v manga count = %d, want 1", ord, len(b.Manga))
			}
			byURL := make(map[string]mihon.Chapter, len(b.Manga[0].Chapters))
			for _, ch := range b.Manga[0].Chapters {
				byURL[ch.URL] = ch
			}
			if _, ok := byURL[chPrunedTomb]; ok {
				t.Fatalf("perm %v expected non-dirty tombstoned chapter %s to be pruned", ord, chPrunedTomb)
			}

			// 1. Straddling (older 200 < canon 500 < newer 600): older alias revoked state must NOT leak in.
			got := byURL[chStraddleNewer]
			if got.Read || got.Bookmark || got.LastPageRead != 10 {
				t.Fatalf("perm %v chStraddleNewer = %+v, want Read=false Bookmark=false LastPageRead=10", ord, got)
			}
			if got.Name != "Canon Straddle Newer" || got.Scanlator != "Scan200" {
				t.Fatalf("perm %v chStraddleNewer catalog = (Name=%q Scanlator=%q), want Canon Straddle Newer / Scan200", ord, got.Name, got.Scanlator)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 3 || mod != 600 {
				t.Fatalf("perm %v chStraddleNewer version = (%d, %d), want (3, 600)", ord, v, mod)
			}

			// 2. Straddling (older 200 < canon 500 == equal 500): equal-time alias unions, older alias filtered.
			got = byURL[chStraddleEqual]
			if got.Read || !got.Bookmark || got.LastPageRead != 9 {
				t.Fatalf("perm %v chStraddleEqual = %+v, want Read=false Bookmark=true LastPageRead=9", ord, got)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 4 || mod != 500 {
				t.Fatalf("perm %v chStraddleEqual version = (%d, %d), want (4, 500)", ord, v, mod)
			}

			// 3. Both aliases newer (700 and 600 > canon 500): immutable canonMod=500 allows both to union.
			got = byURL[chBothNewer]
			if !got.Read || !got.Bookmark || got.LastPageRead != 15 {
				t.Fatalf("perm %v chBothNewer = %+v, want Read=true Bookmark=true LastPageRead=15", ord, got)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 5 || mod != 700 {
				t.Fatalf("perm %v chBothNewer version = (%d, %d), want (5, 700)", ord, v, mod)
			}

			// 4. Canonical explicit revocation strictly newer than both aliases (500 > 200, 300).
			got = byURL[chRevoked]
			if got.Read || got.Bookmark || got.LastPageRead != 1 {
				t.Fatalf("perm %v chRevoked = %+v, want Read=false Bookmark=false LastPageRead=1", ord, got)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 2 || mod != 500 {
				t.Fatalf("perm %v chRevoked version = (%d, %d), want (2, 500)", ord, v, mod)
			}

			// 5. Chapter missing from canonical: OR/max union of both non-canonical aliases.
			got = byURL[chMissing]
			if !got.Read || !got.Bookmark || got.LastPageRead != 18 {
				t.Fatalf("perm %v chMissing = %+v, want Read=true Bookmark=true LastPageRead=18", ord, got)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 6 || mod != 400 {
				t.Fatalf("perm %v chMissing version = (%d, %d), want (6, 400)", ord, v, mod)
			}

			// 6. Dirty chapter superseded by tombstone: spared with canonical version floor (5, 500), not alias ver 8/9.
			got, ok := byURL[chDirtyTomb]
			if !ok {
				t.Fatalf("perm %v missing spared dirty canonical chapter %s", ord, chDirtyTomb)
			}
			if v, mod, _ := mihon.SyncVersion(got.Unknown, "chapter"); v != 5 || mod != 500 {
				t.Fatalf("perm %v chDirtyTomb version = (%d, %d), want canonical floor (5, 500)", ord, v, mod)
			}
		}
	})
}

func TestSyncDataPreservesPromotedOutsideLibraryShelves(t *testing.T) {
	t.Parallel()

	findPreset := func(t *testing.T, db *DB, uid model.UserID, key string) model.Category {
		t.Helper()
		cats, err := db.Categories(t.Context(), uid)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cats {
			if c.Preset == key {
				return c
			}
		}
		t.Fatalf("preset category %q not found", key)
		return model.Category{}
	}

	queryCategoryManga := func(t *testing.T, q interface {
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	}, uid model.UserID, mid model.MangaID) map[model.CategoryID]int64 {
		t.Helper()
		rows, err := q.QueryContext(t.Context(), `SELECT category_id, added_at FROM category_manga WHERE user_id = ? AND manga_id = ?`, uid, mid)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := make(map[model.CategoryID]int64)
		for rows.Next() {
			var cid model.CategoryID
			var addedAt int64
			if err := rows.Scan(&cid, &addedAt); err != nil {
				t.Fatal(err)
			}
			got[cid] = addedAt
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}

	countExternal := func(t *testing.T, q interface {
		QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	}, uid model.UserID, mid model.MangaID) int {
		t.Helper()
		var n int
		if err := q.QueryRowContext(t.Context(), `SELECT count(*) FROM category_external_manga WHERE user_id = ? AND manga_id = ?`, uid, mid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("OutsideLibraryPromotedOnFirstImport", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		later := findPreset(t, f.db, f.alice, "later")
		customOutside, err := f.db.CreateCategory(ctx, f.alice, "Custom Outside")
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		customOutside, err = f.db.UpdateCategory(ctx, f.alice, customOutside.ID, CategoryPatch{
			AllowOutsideLibrary: &allow,
			Revision:            &customOutside.Revision,
		})
		if err != nil {
			t.Fatal(err)
		}

		browsed, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: "/comic/outside", Title: "Outside"}})
		if err != nil || len(browsed) != 1 {
			t.Fatalf("AddBrowsedManga: %v (len=%d)", err, len(browsed))
		}
		outsideID := browsed[0].ID

		s := syncDataTx(t, f.db, f.alice)
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id, source_id) VALUES (42, ?)`, f.source); err != nil {
			t.Fatal(err)
		}
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO category_external_manga(user_id, category_id, manga_id, added_at) VALUES
			(?1, ?2, ?3, 11111),
			(?1, ?4, ?3, 22222)`, f.alice, later.ID, outsideID, customOutside.ID); err != nil {
			t.Fatal(err)
		}

		// Pass a slice with spare capacity to verify syncMembership does not mutate m.Categories in place.
		backing := make([]int64, 0, 4)
		m := mihon.Manga{
			Source:     42,
			URL:        "/comic/outside",
			Title:      "Outside",
			Favorite:   true,
			DateAdded:  99999,
			Categories: backing,
		}
		if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
			t.Fatal(err)
		}
		if len(m.Categories) != 0 || len(backing[:cap(backing)]) != 4 || backing[:4][0] != 0 {
			t.Fatalf("syncMembership mutated caller's m.Categories slice: len=%d backing=%v", len(m.Categories), backing[:4])
		}

		got := queryCategoryManga(t, s.tx, f.alice, outsideID)
		want := map[model.CategoryID]int64{
			later.ID:         11111,
			customOutside.ID: 22222,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("category_manga = %v, want %v", got, want)
		}
		if n := countExternal(t, s.tx, f.alice, outsideID); n != 0 {
			t.Fatalf("category_external_manga count = %d, want 0", n)
		}
	})

	t.Run("UnfavoriteThenRefavoriteRestoresPresetShelf", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		fav := findPreset(t, f.db, f.alice, "favorite")

		s := syncDataTx(t, f.db, f.alice)
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id, source_id) VALUES (42, ?)`, f.source); err != nil {
			t.Fatal(err)
		}
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO category_manga(user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, 33333)`,
			f.alice, fav.ID, f.manga); err != nil {
			t.Fatal(err)
		}

		// Remote unfavorite triggers category_internal_to_external, stashing favorite shelf.
		if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{{
			Source:   42,
			URL:      "/comic/fiction",
			Title:    "Fiction",
			Favorite: false,
		}}}); err != nil {
			t.Fatal(err)
		}
		if n := countExternal(t, s.tx, f.alice, f.manga); n != 1 {
			t.Fatalf("after unfavorite category_external_manga count = %d, want 1", n)
		}

		// Remote re-favorite with empty categories must restore favorite shelf and original added_at.
		if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{{
			Source:    42,
			URL:       "/comic/fiction",
			Title:     "Fiction",
			Favorite:  true,
			DateAdded: 88888,
		}}}); err != nil {
			t.Fatal(err)
		}
		got := queryCategoryManga(t, s.tx, f.alice, f.manga)
		want := map[model.CategoryID]int64{fav.ID: 33333}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("after re-favorite category_manga = %v, want %v", got, want)
		}
		if n := countExternal(t, s.tx, f.alice, f.manga); n != 0 {
			t.Fatalf("after re-favorite category_external_manga count = %d, want 0", n)
		}
	})

	t.Run("InLibraryAuthoritativeRemovalStillDeletesOutsideShelf", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		fav := findPreset(t, f.db, f.alice, "favorite")
		regular, err := f.db.CreateCategory(ctx, f.alice, "Regular")
		if err != nil {
			t.Fatal(err)
		}

		s := syncDataTx(t, f.db, f.alice)
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO source_alias(mihon_id, source_id) VALUES (42, ?)`, f.source); err != nil {
			t.Fatal(err)
		}
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO category_manga(user_id, category_id, manga_id, added_at) VALUES
			(?1, ?2, ?3, 12000),
			(?1, ?4, ?3, 13000)`, f.alice, fav.ID, f.manga, regular.ID); err != nil {
			t.Fatal(err)
		}

		// Manga is already in library_entry: remote removes favorite and keeps only regular.
		if err := s.Apply(ctx, &mihon.Backup{Manga: []mihon.Manga{{
			Source:     42,
			URL:        "/comic/fiction",
			Title:      "Fiction",
			Favorite:   true,
			DateAdded:  77777,
			Categories: []int64{int64(regular.ID)},
		}}}); err != nil {
			t.Fatal(err)
		}
		got := queryCategoryManga(t, s.tx, f.alice, f.manga)
		want := map[model.CategoryID]int64{regular.ID: 13000}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("in-library authoritative sync category_manga = %v, want %v", got, want)
		}
	})

	t.Run("MultiRoundIdempotencyAndOverlapPreservesAddedAt", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f, prepare := syncFixture(t)
		later := findPreset(t, f.db, f.alice, "later")
		customOutside, err := f.db.CreateCategory(ctx, f.alice, "Custom Outside")
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		customOutside, err = f.db.UpdateCategory(ctx, f.alice, customOutside.ID, CategoryPatch{
			AllowOutsideLibrary: &allow,
			Revision:            &customOutside.Revision,
		})
		if err != nil {
			t.Fatal(err)
		}
		regular, err := f.db.CreateCategory(ctx, f.alice, "Regular")
		if err != nil {
			t.Fatal(err)
		}

		browsed, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: "/comic/multi", Title: "Multi"}})
		if err != nil || len(browsed) != 1 {
			t.Fatalf("AddBrowsedManga: %v (len=%d)", err, len(browsed))
		}
		multiID := browsed[0].ID

		if _, err := f.db.w.ExecContext(ctx, `INSERT INTO category_external_manga(user_id, category_id, manga_id, added_at) VALUES
			(?1, ?2, ?3, 44444),
			(?1, ?4, ?3, 55555)`, f.alice, later.ID, multiID, customOutside.ID); err != nil {
			t.Fatal(err)
		}

		// Round 1: remote adds /comic/multi as Favorite with later (overlapping promoted) + regular.
		r1 := prepare()
		orderByName := make(map[string]int64, len(r1.Request.Backup.Categories))
		for _, c := range r1.Request.Backup.Categories {
			orderByName[c.Name] = c.Order
		}
		laterOrder := orderByName[later.Name]
		customOrder := orderByName[customOutside.Name]
		regularOrder := orderByName[regular.Name]

		reply1 := &mihon.SyncBackup{}
		reply1.Categories = slices.Clone(r1.Request.Backup.Categories)
		reply1.Manga = []mihon.Manga{{
			Source:     9,
			URL:        "/comic/multi",
			Title:      "Multi",
			Favorite:   true,
			DateAdded:  90000,
			Categories: []int64{laterOrder, regularOrder},
		}}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
			t.Fatal(err)
		}

		want := map[model.CategoryID]int64{
			later.ID:         44444, // overlap with m.Categories must preserve original promoted added_at
			customOutside.ID: 55555, // promoted-only shelf preserved
			regular.ID:       90000, // remote-only shelf added with DateAdded
		}
		if got := queryCategoryManga(t, f.db.r, f.alice, multiID); !reflect.DeepEqual(got, want) {
			t.Fatalf("after round 1 category_manga = %v, want %v", got, want)
		}

		// Round 2: PrepareSync (Snapshot) must export all 3 categories for /comic/multi.
		r2 := prepare()
		var exported *mihon.Manga
		for i := range r2.Request.Backup.Manga {
			if r2.Request.Backup.Manga[i].URL == "/comic/multi" {
				exported = &r2.Request.Backup.Manga[i]
				break
			}
		}
		if exported == nil {
			t.Fatalf("round 2 PrepareSync did not export /comic/multi with promoted shelves")
		}
		gotOrders := slices.Clone(exported.Categories)
		slices.Sort(gotOrders)
		wantOrders := []int64{laterOrder, customOrder, regularOrder}
		slices.Sort(wantOrders)
		if !slices.Equal(gotOrders, wantOrders) {
			t.Fatalf("round 2 exported categories = %v, want %v", gotOrders, wantOrders)
		}

		// Remote acknowledges and echoes all 3 categories back; must remain idempotent and keep original added_at.
		reply2 := &mihon.SyncBackup{}
		reply2.Categories = slices.Clone(r2.Request.Backup.Categories)
		reply2.Manga = []mihon.Manga{{
			Source:     9,
			URL:        "/comic/multi",
			Title:      "Multi",
			Favorite:   true,
			DateAdded:  90000,
			Categories: wantOrders,
		}}
		if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply2}); err != nil {
			t.Fatal(err)
		}
		if got := queryCategoryManga(t, f.db.r, f.alice, multiID); !reflect.DeepEqual(got, want) {
			t.Fatalf("after round 2 category_manga = %v, want %v", got, want)
		}

		// Round 3: no further local diffs should be queued for /comic/multi.
		r3 := prepare()
		for _, m := range r3.Request.Backup.Manga {
			if m.URL == "/comic/multi" {
				t.Fatalf("round 3 unexpectedly re-sent /comic/multi: %+v", m)
			}
		}
	})
}
