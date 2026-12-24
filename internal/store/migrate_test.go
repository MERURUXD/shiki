package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func globalMarkMap(t *testing.T, db *DB, uid model.UserID) map[string]string {
	t.Helper()
	rows, err := db.ListMeta(context.Background(), uid, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi."})
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(rows))
	for k, v := range rows {
		out[k.Key] = v
	}
	return out
}

func newMigrationTarget(t *testing.T, f fixture, srcKey, url string) model.MangaID {
	t.Helper()
	ctx := context.Background()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: srcKey, Kind: model.SourcePlugin, Name: srcKey})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: url, Title: "Target " + url}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{
		{URL: url + "/1", Name: "1", Number: 1},
		{URL: url + "/2", Name: "2", Number: 2},
	}); err != nil {
		t.Fatal(err)
	}
	return ms[0].ID
}

func TestMigrateMangaStandaloneWorkMarks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other", "/target-marks")

	const (
		favAt   = "1700000001000"
		laterAt = "1700000002000"
		tagsVal = `{"add":["MustRead"],"hide":["Comedy"]}`
		bobFav  = "1700000009999"
	)
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: favAt,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", f.manga)}:    laterAt,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}:     "1",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", f.manga)}:     tagsVal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.bob, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: bobFav,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}:     "1",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", f.manga)}:     `{"add":["BobTag"],"hide":[]}`,
	}); err != nil {
		t.Fatal(err)
	}

	favShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Favorites",
		Match: "all",
		Rules: []ShelfRule{{Field: "favorite", Op: "is"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tagNSFWShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Tagged NSFW",
		Match: "all",
		Rules: []ShelfRule{
			{Field: "nsfw", Op: "is"},
			{Field: "tag", Op: "is", Text: "MustRead"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify baseline before migration.
	if got := shelfResult(t, f.db, f.alice, favShelf.ID).Matched; !slices.Equal(got, []model.MangaID{f.manga}) {
		t.Fatalf("pre-migrate favorite shelf = %v, want [%d]", got, f.manga)
	}
	if got := shelfResult(t, f.db, f.alice, tagNSFWShelf.ID).Matched; !slices.Equal(got, []model.MangaID{f.manga}) {
		t.Fatalf("pre-migrate tag+nsfw shelf = %v, want [%d]", got, f.manga)
	}
	preDL, err := f.db.DownloadWork(ctx, f.alice, f.manga, favShelf.ID)
	if err != nil || !preDL.Favorite || !preDL.ShelfMatch {
		t.Fatalf("pre-migrate DownloadWork = %+v, %v", preDL, err)
	}

	// Migrate with removeOld=true, then repeat to verify idempotency.
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
			t.Fatalf("run %d: MigrateManga: %v", run, err)
		}
		aliceMeta := globalMarkMap(t, f.db, f.alice)
		for feature, want := range map[string]string{
			"favorite": favAt,
			"later":    laterAt,
			"nsfw":     "1",
			"tags":     tagsVal,
		} {
			if got := aliceMeta[legacyWorkMarkKey(feature, to)]; got != want {
				t.Fatalf("run %d: target %s = %q, want %q (meta=%v)", run, feature, got, want, aliceMeta)
			}
			if feature == "nsfw" {
				if got := aliceMeta[legacyWorkMarkKey(feature, f.manga)]; got != want {
					t.Fatalf("run %d: source nsfw = %q, want %q (meta=%v)", run, got, want, aliceMeta)
				}
			} else if got, exists := aliceMeta[legacyWorkMarkKey(feature, f.manga)]; exists {
				t.Fatalf("run %d: source %s still present = %q (meta=%v)", run, feature, got, aliceMeta)
			}
		}
	}

	// Smart shelves and DownloadWork match the target after migration.
	if got := shelfResult(t, f.db, f.alice, favShelf.ID).Matched; !slices.Equal(got, []model.MangaID{to}) {
		t.Fatalf("post-migrate favorite shelf = %v, want [%d]", got, to)
	}
	if got := shelfResult(t, f.db, f.alice, tagNSFWShelf.ID).Matched; !slices.Equal(got, []model.MangaID{to}) {
		t.Fatalf("post-migrate tag+nsfw shelf = %v, want [%d]", got, to)
	}
	postDL, err := f.db.DownloadWork(ctx, f.alice, to, favShelf.ID)
	if err != nil || !postDL.Favorite || !postDL.ShelfMatch {
		t.Fatalf("post-migrate DownloadWork = %+v, %v", postDL, err)
	}
	postTagDL, err := f.db.DownloadWork(ctx, f.alice, to, tagNSFWShelf.ID)
	if err != nil || !postTagDL.Favorite || !postTagDL.ShelfMatch {
		t.Fatalf("post-migrate tag+nsfw DownloadWork = %+v, %v", postTagDL, err)
	}

	// Bob's marks on the source manga are untouched.
	bobMeta := globalMarkMap(t, f.db, f.bob)
	if bobMeta[legacyWorkMarkKey("favorite", f.manga)] != bobFav ||
		bobMeta[legacyWorkMarkKey("nsfw", f.manga)] != "1" ||
		bobMeta[legacyWorkMarkKey("tags", f.manga)] != `{"add":["BobTag"],"hide":[]}` {
		t.Fatalf("bob marks modified: %v", bobMeta)
	}
	for _, feature := range workMarkFeatures {
		if _, exists := bobMeta[legacyWorkMarkKey(feature, to)]; exists {
			t.Fatalf("bob unexpectedly received target %s mark: %v", feature, bobMeta)
		}
	}
}

func TestMigrateMangaOutsideLibraryPresetMarks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-ext", "/target-ext")

	// Remove source from library so favorite/later live in category_external_manga.
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	const (
		favAt   = "1700000011000"
		laterAt = "1700000012000"
	)
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: favAt,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", f.manga)}:    laterAt,
	}); err != nil {
		t.Fatal(err)
	}
	favShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Favorites",
		Match: "all",
		Rules: []ShelfRule{{Field: "favorite", Op: "is"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
		t.Fatal(err)
	}
	meta := globalMarkMap(t, f.db, f.alice)
	if meta[legacyWorkMarkKey("favorite", to)] != favAt || meta[legacyWorkMarkKey("later", to)] != laterAt {
		t.Fatalf("target marks = %v, want favorite=%s later=%s", meta, favAt, laterAt)
	}
	if _, exists := meta[legacyWorkMarkKey("favorite", f.manga)]; exists {
		t.Fatalf("source external favorite not cleared: %v", meta)
	}
	if _, exists := meta[legacyWorkMarkKey("later", f.manga)]; exists {
		t.Fatalf("source external later not cleared: %v", meta)
	}
	dl, err := f.db.DownloadWork(ctx, f.alice, to, favShelf.ID)
	if err != nil || !dl.Favorite || !dl.ShelfMatch {
		t.Fatalf("DownloadWork = %+v, %v", dl, err)
	}
}

