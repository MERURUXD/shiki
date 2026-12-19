package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func readTime(t *testing.T, db *DB, uid model.UserID) int64 {
	t.Helper()
	var ms int64
	if err := db.r.QueryRow(`SELECT coalesce(sum(duration_ms), 0) FROM read_event WHERE user_id = ?`, uid).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestMigrateManga(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	c1, c2 := f.chapters[0], f.chapters[1] // numbers 1 and 2
	at := time.UnixMilli(1_700_000_000_000)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(true), Bookmarked: ptr(true), ReadAt: at})
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c2}, StatePatch{LastPage: ptr(5), ReadAt: at.Add(time.Hour)})
	f.db.PatchChapterStates(ctx, f.bob, []model.ChapterID{c2}, StatePatch{Read: ptr(true), ReadAt: at})
	f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaManga, TargetID: int64(f.manga), Key: "reader.mode"}: "webtoon",
		{Scope: model.MetaChapter, TargetID: int64(c1), Key: "pageBookmarks"}:  "[3]",
		{Scope: model.MetaChapter, TargetID: int64(c1), Key: testBookmarkKey}:  "4, 1",
	})
	cat, _ := f.db.CreateCategory(ctx, f.alice, "追更")
	f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID})
	if _, err := f.db.w.Exec(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms) VALUES (?, ?, 1, 60000)`, f.alice, c1); err != nil {
		t.Fatal(err)
	}

	started := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	if _, err := f.db.SaveTrack(ctx, model.Track{UserID: f.alice, MangaID: f.manga, Tracker: model.TrackerAniList,
		RemoteID: 1001, LibraryID: 55, Status: 1, LastChapterRead: 1, Score: 80, StartedAt: started}); err != nil {
		t.Fatal(err)
	}
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	ms, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/o", Title: "Fiction"}})
	to := ms[0].ID
	empty, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/empty", Title: "Empty"}})
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, empty[0].ID, true); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("migrate to a manga without chapters: %v", err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, f.manga, true); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("migrate to itself: %v", err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, 999, true); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("migrate to an unknown manga: %v", err)
	}
	f.db.SyncChapters(ctx, to, []model.ChapterInfo{
		{URL: "o/1", Name: "1", Number: 1}, {URL: "o/0.5", Name: "0.5", Number: 0.5}, {URL: "o/2", Name: "2", Number: 2},
		{URL: "o/3", Name: "3", Number: 3}, {URL: "o/x", Name: "番外", Number: -1},
	})
	tick()
	before := readTime(t, f.db, f.alice)

	targetRows := func() string {
		t.Helper()
		var out string
		if err := f.db.r.QueryRow(`SELECT group_concat(chapter_id || ':' || read || ':' || bookmarked || ':' || last_page || ':' ||
			coalesce(last_read_at, '-') || ':' || updated_at, ' ') FROM (SELECT * FROM chapter_state
			WHERE user_id = ? AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?) ORDER BY chapter_id)`, f.alice, to).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	var first string
	for run := range 2 {
		res, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true)
		want := MigrateResult{Matched: 2, MarkedRead: 1}
		if run == 1 {
			want.MarkedRead = 0
		}
		if err != nil || res != want {
			t.Fatalf("run %d: %+v, %v", run, res, err)
		}
		if run == 0 {
			first = targetRows()
			tick()
		} else if got := targetRows(); got != first {
			t.Fatalf("a repeated migration changed the target:\n got %s\nwant %s", got, first)
		}
	}
	chs := chaptersByURL(t, f.db, to)
	checkBookmarkRows(t, f.db, f.alice, int64(chs["o/1"].ID), "4, 1", "1,4")
	checkBookmarkRows(t, f.db, f.alice, int64(c1), "4, 1", "1,4")
	st, _ := f.db.ChapterStates(ctx, f.alice, to)
	if s := st[chs["o/1"].ID]; !s.Read || !s.Bookmarked || !s.LastReadAt.Equal(at) {
		t.Fatalf("o/1 = %+v", s)
	}
	if s := st[chs["o/2"].ID]; s.Read || s.LastPage != 5 {
		t.Fatalf("o/2 = %+v", s)
	}
	if !st[chs["o/0.5"].ID].Read || st[chs["o/3"].ID].Read || st[chs["o/x"].ID].Read {
		t.Fatalf("states = %+v", st)
	}
	// Removed from the library, the old manga leaves history; the rest of
	// its state stays.
	if old, _ := f.db.ChapterStates(ctx, f.alice, f.manga); !old[c1].Read || !old[c1].Bookmarked || old[c2].LastPage != 5 ||
		!old[c1].LastReadAt.IsZero() || !old[c2].LastReadAt.IsZero() {
		t.Fatalf("old states = %+v", old)
	}
	if got := readTime(t, f.db, f.alice); got != before {
		t.Fatalf("read time %d, was %d", got, before)
	}
	meta, _ := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaChapter, Target: ptr(int64(chs["o/1"].ID))})
	if meta[model.MetaKey{Scope: model.MetaChapter, TargetID: int64(chs["o/1"].ID), Key: "pageBookmarks"}] != "[3]" {
		t.Fatalf("chapter meta = %v", meta)
	}
	meta, _ = f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaManga, Target: ptr(int64(to))})
	if len(meta) != 1 {
		t.Fatalf("manga meta = %v", meta)
	}

	lib, _ := f.db.Library(ctx, f.alice)
	if len(lib) != 1 || lib[0].MangaID != to || len(lib[0].Categories) != 1 || lib[0].Categories[0] != cat.ID {
		t.Fatalf("alice's library = %+v", lib)
	}
	if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
		t.Fatalf("migrated chapters show as updates: %v", u)
	}

	// Tracking goes along and stays on the old manga too.
	if tr, _ := f.db.Tracks(ctx, f.alice, to); len(tr) != 1 || tr[0].RemoteID != 1001 || tr[0].LibraryID != 55 ||
		tr[0].Score != 80 || !tr[0].StartedAt.Equal(started) {
		t.Fatalf("tracks on the new manga = %+v", tr)
	}
	if tr, _ := f.db.Tracks(ctx, f.alice, f.manga); len(tr) != 1 {
		t.Fatalf("tracks on the old manga = %+v", tr)
	}

	// Bob is untouched.
	if lib, _ := f.db.Library(ctx, f.bob); len(lib) != 1 || lib[0].MangaID != f.manga {
		t.Fatalf("bob's library = %+v", lib)
	}
	if st, _ := f.db.ChapterStates(ctx, f.bob, to); len(st) != 0 {
		t.Fatalf("bob got states: %+v", st)
	}
	if st, _ := f.db.ChapterStates(ctx, f.bob, f.manga); !st[c2].Read || !st[c2].LastReadAt.Equal(at) {
		t.Fatalf("bob lost his state: %+v", st[c2])
	}
}

// TestMigrateKeepsSkippedChaptersUnread: an old chapter the user left
// unread keeps its counterpart unread, even below the last chapter read.
func TestMigrateKeepsSkippedChaptersUnread(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "1", Number: 1}, {URL: "fiction/2", Name: "2", Number: 2}, {URL: "fiction/3", Name: "3", Number: 3},
	})
	old := chaptersByURL(t, f.db, f.manga)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{old["fiction/1"].ID, old["fiction/3"].ID}, StatePatch{Read: ptr(true)})
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	ms, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/o", Title: "Fiction"}})
	f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{
		{URL: "o/1", Name: "1", Number: 1}, {URL: "o/2", Name: "2", Number: 2}, {URL: "o/2.5", Name: "2.5", Number: 2.5}, {URL: "o/3", Name: "3", Number: 3},
	})
	res, err := f.db.MigrateManga(ctx, f.alice, f.manga, ms[0].ID, false)
	if err != nil || res != (MigrateResult{Matched: 2, MarkedRead: 1}) {
		t.Fatalf("migrate = %+v, %v", res, err)
	}
	chs := chaptersByURL(t, f.db, ms[0].ID)
	st, _ := f.db.ChapterStates(ctx, f.alice, ms[0].ID)
	if !st[chs["o/1"].ID].Read || st[chs["o/2"].ID].Read || !st[chs["o/2.5"].ID].Read || !st[chs["o/3"].ID].Read {
		t.Fatalf("states = %+v", st)
	}
}

func TestMigrateIgnoresMissingTargetChapters(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	fromChapter := f.chapters[0]
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{fromChapter}, StatePatch{
		Read: ptr(true), Bookmarked: ptr(true), LastPage: ptr(7), ReadAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if skipped, err := f.db.RecordReading(ctx, f.alice, []ReadSession{{Chapter: fromChapter, StartedAt: at, Duration: time.Minute}}); err != nil || skipped != 0 {
		t.Fatalf("record reading: skipped=%d, err=%v", skipped, err)
	}

	src, err := f.db.UpsertSource(ctx, model.Source{Key: "alternate", Kind: model.SourcePlugin, Name: "Alternate"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/fiction", Title: "Fiction"}})
	if err != nil {
		t.Fatal(err)
	}
	to := ms[0].ID
	listed := model.ChapterInfo{URL: "alternate/2", Name: "Chapter 2", Number: 2}
	if _, err := f.db.SyncChapters(ctx, to, []model.ChapterInfo{
		{URL: "alternate/1", Name: "Chapter 1", Number: 1},
		{URL: "alternate/0.5", Name: "Chapter 0.5", Number: 0.5},
		listed,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, to, []model.ChapterInfo{listed}); err != nil {
		t.Fatal(err)
	}
	chapters := chaptersByURL(t, f.db, to)
	for _, url := range []string{"alternate/1", "alternate/0.5"} {
		if c, ok := chapters[url]; !ok || c.MissingSince.IsZero() {
			t.Fatalf("setup: expected %s to exist and be missing", url)
		}
	}

	res, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := (MigrateResult{Unmatched: 1}); res != want {
		t.Errorf("migrate = %+v, want %+v", res, want)
	}
	states, err := f.db.ChapterStates(ctx, f.alice, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Errorf("target received chapter states: %+v", states)
	}
	history, _, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 20, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Chapter.ID != fromChapter {
		t.Errorf("history = %+v, want only old chapter %d", history, fromChapter)
	}
	stats, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 2})
	if err != nil {
		t.Fatal(err)
	}
	if top := stats.TopManga; len(top) != 1 || top[0].Manga.ID != f.manga || top[0].Duration != time.Minute {
		t.Errorf("top manga = %+v, want one minute on old manga %d", top, f.manga)
	}
}

// TestMigrateKeepingOldKeepsHistory: without removeOld the old manga stays
// in the library and in history.
func TestMigrateKeepingOldKeepsHistory(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	at := time.UnixMilli(1_700_000_000_000)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{Read: ptr(true), ReadAt: at})
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	ms, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/o", Title: "Fiction"}})
	f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "o/1", Name: "1", Number: 1}})
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, ms[0].ID, false); err != nil {
		t.Fatal(err)
	}
	if old, _ := f.db.ChapterStates(ctx, f.alice, f.manga); !old[f.chapters[0]].LastReadAt.Equal(at) {
		t.Fatalf("old state = %+v", old[f.chapters[0]])
	}
	if lib, _ := f.db.Library(ctx, f.alice); len(lib) != 2 {
		t.Fatalf("library = %+v", lib)
	}
}

// TestMigrateRepeatsWithScanlatorVersions: one old chapter that goes to
// several target versions of its number leaves history once, and a repeated
// migration changes none of the targets.
func TestMigrateRepeatsWithScanlatorVersions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	at := time.UnixMilli(1_700_000_000_000)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{Read: ptr(true), ReadAt: at})
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	ms, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/o", Title: "Fiction"}})
	to := ms[0].ID
	f.db.SyncChapters(ctx, to, []model.ChapterInfo{
		{URL: "o/1a", Name: "1", Number: 1, Scanlator: "A"}, {URL: "o/1b", Name: "1", Number: 1, Scanlator: "B"},
	})
	rows := func() string {
		t.Helper()
		var out string
		if err := f.db.r.QueryRow(`SELECT group_concat(chapter_id || ':' || read || ':' || coalesce(last_read_at, '-') || ':' || updated_at, ' ')
			FROM (SELECT * FROM chapter_state WHERE user_id = ? AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?) ORDER BY chapter_id)`,
			f.alice, to).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	tick()
	if res, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil || res.Matched != 2 {
		t.Fatalf("first: %+v, %v", res, err)
	}
	first := rows()
	tick()
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
		t.Fatal(err)
	}
	if got := rows(); got != first {
		t.Fatalf("a repeated migration changed the targets:\n got %s\nwant %s", got, first)
	}
	if old, _ := f.db.ChapterStates(ctx, f.alice, f.manga); !old[f.chapters[0]].LastReadAt.IsZero() || !old[f.chapters[0]].Read {
		t.Fatalf("old state = %+v", old[f.chapters[0]])
	}
}

// TestMigrateFailingLateChangesNothing: a migration that fails after
// copying states and the library entry leaves both manga as they were.
func TestMigrateFailingLateChangesNothing(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/1", Name: "1", Number: 1}})
	old := chaptersByURL(t, f.db, f.manga)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{old["fiction/1"].ID}, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	cat, err := f.db.CreateCategory(ctx, f.alice, "追更")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	ms, _ := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/o", Title: "Fiction"}})
	f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "o/1", Name: "1", Number: 1}})

	// The writer is a single connection, so a temporary trigger on it
	// sees the migration's writes.
	if _, err := f.db.w.ExecContext(ctx, `CREATE TEMP TRIGGER fail_late BEFORE INSERT ON category_manga
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, ms[0].ID, true); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("migrate = %v, want the injected failure", err)
	}
	if _, err := f.db.w.ExecContext(ctx, `DROP TRIGGER temp.fail_late`); err != nil {
		t.Fatal(err)
	}

	if st, _ := f.db.ChapterStates(ctx, f.alice, ms[0].ID); len(st) != 0 {
		t.Fatalf("target states = %+v", st)
	}
	if st, _ := f.db.ChapterStates(ctx, f.alice, f.manga); !st[old["fiction/1"].ID].Read {
		t.Fatalf("old states = %+v", st)
	}
	lib, _ := f.db.Library(ctx, f.alice)
	if len(lib) != 1 || lib[0].MangaID != f.manga || !slices.Equal(lib[0].Categories, []model.CategoryID{cat.ID}) {
		t.Fatalf("library = %+v", lib)
	}
}
