package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestBrowseNeverOverwritesDetails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	src := mustManga(t, f.db, f.manga).SourceID

	// Before details: a listing refreshes what it knows.
	got, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/comic/fiction", Title: "Fiction 2", ThumbnailURL: "https://img.test/1.jpg"}})
	if err != nil || got[0].ID != f.manga || got[0].Title != "Fiction 2" || got[0].ThumbnailURL == "" {
		t.Fatalf("browse = %+v, %v", got, err)
	}
	if err := f.db.UpdateMangaDetails(ctx, f.manga, model.MangaInfo{Title: "Fiction", Author: "某人", Description: "简介",
		Genres: []string{"冒险"}, Status: model.StatusOngoing}); err != nil {
		t.Fatal(err)
	}
	m := mustManga(t, f.db, f.manga)
	if !m.Initialized || m.FetchedAt.IsZero() || m.ThumbnailURL != "https://img.test/1.jpg" || m.Author != "某人" {
		t.Fatalf("after details = %+v", m)
	}

	// After details: a listing only fills gaps.
	got, err = f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{
		{URL: "/comic/fiction", Title: "Listing title", Author: "Other", Artist: "画师", ThumbnailURL: "https://img.test/2.jpg"},
		{URL: "/comic/new", Title: "New"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m = got[0]
	if m.Title != "Fiction" || m.Author != "某人" || m.Description != "简介" || m.ThumbnailURL != "https://img.test/1.jpg" || m.Artist != "画师" {
		t.Fatalf("listing overwrote details: %+v", m)
	}
	if got[1].Title != "New" || got[1].ID == f.manga {
		t.Fatalf("new manga = %+v", got[1])
	}
	if err := f.db.UpdateMangaDetails(ctx, 999999, model.MangaInfo{}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("details of missing manga: %v", err)
	}
}

func mustManga(t *testing.T, db *DB, id model.MangaID) model.Manga {
	t.Helper()
	m, err := db.Manga(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func chaptersByURL(t *testing.T, db *DB, manga model.MangaID) map[string]model.Chapter {
	t.Helper()
	chs, err := db.Chapters(context.Background(), manga)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Chapter{}
	for _, c := range chs {
		out[c.URL] = c
	}
	return out
}

func TestSyncChapters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	up := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/3", Name: "第3话", Number: 3, UploadedAt: up},
		{URL: "fiction/1", Name: "第1话 (fixed)", Number: 1, SourceOrder: 1},
		{URL: "fiction/3", Name: "duplicate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IDs[1] != f.chapters[0] || res.IDs[0] != res.IDs[2] || res.Added != 1 || res.Missing != 1 || res.Transferred != 0 ||
		res.Updated != 1 || !res.Changed() {
		t.Fatalf("sync = %+v", res)
	}
	chs := chaptersByURL(t, f.db, f.manga)
	if len(chs) != 3 || chs["fiction/2"].MissingSince.IsZero() || !chs["fiction/1"].MissingSince.IsZero() ||
		chs["fiction/1"].Name != "第1话 (fixed)" || !chs["fiction/3"].UploadedAt.Equal(up) {
		t.Fatalf("chapters = %+v", chs)
	}
	states, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if !states[f.chapters[0]].Read {
		t.Fatal("read state lost")
	}

	// A chapter coming back clears its mark.
	back := []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1}}
	if res, err := f.db.SyncChapters(ctx, f.manga, back); err != nil || res.Updated != 2 || res.Missing != 1 || res.Added != 0 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	if res, err := f.db.SyncChapters(ctx, f.manga, back); err != nil || res.Changed() {
		t.Fatalf("the same list again = %+v, %v", res, err)
	}
	if c := chaptersByURL(t, f.db, f.manga)["fiction/2"]; !c.MissingSince.IsZero() {
		t.Fatalf("returned chapter still missing: %+v", c)
	}

	if _, err := f.db.SyncChapters(ctx, f.manga, nil); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("empty list: %v", err)
	}
	if len(chaptersByURL(t, f.db, f.manga)) != 3 {
		t.Fatal("empty list changed chapters")
	}
	if _, err := f.db.SyncChapters(ctx, 999999, []model.ChapterInfo{{URL: "x"}}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing manga: %v", err)
	}
}