func TestMigrateMangaWorkMarksConflictKeepAndAliases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-merge", "/target-merge")

	fromAliasTags := fmt.Sprintf("sukimi.tags.0%d", f.manga)
	toAliasTags := fmt.Sprintf("sukimi.tags.0%d", to)

	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: "2000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", f.manga)}:    "3000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}:     "1",
		{Scope: model.MetaGlobal, Key: fromAliasTags}:                          `{"add":["Alpha","Shared"],"hide":["Beta","KeepHide"]}`,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", to)}:      "1000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", to)}:         "4000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", to)}:          "0",
		{Scope: model.MetaGlobal, Key: toAliasTags}:                            `{"add":["Beta","Gamma"],"hide":["Alpha","Drop"]}`,
	}); err != nil {
		t.Fatal(err)
	}

	// First migrate with removeOld=false twice: source marks stay, target marks fuse idempotently.
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, false); err != nil {
			t.Fatalf("removeOld=false run %d: %v", run, err)
		}
		meta := globalMarkMap(t, f.db, f.alice)
		if meta[legacyWorkMarkKey("favorite", to)] != "2000" {
			t.Fatalf("run %d: target favorite = %q, want 2000", run, meta[legacyWorkMarkKey("favorite", to)])
		}
		if meta[legacyWorkMarkKey("later", to)] != "4000" {
			t.Fatalf("run %d: target later = %q, want 4000", run, meta[legacyWorkMarkKey("later", to)])
		}
		if meta[legacyWorkMarkKey("nsfw", to)] != "1" {
			t.Fatalf("run %d: target nsfw = %q, want 1", run, meta[legacyWorkMarkKey("nsfw", to)])
		}
		if _, exists := meta[toAliasTags]; exists {
			t.Fatalf("run %d: target alias key %s was not cleaned: %v", run, toAliasTags, meta)
		}
		var tags struct {
			Add  []string `json:"add"`
			Hide []string `json:"hide"`
		}
		if err := json.Unmarshal([]byte(meta[legacyWorkMarkKey("tags", to)]), &tags); err != nil {
			t.Fatalf("run %d: decode target tags %q: %v", run, meta[legacyWorkMarkKey("tags", to)], err)
		}
		wantAdd := []string{"Beta", "Gamma", "Alpha", "Shared"}
		wantHide := []string{"Drop", "KeepHide"}
		if !slices.Equal(tags.Add, wantAdd) || !slices.Equal(tags.Hide, wantHide) {
			t.Fatalf("run %d: target tags = %+v, want add=%v hide=%v", run, tags, wantAdd, wantHide)
		}
		// Source keeps its marks when removeOld=false.
		if meta[legacyWorkMarkKey("favorite", f.manga)] != "2000" ||
			meta[legacyWorkMarkKey("later", f.manga)] != "3000" ||
			meta[legacyWorkMarkKey("nsfw", f.manga)] != "1" ||
			meta[fromAliasTags] == "" {
			t.Fatalf("run %d: source marks were altered with removeOld=false: %v", run, meta)
		}
	}

	// Now migrate with removeOld=true: source favorite/later/tags (and alias keys)
	// are cleaned, while source nsfw is preserved.
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
		t.Fatal(err)
	}
	meta := globalMarkMap(t, f.db, f.alice)
	if _, exists := meta[fromAliasTags]; exists {
		t.Fatalf("source alias key %s was not cleaned: %v", fromAliasTags, meta)
	}
	for _, feature := range []string{"favorite", "later", "tags"} {
		if _, exists := meta[legacyWorkMarkKey(feature, f.manga)]; exists {
			t.Fatalf("source %s still present after removeOld=true: %v", feature, meta)
		}
	}
	if got := meta[legacyWorkMarkKey("nsfw", f.manga)]; got != "1" {
		t.Fatalf("source nsfw after removeOld=true = %q, want 1 (meta=%v)", got, meta)
	}

	// Verify nsfw "0" + "0" stays "0".
	to2 := newMigrationTarget(t, f, "other-nsfw0", "/target-nsfw0")
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}: "0",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", to2)}:     "0",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to2, true); err != nil {
		t.Fatal(err)
	}
	meta = globalMarkMap(t, f.db, f.alice)
	if got := meta[legacyWorkMarkKey("nsfw", to2)]; got != "0" {
		t.Fatalf("nsfw 0+0 = %q, want 0", got)
	}
}

func TestMigrateMangaWorkMarksRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-rollback", "/target-rollback")

	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: "5000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", f.manga)}:    "6000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}:     "1",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", f.manga)}:     `{"add":["RollbackTag"],"hide":[]}`,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", to)}:          "0",
	}); err != nil {
		t.Fatal(err)
	}

	// Fail after global marks have been written/cleared inside the transaction.
	if _, err := f.db.w.ExecContext(ctx, `CREATE TEMP TRIGGER fail_after_marks BEFORE DELETE ON library_entry
		BEGIN SELECT RAISE(ABORT, 'injected-marks-rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err == nil || !strings.Contains(err.Error(), "injected-marks-rollback") {
		t.Fatalf("MigrateManga = %v, want injected failure", err)
	}
	if _, err := f.db.w.ExecContext(ctx, `DROP TRIGGER temp.fail_after_marks`); err != nil {
		t.Fatal(err)
	}

	meta := globalMarkMap(t, f.db, f.alice)
	if meta[legacyWorkMarkKey("favorite", f.manga)] != "5000" ||
		meta[legacyWorkMarkKey("later", f.manga)] != "6000" ||
		meta[legacyWorkMarkKey("nsfw", f.manga)] != "1" ||
		meta[legacyWorkMarkKey("tags", f.manga)] != `{"add":["RollbackTag"],"hide":[]}` {
		t.Fatalf("source marks not rolled back: %v", meta)
	}
	if meta[legacyWorkMarkKey("nsfw", to)] != "0" {
		t.Fatalf("target nsfw not rolled back: %v", meta)
	}
	for _, feature := range []string{"favorite", "later", "tags"} {
		if _, exists := meta[legacyWorkMarkKey(feature, to)]; exists {
			t.Fatalf("target %s leaked after rollback: %v", feature, meta)
		}
	}
}

func TestMigrateMangaRemoveOldPreservesSourceNSFW(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-keep-nsfw", "/target-keep-nsfw")

	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}: "1700000021000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", f.manga)}:    "1700000022000",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", f.manga)}:     `{"add":["KeepNSFW"],"hide":[]}`,
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", f.manga)}:     "1",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
		t.Fatal(err)
	}

	meta := globalMarkMap(t, f.db, f.alice)
	if got := meta[legacyWorkMarkKey("nsfw", to)]; got != "1" {
		t.Fatalf("target nsfw = %q, want 1 (meta=%v)", got, meta)
	}
	if got := meta[legacyWorkMarkKey("nsfw", f.manga)]; got != "1" {
		t.Fatalf("source nsfw after removeOld=true = %q, want 1 (meta=%v)", got, meta)
	}
	for _, feature := range []string{"favorite", "later", "tags"} {
		if _, exists := meta[legacyWorkMarkKey(feature, f.manga)]; exists {
			t.Fatalf("source %s should be cleared on removeOld=true: %v", feature, meta)
		}
	}
}

type shelfOverrideRow struct {
	shelfID int64
	mangaID model.MangaID
	mode    string
	addedAt int64
}

func listShelfOverrideRows(t *testing.T, db *DB, uid model.UserID) []shelfOverrideRow {
	t.Helper()
	rows, err := db.r.QueryContext(context.Background(),
		`SELECT shelf_id, manga_id, mode, added_at FROM smart_shelf_override WHERE user_id = ? ORDER BY shelf_id, manga_id`, uid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []shelfOverrideRow
	for rows.Next() {
		var r shelfOverrideRow
		if err := rows.Scan(&r.shelfID, &r.mangaID, &r.mode, &r.addedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMigrateMangaSmartShelfOverrides(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-shelf", "/target-shelf")

	// Category that matches the rule-based shelf so exclude override is observable.
	cat, err := f.db.CreateCategory(ctx, f.alice, "RuleCat")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}

	// Alice's shelves:
	// 1. includeShelf: rules never match; manual include puts the manga on the shelf.
	includeShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "ManualInclude",
		Match: "all",
		Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. excludeShelf: rules match via RuleCat; manual exclude keeps the manga off the shelf.
	excludeShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "ManualExclude",
		Match: "all",
		Rules: []ShelfRule{{Field: "category", Op: "is", Number: int64(cat.ID)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := f.db.SetShelfOverrides(ctx, f.alice, includeShelf.ID, []model.MangaID{f.manga}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetShelfOverrides(ctx, f.alice, excludeShelf.ID, []model.MangaID{f.manga}, ShelfExclude); err != nil {
		t.Fatal(err)
	}

	// Bob also has his own shelf with overrides on the same source manga.
	bobShelf, err := f.db.SaveShelf(ctx, f.bob, Shelf{
		Name:  "BobManual",
		Match: "all",
		Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetShelfOverrides(ctx, f.bob, bobShelf.ID, []model.MangaID{f.manga}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	bobBefore := listShelfOverrideRows(t, f.db, f.bob)

	// Verify baseline shelf evaluation before migration.
	if got := shelfResult(t, f.db, f.alice, includeShelf.ID); !slices.Equal(got.Matched, []model.MangaID{f.manga}) || !slices.Equal(got.Included, []model.MangaID{f.manga}) {
		t.Fatalf("pre-migrate includeShelf = %+v", got)
	}
	if got := shelfResult(t, f.db, f.alice, excludeShelf.ID); len(got.Matched) != 0 || !slices.Equal(got.Excluded, []model.MangaID{f.manga}) {
		t.Fatalf("pre-migrate excludeShelf = %+v", got)
	}

	// Migrate with removeOld=true twice to verify migration, cleanup, and idempotency.
	var firstSnapshot []shelfOverrideRow
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
			t.Fatalf("run %d: MigrateManga: %v", run, err)
		}
		aliceRows := listShelfOverrideRows(t, f.db, f.alice)
		if len(aliceRows) != 2 {
			t.Fatalf("run %d: alice override rows = %+v, want 2 rows on target only", run, aliceRows)
		}
		if aliceRows[0].shelfID != includeShelf.ID || aliceRows[0].mangaID != to || aliceRows[0].mode != ShelfInclude {
			t.Fatalf("run %d: include override = %+v, want shelf=%d manga=%d mode=include", run, aliceRows[0], includeShelf.ID, to)
		}
		if aliceRows[1].shelfID != excludeShelf.ID || aliceRows[1].mangaID != to || aliceRows[1].mode != ShelfExclude {
			t.Fatalf("run %d: exclude override = %+v, want shelf=%d manga=%d mode=exclude", run, aliceRows[1], excludeShelf.ID, to)
		}
		if run == 0 {
			firstSnapshot = aliceRows
			tick()
		} else if !slices.Equal(aliceRows, firstSnapshot) {
			t.Fatalf("repeated migration changed override rows:\n got %+v\nwant %+v", aliceRows, firstSnapshot)
		}
	}

	// Verify actual smart shelf evaluation and DownloadWork after migration.
	if got := shelfResult(t, f.db, f.alice, includeShelf.ID); !slices.Equal(got.Matched, []model.MangaID{to}) || !slices.Equal(got.Included, []model.MangaID{to}) || len(got.Excluded) != 0 {
		t.Fatalf("post-migrate includeShelf = %+v, want Matched=[%d] Included=[%d]", got, to, to)
	}
	if got := shelfResult(t, f.db, f.alice, excludeShelf.ID); len(got.Matched) != 0 || len(got.Included) != 0 || !slices.Equal(got.Excluded, []model.MangaID{to}) {
		t.Fatalf("post-migrate excludeShelf = %+v, want Matched=[] Excluded=[%d]", got, to)
	}
	dlInc, err := f.db.DownloadWork(ctx, f.alice, to, includeShelf.ID)
	if err != nil || !dlInc.ShelfMatch {
		t.Fatalf("post-migrate DownloadWork(includeShelf) = %+v, %v", dlInc, err)
	}
	dlExc, err := f.db.DownloadWork(ctx, f.alice, to, excludeShelf.ID)
	if err != nil || dlExc.ShelfMatch {
		t.Fatalf("post-migrate DownloadWork(excludeShelf) = %+v, %v; want ShelfMatch=false", dlExc, err)
	}

	// Verify Bob's overrides on source manga are untouched and Bob received nothing on target.
	bobAfter := listShelfOverrideRows(t, f.db, f.bob)
	if !slices.Equal(bobAfter, bobBefore) {
		t.Fatalf("bob overrides changed:\n got %+v\nwant %+v", bobAfter, bobBefore)
	}
	if got := shelfResult(t, f.db, f.bob, bobShelf.ID); !slices.Equal(got.Matched, []model.MangaID{f.manga}) || !slices.Equal(got.Included, []model.MangaID{f.manga}) {
		t.Fatalf("bob shelf after alice migration = %+v", got)
	}
}

func TestMigrateMangaSmartShelfOverridesConflictKeepAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	to := newMigrationTarget(t, f, "other-shelf-conflict", "/target-shelf-conflict")
	if err := f.db.AddToLibrary(ctx, f.alice, to); err != nil {
		t.Fatal(err)
	}

	newShelf := func(name string) Shelf {
		t.Helper()
		s, err := f.db.SaveShelf(ctx, f.alice, Shelf{
			Name:  name,
			Match: "all",
			Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	sSrcExcDstInc := newShelf("SrcExcDstInc")
	sSrcIncDstExc := newShelf("SrcIncDstExc")
	sSrcIncDstInc := newShelf("SrcIncDstInc")
	sSrcExcDstExc := newShelf("SrcExcDstExc")

	for _, o := range []struct {
		shelf int64
		manga model.MangaID
		mode  string
	}{
		{sSrcExcDstInc.ID, f.manga, ShelfExclude},
		{sSrcExcDstInc.ID, to, ShelfInclude},
		{sSrcIncDstExc.ID, f.manga, ShelfInclude},
		{sSrcIncDstExc.ID, to, ShelfExclude},
		{sSrcIncDstInc.ID, f.manga, ShelfInclude},
		{sSrcIncDstInc.ID, to, ShelfInclude},
		{sSrcExcDstExc.ID, f.manga, ShelfExclude},
		{sSrcExcDstExc.ID, to, ShelfExclude},
	} {
		if err := f.db.SetShelfOverrides(ctx, f.alice, o.shelf, []model.MangaID{o.manga}, o.mode); err != nil {
			t.Fatal(err)
		}
	}

	beforeRollback := listShelfOverrideRows(t, f.db, f.alice)

	// 1. Verify transaction rollback when a later step fails.
	if _, err := f.db.w.ExecContext(ctx, `CREATE TEMP TRIGGER fail_shelf_override_rollback BEFORE DELETE ON library_entry
		BEGIN SELECT RAISE(ABORT, 'injected-shelf-rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err == nil || !strings.Contains(err.Error(), "injected-shelf-rollback") {
		t.Fatalf("MigrateManga = %v, want injected failure", err)
	}
	if _, err := f.db.w.ExecContext(ctx, `DROP TRIGGER temp.fail_shelf_override_rollback`); err != nil {
		t.Fatal(err)
	}
	if afterRollback := listShelfOverrideRows(t, f.db, f.alice); !slices.Equal(afterRollback, beforeRollback) {
		t.Fatalf("overrides not rolled back:\n got %+v\nwant %+v", afterRollback, beforeRollback)
	}

	// 2. Migrate with removeOld=false twice: source overrides stay, target resolves conflicts with exclude winning, idempotently.
	var keepFirst []shelfOverrideRow
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, false); err != nil {
			t.Fatalf("removeOld=false run %d: %v", run, err)
		}
		rows := listShelfOverrideRows(t, f.db, f.alice)
		byKey := map[[2]int64]string{}
		for _, r := range rows {
			byKey[[2]int64{r.shelfID, int64(r.mangaID)}] = r.mode
		}
		// Source overrides must be preserved as-is.
		if byKey[[2]int64{sSrcExcDstInc.ID, int64(f.manga)}] != ShelfExclude ||
			byKey[[2]int64{sSrcIncDstExc.ID, int64(f.manga)}] != ShelfInclude ||
			byKey[[2]int64{sSrcIncDstInc.ID, int64(f.manga)}] != ShelfInclude ||
			byKey[[2]int64{sSrcExcDstExc.ID, int64(f.manga)}] != ShelfExclude {
			t.Fatalf("run %d: source overrides altered with removeOld=false: %+v", run, rows)
		}
		// Target overrides must follow exclude-wins conflict resolution.
		if byKey[[2]int64{sSrcExcDstInc.ID, int64(to)}] != ShelfExclude ||
			byKey[[2]int64{sSrcIncDstExc.ID, int64(to)}] != ShelfExclude ||
			byKey[[2]int64{sSrcIncDstInc.ID, int64(to)}] != ShelfInclude ||
			byKey[[2]int64{sSrcExcDstExc.ID, int64(to)}] != ShelfExclude {
			t.Fatalf("run %d: target conflict resolution wrong: %+v", run, rows)
		}
		if run == 0 {
			keepFirst = rows
			tick()
		} else if !slices.Equal(rows, keepFirst) {
			t.Fatalf("repeated removeOld=false changed rows:\n got %+v\nwant %+v", rows, keepFirst)
		}
	}

	// Verify evaluated shelves reflect exclude-wins on target while source remains in library.
	if got := shelfResult(t, f.db, f.alice, sSrcExcDstInc.ID); len(got.Matched) != 0 || !slices.Equal(got.Excluded, []model.MangaID{f.manga, to}) {
		t.Fatalf("sSrcExcDstInc = %+v, want Matched=[] Excluded=[%d %d]", got, f.manga, to)
	}
	if got := shelfResult(t, f.db, f.alice, sSrcIncDstExc.ID); !slices.Equal(got.Matched, []model.MangaID{f.manga}) || !slices.Equal(got.Excluded, []model.MangaID{to}) {
		t.Fatalf("sSrcIncDstExc = %+v, want Matched=[%d] Excluded=[%d]", got, f.manga, to)
	}
	if got := shelfResult(t, f.db, f.alice, sSrcIncDstInc.ID); !slices.Equal(got.Matched, []model.MangaID{f.manga, to}) {
		t.Fatalf("sSrcIncDstInc = %+v, want Matched=[%d %d]", got, f.manga, to)
	}

	// 3. Now migrate with removeOld=true: source overrides are removed and target keeps resolved overrides.
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, to, true); err != nil {
		t.Fatal(err)
	}
	finalRows := listShelfOverrideRows(t, f.db, f.alice)
	if len(finalRows) != 4 {
		t.Fatalf("final override rows = %+v, want 4 target rows only", finalRows)
	}
	wantTarget := map[int64]string{
		sSrcExcDstInc.ID: ShelfExclude,
		sSrcIncDstExc.ID: ShelfExclude,
		sSrcIncDstInc.ID: ShelfInclude,
		sSrcExcDstExc.ID: ShelfExclude,
	}
	for _, r := range finalRows {
		if r.mangaID != to || r.mode != wantTarget[r.shelfID] {
			t.Fatalf("final row = %+v, want manga=%d mode=%s", r, to, wantTarget[r.shelfID])
		}
	}
}

type categoryMemberRow struct {
	categoryID model.CategoryID
	mangaID    model.MangaID
	addedAt    int64
}

func listCategoryMemberRows(t *testing.T, db *DB, table string, uid model.UserID, manga model.MangaID) []categoryMemberRow {
	t.Helper()
	rows, err := db.r.QueryContext(context.Background(),
		`SELECT category_id, manga_id, added_at FROM `+table+` WHERE user_id = ? AND manga_id = ? ORDER BY category_id`, uid, manga)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []categoryMemberRow
	for rows.Next() {
		var r categoryMemberRow
		if err := rows.Scan(&r.categoryID, &r.mangaID, &r.addedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func inLibrary(t *testing.T, db *DB, uid model.UserID, manga model.MangaID) bool {
	t.Helper()
	var exists bool
	if err := db.r.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM library_entry WHERE user_id = ? AND manga_id = ?)`, uid, manga).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func enableOutsideCategory(t *testing.T, db *DB, uid model.UserID, cat model.Category) model.Category {
	t.Helper()
	allow := true
	updated, err := db.UpdateCategory(context.Background(), uid, cat.ID, CategoryPatch{
		AllowOutsideLibrary: &allow,
		Revision:            &cat.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func findPresetCategory(t *testing.T, db *DB, uid model.UserID, preset string) model.Category {
	t.Helper()
	for _, c := range mustCategories(t, db, uid) {
		if c.Preset == preset {
			return c
		}
	}
	t.Fatalf("preset category %q not found for user %d", preset, uid)
	return model.Category{}
}

func putOutsideCategories(t *testing.T, db *DB, uid model.UserID, manga model.MangaID, cats []model.CategoryID) {
	t.Helper()
	ctx := context.Background()
	if err := db.AddToLibrary(ctx, uid, manga); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMangaCategories(ctx, uid, manga, cats); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveFromLibrary(ctx, uid, manga); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateMangaExternalCategoriesPathAAndPathB(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)

	// Alice's shelves that allow outside-library memberships:
	// customEarlierSrc, customEarlierDst, and the discarded preset.
	customEarlierSrc, err := f.db.CreateCategory(ctx, f.alice, "ExtCustomSrc")
	if err != nil {
		t.Fatal(err)
	}
	customEarlierSrc = enableOutsideCategory(t, f.db, f.alice, customEarlierSrc)

	customEarlierDst, err := f.db.CreateCategory(ctx, f.alice, "ExtCustomDst")
	if err != nil {
		t.Fatal(err)
	}
	customEarlierDst = enableOutsideCategory(t, f.db, f.alice, customEarlierDst)

	discarded := enableOutsideCategory(t, f.db, f.alice, findPresetCategory(t, f.db, f.alice, "discarded"))

	// Bob's own outside-library custom shelf for multi-user isolation checks.
	bobCustom, err := f.db.CreateCategory(ctx, f.bob, "BobExtShelf")
	if err != nil {
		t.Fatal(err)
	}
	bobCustom = enableOutsideCategory(t, f.db, f.bob, bobCustom)

	t.Run("PathA", func(t *testing.T) {
		// --- Path A: outside-library source migrated with removeOld=true ---
		fromA := newMigrationTarget(t, f, "ext-src-a", "/ext-src-a")
		toA := newMigrationTarget(t, f, "ext-dst-a", "/ext-dst-a")
		if err := f.db.AddToLibrary(ctx, f.alice, toA); err != nil {
			t.Fatal(err)
		}

		// Put fromA outside library in Alice's custom shelves and discarded preset.
		putOutsideCategories(t, f.db, f.alice, fromA, []model.CategoryID{customEarlierSrc.ID, customEarlierDst.ID, discarded.ID})
		// Put toA in customEarlierSrc (later added_at) and customEarlierDst (earlier added_at) to verify conflict merge.
		if err := f.db.ChangeMangaCategories(ctx, f.alice, []model.MangaID{toA},
			[]model.CategoryID{customEarlierSrc.ID, customEarlierDst.ID}, nil); err != nil {
			t.Fatal(err)
		}
		// Set deterministic timestamps so earliest-wins merging is directly verifiable.
		for _, u := range []struct {
			table string
			cat   model.CategoryID
			manga model.MangaID
			at    int64
		}{
			{"category_external_manga", customEarlierSrc.ID, fromA, 1000},
			{"category_manga", customEarlierSrc.ID, toA, 2000},
			{"category_external_manga", customEarlierDst.ID, fromA, 4000},
			{"category_manga", customEarlierDst.ID, toA, 1500},
			{"category_external_manga", discarded.ID, fromA, 3000},
		} {
			if _, err := f.db.w.ExecContext(ctx,
				`UPDATE `+u.table+` SET added_at = ? WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
				u.at, f.alice, u.cat, u.manga); err != nil {
				t.Fatal(err)
			}
		}

		// Bob also holds fromA outside library in Bob's shelf.
		putOutsideCategories(t, f.db, f.bob, fromA, []model.CategoryID{bobCustom.ID})
		if _, err := f.db.w.ExecContext(ctx,
			`UPDATE category_external_manga SET added_at = 7777 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
			f.bob, bobCustom.ID, fromA); err != nil {
			t.Fatal(err)
		}
		bobBeforeA := listCategoryMemberRows(t, f.db, "category_external_manga", f.bob, fromA)

		// Migrate Path A twice with removeOld=true to verify migration, cleanup, and idempotency.
		wantToA := []categoryMemberRow{
			{categoryID: discarded.ID, mangaID: toA, addedAt: 3000},
			{categoryID: customEarlierSrc.ID, mangaID: toA, addedAt: 1000},
			{categoryID: customEarlierDst.ID, mangaID: toA, addedAt: 1500},
		}
		slices.SortFunc(wantToA, func(a, b categoryMemberRow) int {
			if a.categoryID < b.categoryID {
				return -1
			}
			if a.categoryID > b.categoryID {
				return 1
			}
			return 0
		})
		for run := range 2 {
			if _, err := f.db.MigrateManga(ctx, f.alice, fromA, toA, true); err != nil {
				t.Fatalf("Path A run %d: MigrateManga: %v", run, err)
			}
			if !inLibrary(t, f.db, f.alice, toA) {
				t.Fatalf("Path A run %d: target not in library", run)
			}
			if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, toA); !slices.Equal(got, wantToA) {
				t.Fatalf("Path A run %d: target category_manga =\n got %+v\nwant %+v", run, got, wantToA)
			}
			if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, toA); len(got) != 0 {
				t.Fatalf("Path A run %d: target unexpectedly in category_external_manga: %+v", run, got)
			}
			if inLibrary(t, f.db, f.alice, fromA) {
				t.Fatalf("Path A run %d: source unexpectedly in library", run)
			}
			if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, fromA); len(got) != 0 {
				t.Fatalf("Path A run %d: source still in category_manga: %+v", run, got)
			}
			if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, fromA); len(got) != 0 {
				t.Fatalf("Path A run %d: source still in category_external_manga: %+v", run, got)
			}
			if run == 0 {
				tick()
			}
		}
		if bobAfterA := listCategoryMemberRows(t, f.db, "category_external_manga", f.bob, fromA); !slices.Equal(bobAfterA, bobBeforeA) {
			t.Fatalf("Path A: bob external categories changed:\n got %+v\nwant %+v", bobAfterA, bobBeforeA)
		}
		if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.bob, toA); len(got) != 0 {
			t.Fatalf("Path A: bob unexpectedly received target external categories: %+v", got)
		}
	})

	t.Run("PathB", func(t *testing.T) {
		// --- Path B: in-library source in allow_outside_library=1 shelves migrated with removeOld=true ---
		toB := newMigrationTarget(t, f, "ext-dst-b", "/ext-dst-b")
		if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{customEarlierSrc.ID, discarded.ID}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`UPDATE category_manga SET added_at = 5000 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
			f.alice, customEarlierSrc.ID, f.manga); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`UPDATE category_manga SET added_at = 6000 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
			f.alice, discarded.ID, f.manga); err != nil {
			t.Fatal(err)
		}

		// Bob holds f.manga outside library in Bob's shelf.
		putOutsideCategories(t, f.db, f.bob, f.manga, []model.CategoryID{bobCustom.ID})
		bobBeforeB := listCategoryMemberRows(t, f.db, "category_external_manga", f.bob, f.manga)

		wantToB := []categoryMemberRow{
			{categoryID: discarded.ID, mangaID: toB, addedAt: 6000},
			{categoryID: customEarlierSrc.ID, mangaID: toB, addedAt: 5000},
		}
		slices.SortFunc(wantToB, func(a, b categoryMemberRow) int {
			if a.categoryID < b.categoryID {
				return -1
			}
			if a.categoryID > b.categoryID {
				return 1
			}
			return 0
		})
		for run := range 2 {
			if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, toB, true); err != nil {
				t.Fatalf("Path B run %d: MigrateManga: %v", run, err)
			}
			if !inLibrary(t, f.db, f.alice, toB) {
				t.Fatalf("Path B run %d: target not in library", run)
			}
			if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, toB); !slices.Equal(got, wantToB) {
				t.Fatalf("Path B run %d: target category_manga =\n got %+v\nwant %+v", run, got, wantToB)
			}
			if inLibrary(t, f.db, f.alice, f.manga) {
				t.Fatalf("Path B run %d: source still in library", run)
			}
			if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, f.manga); len(got) != 0 {
				t.Fatalf("Path B run %d: source still in category_manga: %+v", run, got)
			}
			if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, f.manga); len(got) != 0 {
				t.Fatalf("Path B run %d: ghost copy left in category_external_manga: %+v", run, got)
			}
			if run == 0 {
				tick()
			}
		}
		if bobAfterB := listCategoryMemberRows(t, f.db, "category_external_manga", f.bob, f.manga); !slices.Equal(bobAfterB, bobBeforeB) {
			t.Fatalf("Path B: bob external categories changed:\n got %+v\nwant %+v", bobAfterB, bobBeforeB)
		}
	})
}

func TestMigrateMangaExternalCategoriesKeepAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)

	customCat, err := f.db.CreateCategory(ctx, f.alice, "ExtKeep")
	if err != nil {
		t.Fatal(err)
	}
	customCat = enableOutsideCategory(t, f.db, f.alice, customCat)
	discarded := enableOutsideCategory(t, f.db, f.alice, findPresetCategory(t, f.db, f.alice, "discarded"))

	// Setup Path A (outside library) and Path B (in library).
	fromA := newMigrationTarget(t, f, "keep-src-a", "/keep-src-a")
	toA := newMigrationTarget(t, f, "keep-dst-a", "/keep-dst-a")
	toB := newMigrationTarget(t, f, "keep-dst-b", "/keep-dst-b")

	putOutsideCategories(t, f.db, f.alice, fromA, []model.CategoryID{customCat.ID, discarded.ID})
	if _, err := f.db.w.ExecContext(ctx,
		`UPDATE category_external_manga SET added_at = 2100 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
		f.alice, customCat.ID, fromA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx,
		`UPDATE category_external_manga SET added_at = 2200 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
		f.alice, discarded.ID, fromA); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{customCat.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx,
		`UPDATE category_manga SET added_at = 3100 WHERE user_id = ? AND category_id = ? AND manga_id = ?`,
		f.alice, customCat.ID, f.manga); err != nil {
		t.Fatal(err)
	}

	// 1. Verify removeOld=false preserves source state and is idempotent across repeated calls.
	fromAExtBefore := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, fromA)
	var toAFirst []categoryMemberRow
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, fromA, toA, false); err != nil {
			t.Fatalf("Path A removeOld=false run %d: %v", run, err)
		}
		if inLibrary(t, f.db, f.alice, fromA) {
			t.Fatalf("Path A removeOld=false run %d: source unexpectedly added to library", run)
		}
		if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, fromA); !slices.Equal(got, fromAExtBefore) {
			t.Fatalf("Path A removeOld=false run %d: source external rows altered:\n got %+v\nwant %+v", run, got, fromAExtBefore)
		}
		toRows := listCategoryMemberRows(t, f.db, "category_manga", f.alice, toA)
		if len(toRows) != 2 {
			t.Fatalf("Path A removeOld=false run %d: target category_manga = %+v, want 2 rows", run, toRows)
		}
		if run == 0 {
			toAFirst = toRows
			tick()
		} else if !slices.Equal(toRows, toAFirst) {
			t.Fatalf("Path A removeOld=false repeated call changed target rows:\n got %+v\nwant %+v", toRows, toAFirst)
		}
	}

	fromBCatBefore := listCategoryMemberRows(t, f.db, "category_manga", f.alice, f.manga)
	var toBFirst []categoryMemberRow
	for run := range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, toB, false); err != nil {
			t.Fatalf("Path B removeOld=false run %d: %v", run, err)
		}
		if !inLibrary(t, f.db, f.alice, f.manga) {
			t.Fatalf("Path B removeOld=false run %d: source removed from library", run)
		}
		if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, f.manga); !slices.Equal(got, fromBCatBefore) {
			t.Fatalf("Path B removeOld=false run %d: source category_manga altered:\n got %+v\nwant %+v", run, got, fromBCatBefore)
		}
		if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, f.manga); len(got) != 0 {
			t.Fatalf("Path B removeOld=false run %d: source unexpectedly in category_external_manga: %+v", run, got)
		}
		toRows := listCategoryMemberRows(t, f.db, "category_manga", f.alice, toB)
		if len(toRows) != 1 || toRows[0].categoryID != customCat.ID || toRows[0].addedAt != 3100 {
			t.Fatalf("Path B removeOld=false run %d: target category_manga = %+v", run, toRows)
		}
		if run == 0 {
			toBFirst = toRows
			tick()
		} else if !slices.Equal(toRows, toBFirst) {
			t.Fatalf("Path B removeOld=false repeated call changed target rows:\n got %+v\nwant %+v", toRows, toBFirst)
		}
	}

	// 2. Verify transaction atomicity: inject failure during category_external_manga cleanup.
	toRollbackA := newMigrationTarget(t, f, "rb-dst-a", "/rb-dst-a")
	toRollbackB := newMigrationTarget(t, f, "rb-dst-b", "/rb-dst-b")
	if _, err := f.db.w.ExecContext(ctx, `CREATE TEMP TRIGGER fail_external_cat_cleanup BEFORE DELETE ON category_external_manga
		BEGIN SELECT RAISE(ABORT, 'injected-external-cat-rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, fromA, toRollbackA, true); err == nil || !strings.Contains(err.Error(), "injected-external-cat-rollback") {
		t.Fatalf("Path A rollback MigrateManga = %v, want injected failure", err)
	}
	if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, toRollbackB, true); err == nil || !strings.Contains(err.Error(), "injected-external-cat-rollback") {
		t.Fatalf("Path B rollback MigrateManga = %v, want injected failure", err)
	}
	if _, err := f.db.w.ExecContext(ctx, `DROP TRIGGER temp.fail_external_cat_cleanup`); err != nil {
		t.Fatal(err)
	}

	// Path A rollback check: fromA external rows intact, toRollbackA untouched.
	if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, fromA); !slices.Equal(got, fromAExtBefore) {
		t.Fatalf("Path A rollback lost source external rows:\n got %+v\nwant %+v", got, fromAExtBefore)
	}
	if inLibrary(t, f.db, f.alice, toRollbackA) || len(listCategoryMemberRows(t, f.db, "category_manga", f.alice, toRollbackA)) != 0 {
		t.Fatalf("Path A rollback left partial target state")
	}
	// Path B rollback check: f.manga still in library and category_manga with 0 external rows, toRollbackB untouched.
	if !inLibrary(t, f.db, f.alice, f.manga) {
		t.Fatalf("Path B rollback removed source from library")
	}
	if got := listCategoryMemberRows(t, f.db, "category_manga", f.alice, f.manga); !slices.Equal(got, fromBCatBefore) {
		t.Fatalf("Path B rollback altered source category_manga:\n got %+v\nwant %+v", got, fromBCatBefore)
	}
	if got := listCategoryMemberRows(t, f.db, "category_external_manga", f.alice, f.manga); len(got) != 0 {
		t.Fatalf("Path B rollback left ghost external rows: %+v", got)
	}
	if inLibrary(t, f.db, f.alice, toRollbackB) || len(listCategoryMemberRows(t, f.db, "category_manga", f.alice, toRollbackB)) != 0 {
		t.Fatalf("Path B rollback left partial target state")
	}
}