// TestSyncTransfersUserData is the URL-drift case: a source that changed
// URL form lists the same chapters under new URLs.
func TestSyncTransfersUserData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true), ReadAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.bob, f.chapters[1:], StatePatch{Bookmarked: ptr(true), LastPage: ptr(7)}); err != nil {
		t.Fatal(err)
	}
	key := model.MetaKey{Scope: model.MetaChapter, TargetID: int64(f.chapters[0]), Key: "note"}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "好看"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, 1, 60000, 1)`, f.alice, f.chapters[0]); err != nil {
		t.Fatal(err)
	}

	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "new/2", Name: "第2话", Number: 2},
		{URL: "new/1", Name: "第1话", Number: 1},
		{URL: "new/0", Name: "番外", Number: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transferred != 2 || res.Ambiguous != 0 {
		t.Fatalf("sync = %+v", res)
	}
	chs := chaptersByURL(t, f.db, f.manga)
	for i, url := range []string{"fiction/1", "fiction/2"} {
		if old := chs[url]; old.ID != f.chapters[i] || old.MissingSince.IsZero() {
			t.Fatalf("predecessor %q = %+v, want original ID %d marked missing", url, old, f.chapters[i])
		}
	}
	a, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	b, _ := f.db.ChapterStates(ctx, f.bob, f.manga)
	if s := a[res.IDs[1]]; !s.Read || !s.LastReadAt.Equal(at) {
		t.Fatalf("alice's state = %+v", a)
	}
	if s := b[res.IDs[0]]; !s.Bookmarked || s.LastPage != 7 {
		t.Fatalf("bob's state = %+v", b)
	}
	meta, _ := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaChapter, Target: ptr(int64(res.IDs[1]))})
	if meta[model.MetaKey{Scope: model.MetaChapter, TargetID: int64(res.IDs[1]), Key: "note"}] != "好看" {
		t.Fatalf("chapter meta = %v", meta)
	}
	var events int
	f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM read_event WHERE chapter_id = ?`, res.IDs[1]).Scan(&events)
	if events != 1 {
		t.Fatalf("%d read events moved", events)
	}
}

func TestSyncLeavesAmbiguousMatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	// Two groups' versions of chapter 5, both read, then both vanish.
	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "a/5", Name: "第5话", Number: 5, Scanlator: "甲组"},
		{URL: "b/5", Name: "第5话", Number: 5, Scanlator: "乙组"},
		{URL: "c/6", Name: "第6话", Number: 6},
		{URL: "d/6", Name: "第6话", Number: 6},
		{URL: "x/9", Name: "第9话", Number: 9, Scanlator: "甲组"},
		{URL: "z/7", Name: "第7话", Number: 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, res.IDs, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	res, err = f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "a2/5", Name: "第5话", Number: 5, Scanlator: "甲组"}, // unique by scanlator
		{URL: "e/6", Name: "第6话", Number: 6},                   // two candidates
		{URL: "y/9", Name: "第9话", Number: 9, Scanlator: "乙组"},  // scanlator differs
		{URL: "z1/7", Name: "第7话", Number: 7},                  // two new chapters
		{URL: "z2/7", Name: "第7话 重制", Number: 7},               // claim one old one
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Transferred != 1 || res.Ambiguous != 3 {
		t.Fatalf("sync = %+v", res)
	}
	states, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if !states[res.IDs[0]].Read || states[res.IDs[1]].Read || states[res.IDs[2]].Read {
		t.Fatalf("states = %+v", states)
	}
	// Every withdrawn URL keeps its original chapter ID.
	chs := chaptersByURL(t, f.db, f.manga)
	for _, url := range []string{"a/5", "b/5", "c/6", "d/6", "x/9", "z/7"} {
		if chs[url].MissingSince.IsZero() {
			t.Errorf("%s not kept as missing", url)
		}
	}
}

// TestMergeCoversEveryReference fails when a table referencing chapters or
// manga is added without teaching the merge functions about it.
func TestMergeCoversEveryReference(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	handled := map[string][]string{
		"syncyomi":          {"syncyomi_removal"},
		"chapter":           {"chapter_state", "read_event", "download"},
		"download":          {"download_ahead"},
		"manga":             {"chapter", "library_entry", "manga_residue", "mihon_orphan_history", "track", "work_member", "category_external_manga", "smart_shelf_override"},
		"library_entry":     {"category_manga", "category_external_manga"},
		"source":            {"manga", "source_alias", "source_setting"},
		"users":             nil, // per-user rows, not catalog references
		"category":          {"category_manga", "category_external_manga"},
		"work":              {"work_member"},
		"smart_shelf":       {"smart_shelf_override"},
		"plugin":            {"source"},
		"plugin_repo":       {"plugin"},
		"schema_migrations": nil,
	}
	rows, err := db.r.Query(`SELECT m.name, f."table" FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			t.Fatal(err)
		}
		if to == "users" {
			continue
		}
		if !slices.Contains(handled[to], from) {
			t.Errorf("%s references %s: handle it in merge.go and list it here", from, to)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// Ids kept without a foreign key, which the query above cannot see.
	unlinked := map[string]string{
		"download.task_id":              "opaque identity of one queue task, carried with the download row",
		"category.sync_id":              "stable category identity independent of its reusable row id",
		"read_event.session_id":         "the user's client-assigned session identity",
		"page_bookmark.chapter_id":      "mirrors chapter meta, including missing chapters; mergeChapter moves it",
		"user_meta.target_id":           "a manga, chapter or category by scope; merge.go moves chapter meta",
		"source_alias.mihon_id":         "a Mihon source, not a row",
		"mihon_source_residue.mihon_id": "a Mihon source, not a row",
		"track.remote_id":               "the tracker's entry",
		"track.library_id":              "the tracker's list entry",
		"instance.id":                   "this database's own id",
		"user_id_floor.id":              "the largest user id ever given",
		"catalog_id_floor.id":           "the largest catalog id ever given",
	}
	cols, err := db.r.Query(`SELECT m.name, c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND (c.name LIKE '%\_id' ESCAPE '\' OR c.name = 'id') AND NOT (c.name = 'id' AND c.pk = 1)
		AND NOT EXISTS (SELECT 1 FROM pragma_foreign_key_list(m.name) f WHERE f."from" = c.name)`)
	if err != nil {
		t.Fatal(err)
	}
	defer cols.Close()
	for cols.Next() {
		var table, col string
		if err := cols.Scan(&table, &col); err != nil {
			t.Fatal(err)
		}
		if unlinked[table+"."+col] == "" {
			t.Errorf("%s.%s holds an id without a foreign key: if it names a chapter or manga, handle it in merge.go; list it here", table, col)
		}
	}
	if err := cols.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestSyncReportsNews: New holds the added chapters that are news, oldest
// first, and LatestBefore the highest number listed before the sync.
func TestSyncReportsNews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	ids := func(urls ...string) []model.ChapterID {
		chs := chaptersByURL(t, f.db, f.manga)
		var out []model.ChapterID
		for _, u := range urls {
			out = append(out, chs[u].ID)
		}
		return out
	}
	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/5", Number: 5},
		{URL: "fiction/4b", Number: 4, Scanlator: "B", SourceOrder: 1},
		{URL: "fiction/4", Number: 4, SourceOrder: 2},
		{URL: "fiction/2", Number: 2, SourceOrder: 3},
		{URL: "moved/1", Number: 1, SourceOrder: 4}, // takes over fiction/1: not news
	})
	if err != nil || res.First || res.Transferred != 1 || res.LatestBefore != 2 ||
		!slices.Equal(res.New, ids("fiction/4", "fiction/4b", "fiction/5")) {
		t.Fatalf("sync = %+v, %v", res, err)
	}

	// A chapter the source dropped no longer counts as listed.
	list := []model.ChapterInfo{{URL: "fiction/4", Number: 4}, {URL: "fiction/2", Number: 2, SourceOrder: 1}}
	if _, err := f.db.SyncChapters(ctx, f.manga, list); err != nil {
		t.Fatal(err)
	}
	res, err = f.db.SyncChapters(ctx, f.manga, append([]model.ChapterInfo{{URL: "fiction/4.5", Number: 4.5}}, list...))
	if err != nil || res.LatestBefore != 4 || !slices.Equal(res.New, ids("fiction/4.5")) {
		t.Fatalf("after a dropped chapter: %+v, %v", res, err)
	}

	// A manga's first chapter list is no news.
	ms, err := f.db.AddBrowsedManga(ctx, mustManga(t, f.db, f.manga).SourceID, []model.MangaInfo{{URL: "/comic/other", Title: "Other"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err = f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "other/1", Number: 1}})
	if err != nil || !res.First || res.Added != 1 || res.New != nil || res.LatestBefore != -1 {
		t.Fatalf("first list = %+v, %v", res, err)
	}
}

// TestLateReadDoesNotRewindHistory: a device uploading an older read of a
// chapter after a newer one keeps the newer time, so history still
// resumes the chapter read last; a later reread still moves it.
func TestLateReadDoesNotRewindHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	at := func(h int) time.Time { return time.Date(2026, 3, 1, h, 0, 0, 0, time.UTC) }
	c1, c2 := f.chapters[0], f.chapters[1]
	read := func(c model.ChapterID, when time.Time) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c}, StatePatch{Read: ptr(true), ReadAt: when}); err != nil {
			t.Fatal(err)
		}
	}
	progress := func(c model.ChapterID, page int, when time.Time) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c}, StatePatch{LastPage: &page, ReadAt: when}); err != nil {
			t.Fatal(err)
		}
	}
	progress(c2, 4, at(1))
	read(c1, at(2))
	progress(c2, 30, at(3))
	progress(c2, 4, at(1)) // the first device's read, arriving late
	st, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if s := st[c2]; !s.LastReadAt.Equal(at(3)) || s.LastPage != 30 {
		t.Fatalf("late read rewound chapter 2 to %+v", s)
	}
	progress(c1, 9, at(4))
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(false), LastPage: ptr(0)}); err != nil {
		t.Fatal(err)
	}
	st, _ = f.db.ChapterStates(ctx, f.alice, f.manga)
	if s := st[c1]; s.Read || s.LastPage != 0 || !s.LastReadAt.Equal(at(4)) {
		t.Fatalf("reread then marked unread: %+v", s)
	}
}

// TestMovedReadingKeepsLongerSession: one reading session reported on
// both chapters of a merge or migration counts once, with the longer
// duration, whichever side had it.
func TestMovedReadingKeepsLongerSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	moves := map[string]func(db *DB, tx *sql.Tx, uid model.UserID, from, to model.ChapterID) error{
		"merge": func(_ *DB, tx *sql.Tx, _ model.UserID, from, to model.ChapterID) error {
			return mergeChapter(ctx, tx, int64(from), int64(to))
		},
		"migrate": func(_ *DB, tx *sql.Tx, uid model.UserID, from, to model.ChapterID) error {
			return copyChapterData(ctx, tx, uid, int64(from), int64(to))
		},
	}
	for name, move := range moves {
		for _, longerOnFrom := range []bool{true, false} {
			f := newFixture(t)
			from, to := f.chapters[0], f.chapters[1]
			long, short := from, to
			if !longerOnFrom {
				long, short = to, from
			}
			if _, err := f.db.RecordReading(ctx, f.alice, []ReadSession{
				{Chapter: long, StartedAt: start, Duration: 9 * time.Minute},
				{Chapter: short, StartedAt: start, Duration: 2 * time.Minute},
			}); err != nil {
				t.Fatal(err)
			}
			for _, ch := range []model.ChapterID{from, to} {
				if _, err := f.db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, 1, ?, 1)`,
					f.alice, ch, map[bool]int{true: 600000, false: 60000}[(ch == long)]); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.db.tx(ctx, func(tx *sql.Tx) error { return move(f.db, tx, f.alice, from, to) }); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var n, reported, imported int64
			if err := f.db.r.QueryRowContext(ctx, `SELECT count(*),
				coalesce(sum(CASE WHEN imported = 0 THEN duration_ms END), 0), coalesce(sum(CASE WHEN imported = 1 THEN duration_ms END), 0)
				FROM read_event WHERE user_id = ?`, f.alice).Scan(&n, &reported, &imported); err != nil {
				t.Fatal(err)
			}
			if n != 2 || reported != (9*time.Minute).Milliseconds() || imported != 600000 {
				t.Fatalf("%s, longer on from=%v: %d events, reported %d ms, imported %d ms", name, longerOnFrom, n, reported, imported)
			}
		}
	}
}

// TestSyncWritesOnlyChangedChapters: a refresh that finds the list as it
// was writes nothing, and one that changes a chapter writes that one.
func TestSyncWritesOnlyChangedChapters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	list := []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1},
	}
	changes := func() int64 {
		t.Helper()
		var n int64
		if err := f.db.w.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := changes()
	if res, err := f.db.SyncChapters(ctx, f.manga, list); err != nil || res.Changed() {
		t.Fatalf("same list = %+v, %v", res, err)
	}
	if n := changes() - before; n != 0 {
		t.Fatalf("same list wrote %d rows", n)
	}
	list[0].Name = "第2话 改"
	before = changes()
	if res, err := f.db.SyncChapters(ctx, f.manga, list); err != nil || res.Updated != 1 {
		t.Fatalf("renamed = %+v, %v", res, err)
	}
	if n := changes() - before; n != 1 {
		t.Fatalf("one rename wrote %d rows", n)
	}
	if c := chaptersByURL(t, f.db, f.manga)["fiction/2"]; c.Name != "第2话 改" {
		t.Fatalf("rename lost: %+v", c)
	}
}
