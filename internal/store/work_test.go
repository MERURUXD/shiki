package store

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func addWorkManga(t *testing.T, db *DB, source model.SourceID, url string) model.MangaID {
	t.Helper()
	manga, err := db.AddBrowsedManga(t.Context(), source, []model.MangaInfo{{URL: url, Title: url}})
	if err != nil {
		t.Fatal(err)
	}
	return manga[0].ID
}

func createTestWork(t *testing.T, db *DB, uid model.UserID, primary model.MangaID, members ...model.MangaID) Work {
	t.Helper()
	work, changed, err := db.SaveWork(t.Context(), uid, 0, 0, primary, members)
	if err != nil || !changed || work.ID <= 0 || work.Revision != 1 {
		t.Fatalf("create work = %+v, %v, %v", work, changed, err)
	}
	return work
}

func assertWork(t *testing.T, got Work, err error, want Work) {
	t.Helper()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("work = %+v, %v; want %+v", got, err, want)
	}
}

func TestWorkOwnershipAndRevision(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a := f.manga
	source := mustManga(t, f.db, a).SourceID
	b := addWorkManga(t, f.db, source, "/edition/b")
	c := addWorkManga(t, f.db, source, "/edition/c")
	members := []model.MangaID{b, a, b}
	work := createTestWork(t, f.db, f.alice, a, members...)
	if !slices.Equal(members, []model.MangaID{b, a, b}) || !slices.Equal(work.MangaIDs, []model.MangaID{a, b}) {
		t.Fatalf("member normalization changed input or returned the wrong set: input %v, work %+v", members, work)
	}
	got, changed, err := f.db.SaveWork(ctx, f.alice, 0, 0, a, []model.MangaID{a, b})
	assertWork(t, got, err, work)
	if changed {
		t.Fatal("exact creation retry changed the work")
	}
	got, err = f.db.WorkForManga(ctx, f.alice, b)
	assertWork(t, got, err, work)
	if _, err := f.db.WorkForManga(ctx, f.bob, b); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Bob looked up Alice's membership: %v", err)
	}
	bob := createTestWork(t, f.db, f.bob, c, a, c)
	if _, err := f.db.Work(ctx, f.bob, work.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Bob looked up Alice's work: %v", err)
	}
	if _, changed, err := f.db.SaveWork(ctx, f.bob, work.ID, 1, c, []model.MangaID{a, c}); changed || !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Bob replaced Alice's work: %v, %v", changed, err)
	}
	if changed, err := f.db.DeleteWork(ctx, f.bob, work.ID, 1); changed || !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("Bob deleted Alice's work: %v, %v", changed, err)
	}

	for _, tc := range []struct {
		name     string
		id       model.WorkID
		revision int64
		primary  model.MangaID
		members  []model.MangaID
		want     error
	}{
		{"wrong primary", work.ID, 1, c, []model.MangaID{a, b}, model.ErrInvalid},
		{"one distinct member", 0, 0, c, []model.MangaID{c, c}, model.ErrInvalid},
		{"unknown member", work.ID, 1, b, []model.MangaID{b, 999_999}, model.ErrNotFound},
		{"overlap at primary", 0, 0, a, []model.MangaID{a, c}, model.ErrConflict},
		{"overlap at secondary", 0, 0, c, []model.MangaID{a, c}, model.ErrConflict},
		{"different primary", 0, 0, b, []model.MangaID{a, b}, model.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, changed, err := f.db.SaveWork(t.Context(), f.alice, tc.id, tc.revision, tc.primary, tc.members); changed || !errors.Is(err, tc.want) {
				t.Fatalf("save = %v, %v; want %v", changed, err, tc.want)
			}
			got, err := f.db.Work(t.Context(), f.alice, work.ID)
			assertWork(t, got, err, work)
		})
	}

	next := Work{ID: work.ID, Revision: 2, PrimaryMangaID: b, MangaIDs: []model.MangaID{b}}
	got, changed, err = f.db.SaveWork(ctx, f.alice, work.ID, 1, b, []model.MangaID{b})
	assertWork(t, got, err, next)
	if !changed {
		t.Fatal("replacing a work reported no change")
	}
	if _, err := f.db.WorkForManga(ctx, f.alice, a); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unlinked manga still has a work: %v", err)
	}
	got, changed, err = f.db.SaveWork(ctx, f.alice, work.ID, 1, b, []model.MangaID{b})
	assertWork(t, got, err, next)
	if changed {
		t.Fatal("exact replacement retry changed the work")
	}
	if _, changed, err := f.db.SaveWork(ctx, f.alice, work.ID, 1, b, []model.MangaID{b, c}); changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale replacement = %v, %v", changed, err)
	}
	other := createTestWork(t, f.db, f.alice, c, a, c)
	if _, changed, err := f.db.SaveWork(ctx, f.alice, work.ID, 2, b, []model.MangaID{b, c}); changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("replacement using another work's member = %v, %v", changed, err)
	}
	got, err = f.db.Work(ctx, f.alice, other.ID)
	assertWork(t, got, err, other)
	got, err = f.db.WorkForManga(ctx, f.bob, a)
	assertWork(t, got, err, bob)
	if changed, err := f.db.DeleteWork(ctx, f.alice, work.ID, 1); changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale delete = %v, %v", changed, err)
	}
	if changed, err := f.db.DeleteWork(ctx, f.alice, work.ID, 2); !changed || err != nil {
		t.Fatalf("delete = %v, %v", changed, err)
	}
	if changed, err := f.db.DeleteWork(ctx, f.alice, work.ID, 2); changed || !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("delete retry = %v, %v", changed, err)
	}
	// Deleting the highest ID must not allow it to be issued again.
	if changed, err := f.db.DeleteWork(ctx, f.alice, other.ID, 1); !changed || err != nil {
		t.Fatalf("delete highest work ID = %v, %v", changed, err)
	}
	if newer := createTestWork(t, f.db, f.alice, b, a, b); newer.ID <= other.ID {
		t.Fatalf("reused deleted work ID: %+v after %+v", newer, other)
	}
}

func TestWorkMemberLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	info := make([]model.MangaInfo, MaxWorkMembers+1)
	for i := range info {
		info[i] = model.MangaInfo{URL: fmt.Sprintf("/edition/%d", i), Title: "Fiction"}
	}
	manga, err := f.db.AddBrowsedManga(ctx, source, info)
	if err != nil {
		t.Fatal(err)
	}
	members := make([]model.MangaID, len(manga))
	for i, m := range manga {
		members[i] = m.ID
	}
	if _, changed, err := f.db.SaveWork(ctx, f.alice, 0, 0, members[0], members); changed || !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("create above member limit = %v, %v", changed, err)
	}
	work := createTestWork(t, f.db, f.alice, members[0], members[:MaxWorkMembers]...)
	if _, changed, err := f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, members[0], members); changed || !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("replace above member limit = %v, %v", changed, err)
	}
	got, err := f.db.Work(ctx, f.alice, work.ID)
	assertWork(t, got, err, work)
}

func TestConcurrentWorkCreation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a := f.manga
	source := mustManga(t, f.db, a).SourceID
	b := addWorkManga(t, f.db, source, "/edition/b")
	c := addWorkManga(t, f.db, source, "/edition/c")
	// Use separate handles as well as goroutines so SQLite has to serialize
	// the membership check with the write.
	second := openAt(t, f.db.path)
	type result struct {
		work    Work
		changed bool
		err     error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for i, db := range []*DB{f.db, second} {
		go func() {
			<-start
			member := []model.MangaID{b, c}[i]
			work, changed, err := db.SaveWork(t.Context(), f.alice, 0, 0, member, []model.MangaID{a, member})
			results <- result{work, changed, err}
		}()
	}
	close(start)
	var winner Work
	var conflicts int
	for range 2 {
		got := <-results
		switch {
		case got.err == nil && got.changed:
			if winner.ID != 0 {
				t.Errorf("two overlapping writes succeeded: %+v and %+v", winner, got.work)
			}
			winner = got.work
		case errors.Is(got.err, model.ErrConflict) && !got.changed:
			conflicts++
		default:
			t.Errorf("unexpected save result: %+v", got)
		}
	}
	if winner.ID == 0 || conflicts != 1 {
		t.Fatalf("overlapping writes produced %+v and %d conflicts", winner, conflicts)
	}
	got, err := second.WorkForManga(t.Context(), f.alice, a)
	assertWork(t, got, err, winner)
	got, changed, err := f.db.SaveWork(t.Context(), f.alice, 0, 0, winner.PrimaryMangaID, winner.MangaIDs)
	assertWork(t, got, err, winner)
	if changed {
		t.Fatal("retry after concurrent writes changed the winner")
	}
}

func TestLibraryWorksProjectsExistingFavorites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := upgradeFrom(t, 26,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0), (2, 'bob', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fiction', 'plugin', 'Fiction')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES
			(1, 1, '/a', 'A', 0), (2, 1, '/b', 'B', 0), (3, 1, '/c', 'C', 0),
			(4, 1, '/d', 'D', 0), (5, 1, '/e', 'E', 0), (6, 1, '/f', 'F', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES (1, 1, '/a/1', 'A1', 0),
			(2, 1, '/a/2', 'A2', 0), (3, 4, '/d/1', 'D1', 0)`,
		`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (1, 1, 200), (1, 2, 100), (1, 3, 200), (2, 1, 300)`,
		`INSERT INTO category (id, user_id, name, sort) VALUES
			(2, 1, 'Later', 1), (9, 1, 'Earlier', 0), (10, 2, 'Bobs category', 0)`,
		`INSERT INTO category_manga (user_id, category_id, manga_id) VALUES
			(1, 2, 1), (1, 9, 2), (1, 2, 2), (2, 10, 1)`,
	)
	old, err := db.LibraryItems(ctx, 1)
	if err != nil || len(old) != 3 || old[0].MangaID != 1 || old[1].MangaID != 3 || old[2].MangaID != 2 {
		t.Fatalf("legacy library after upgrade = %+v, %v", old, err)
	}
	ungrouped, err := db.LibraryWorks(ctx, 1)
	if err != nil || len(ungrouped) != len(old) {
		t.Fatalf("ungrouped library = %+v, %v", ungrouped, err)
	}
	for i, it := range ungrouped {
		entry := old[i]
		if it.ID != 0 || it.Revision != 0 || it.PrimaryMangaID != entry.MangaID ||
			!slices.Equal(it.MangaIDs, []model.MangaID{entry.MangaID}) || !it.AddedAt.Equal(entry.AddedAt) ||
			!slices.Equal(it.Categories, entry.Categories) || !reflect.DeepEqual(it.MangaSummary, entry.MangaSummary) {
			t.Fatalf("ungrouped card = %+v, legacy entry = %+v", it, entry)
		}
	}

	work := createTestWork(t, db, 1, 4, 1, 2, 4)
	createTestWork(t, db, 1, 5, 5, 6)
	cards, err := db.LibraryWorks(ctx, 1)
	if err != nil || len(cards) != 2 || cards[0].PrimaryMangaID != 3 {
		t.Fatalf("grouped library = %+v, %v", cards, err)
	}
	card := cards[1]
	assertWork(t, card.Work, nil, work)
	if card.Manga.ID != 4 || card.Manga.Title != "D" || card.InLibrary || card.ChapterCount != 1 || card.UnreadCount != 1 ||
		card.AddedAt.UnixMilli() != 100 || !slices.Equal(card.Categories, []model.CategoryID{9, 2}) {
		t.Fatalf("grouped card = %+v", card)
	}
	bobs, err := db.LibraryWorks(ctx, 2)
	if err != nil || len(bobs) != 1 || bobs[0].ID != 0 || bobs[0].PrimaryMangaID != 1 ||
		!slices.Equal(bobs[0].Categories, []model.CategoryID{10}) {
		t.Fatalf("Bob's library = %+v, %v", bobs, err)
	}
	afterGrouping, err := db.LibraryItems(ctx, 1)
	if err != nil || !reflect.DeepEqual(afterGrouping, old) {
		t.Fatalf("grouping changed the legacy library: %+v, %v", afterGrouping, err)
	}
	if err := db.RemoveFromLibrary(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	cards, err = db.LibraryWorks(ctx, 1)
	if err != nil || len(cards) != 2 || cards[1].ID != work.ID || cards[1].AddedAt.UnixMilli() != 200 ||
		!slices.Equal(cards[1].Categories, []model.CategoryID{2}) {
		t.Fatalf("library after removing the oldest favorite = %+v, %v", cards, err)
	}
	if err := db.RemoveFromLibrary(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	cards, err = db.LibraryWorks(ctx, 1)
	if err != nil || len(cards) != 1 || cards[0].PrimaryMangaID != 3 {
		t.Fatalf("library after removing the last work favorite = %+v, %v", cards, err)
	}
	got, err := db.Work(ctx, 1, work.ID)
	assertWork(t, got, err, work)
}

func TestWorkGuardsLegacyMigration(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	target := addWorkManga(t, f.db, source, "/edition/target")
	extra := addWorkManga(t, f.db, source, "/edition/extra")
	sync, err := f.db.SyncChapters(ctx, target, []model.ChapterInfo{{URL: "/edition/target/1", Name: "1", Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{f.alice, f.bob} {
		_, err := f.db.RecordReading(ctx, uid, []ReadSession{{
			Chapter: f.chapters[0], StartedAt: time.Unix(1700000000, 0), Duration: time.Minute,
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Even a client that passed preflight earlier must be checked again.
	if err := f.db.CheckWorkMigration(ctx, f.alice, f.manga, target); err != nil {
		t.Fatal(err)
	}
	createTestWork(t, f.db, f.alice, f.manga, f.manga, extra)
	for _, pair := range [][2]model.MangaID{{f.manga, target}, {target, f.manga}} {
		if err := f.db.CheckWorkMigration(ctx, f.alice, pair[0], pair[1]); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("preflight for %v = %v", pair, err)
		}
		if _, err := f.db.MigrateManga(ctx, f.alice, pair[0], pair[1], true); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("legacy migration for %v = %v", pair, err)
		}
	}
	if err := f.db.CheckWorkMigration(ctx, f.bob, f.manga, target); err != nil {
		t.Fatal(err)
	}
	if res, err := f.db.MigrateManga(ctx, f.bob, f.manga, target, true); err != nil || res.Matched != 1 {
		t.Fatalf("Bob's ungrouped migration = %+v, %v", res, err)
	}
	for _, tc := range []struct {
		uid model.UserID
		mid model.MangaID
		cid model.ChapterID
	}{{f.alice, f.manga, f.chapters[0]}, {f.bob, target, sync.IDs[0]}} {
		sessions, _, err := f.db.ReadingSessions(ctx, tc.uid, ReadingQuery{Limit: 2})
		if err != nil || len(sessions) != 1 || sessions[0].Manga != tc.mid || sessions[0].Chapter != tc.cid {
			t.Fatalf("user %d sessions = %+v, %v", tc.uid, sessions, err)
		}
		lib, err := f.db.Library(ctx, tc.uid)
		if err != nil || len(lib) != 1 || lib[0].MangaID != tc.mid {
			t.Fatalf("user %d legacy library = %+v, %v", tc.uid, lib, err)
		}
	}
}

func TestPluginTakeoverFoldsWorkMembers(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"source only", "same work", "distinct works", "empty losing work", "losing secondary"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			install := func(version string, aliases []int64) InstallResult {
				t.Helper()
				res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: version},
					[]PluginSource{{Key: "plugin", Name: "Plugin", MihonIDs: aliases}})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			install("1.0.0", nil)
			sources, err := f.db.Sources(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var native model.SourceID
			for _, s := range sources {
				if s.Key == "plugin" {
					native = s.ID
				}
			}
			to := addWorkManga(t, f.db, native, "/collision")
			_, from, _ := importForeign(t, f, 42, "/collision")
			extra := addWorkManga(t, f.db, native, "/extra")
			backup := addWorkManga(t, f.db, native, "/backup")
			a := f.manga
			var alice, retained Work
			switch scenario {
			case "source only":
				alice = createTestWork(t, f.db, f.alice, from, a, from)
			case "same work":
				alice = createTestWork(t, f.db, f.alice, from, from, to)
			case "distinct works":
				alice = createTestWork(t, f.db, f.alice, from, from, extra, a)
				retained = createTestWork(t, f.db, f.alice, backup, to, backup)
			case "empty losing work":
				alice = createTestWork(t, f.db, f.alice, from, from, a)
				var changed bool
				alice, changed, err = f.db.SaveWork(ctx, f.alice, alice.ID, 1, from, []model.MangaID{from})
				if err != nil || !changed || alice.Revision != 2 {
					t.Fatalf("unlink leaving one member = %+v, %v, %v", alice, changed, err)
				}
				retained = createTestWork(t, f.db, f.alice, to, to, backup)
			case "losing secondary":
				alice = createTestWork(t, f.db, f.alice, extra, from, extra, a)
				retained = createTestWork(t, f.db, f.alice, to, to, backup)
			}
			// Bob has only the destination, which stays in his own work.
			bob := createTestWork(t, f.db, f.bob, a, a, to)
			if result := install("1.1.0", []int64{42}); result.MergedManga != 1 {
				t.Fatalf("takeover = %+v", result)
			}
			if _, err := f.db.Manga(ctx, from); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("catalog still contains the folded manga: %v", err)
			}
			if _, err := f.db.WorkForManga(ctx, f.alice, from); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("folded manga still has a membership: %v", err)
			}
			got, err := f.db.WorkForManga(ctx, f.bob, to)
			assertWork(t, got, err, bob)

			want := alice
			want.Revision++
			switch scenario {
			case "source only":
				want.PrimaryMangaID, want.MangaIDs = to, []model.MangaID{a, to}
			case "same work":
				want.PrimaryMangaID, want.MangaIDs = to, []model.MangaID{to}
			case "distinct works":
				want.PrimaryMangaID, want.MangaIDs = a, []model.MangaID{a, extra}
			case "losing secondary":
				want.MangaIDs = []model.MangaID{a, extra}
			}
			got, err = f.db.Work(ctx, f.alice, alice.ID)
			if scenario == "empty losing work" {
				if !errors.Is(err, model.ErrNotFound) {
					t.Fatalf("empty losing work survived: %+v, %v", got, err)
				}
			} else {
				assertWork(t, got, err, want)
			}

			got, err = f.db.WorkForManga(ctx, f.alice, to)
			if retained.ID != 0 {
				assertWork(t, got, err, retained)
			} else {
				assertWork(t, got, err, want)
			}
			cards, err := f.db.LibraryWorks(ctx, f.alice)
			if err != nil || !slices.ContainsFunc(cards, func(card WorkLibraryItem) bool {
				return card.ID == got.ID && slices.Contains(card.MangaIDs, to)
			}) {
				t.Fatalf("folded work missing from the library: %+v, %v", cards, err)
			}
		})
	}
}

func TestUndoWorkLinkInvalidatedByWorkTrack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a := f.manga
	source := mustManga(t, f.db, a).SourceID
	b := addWorkManga(t, f.db, source, "/edition/b")
	c := addWorkManga(t, f.db, source, "/edition/c")
	d := addWorkManga(t, f.db, source, "/edition/d")

	// SaveWorkTrack invalidates the undo token so UndoWorkLink cannot leak tracks to a detached member.
	work := createTestWork(t, f.db, f.alice, a, a, b)
	if _, err := f.db.SaveWorkTrack(ctx, f.alice, work.ID, model.Track{
		UserID: f.alice, Tracker: model.TrackerAniList, RemoteID: 1001, Title: "Moon", Status: 1, LastChapterRead: 5,
	}); err != nil {
		t.Fatal(err)
	}
	work, changed, err := f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, a, []model.MangaID{a, b, c})
	if err != nil || !changed {
		t.Fatalf("add member C: %+v, %v, %v", work, changed, err)
	}
	// A conflicting SaveWorkTrack does not invalidate the undo token.
	if _, err := f.db.SaveWorkTrack(ctx, f.alice, work.ID, model.Track{
		UserID: f.alice, Tracker: model.TrackerAniList, RemoteID: 1002, Title: "Sun",
	}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("conflicting SaveWorkTrack = %v, want ErrConflict", err)
	}
	// A successful SaveWorkTrack syncs C and invalidates the undo token.
	if _, err := f.db.SaveWorkTrack(ctx, f.alice, work.ID, model.Track{
		UserID: f.alice, Tracker: model.TrackerAniList, RemoteID: 1001, Title: "Moon", Status: 1, LastChapterRead: 6,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, work.ID, work.Revision); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("UndoWorkLink after SaveWorkTrack = %v, want ErrConflict", err)
	}

	// DeleteWorkTrack also invalidates the undo token, while a missing delete does not.
	work, changed, err = f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, a, []model.MangaID{a, b, c, d})
	if err != nil || !changed {
		t.Fatalf("add member D: %+v, %v, %v", work, changed, err)
	}
	if _, err := f.db.DeleteWorkTrack(ctx, f.alice, work.ID, model.TrackerAniList, 9999); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing DeleteWorkTrack = %v, want ErrNotFound", err)
	}
	if _, err := f.db.DeleteWorkTrack(ctx, f.alice, work.ID, model.TrackerAniList, 1001); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, work.ID, work.Revision); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("UndoWorkLink after DeleteWorkTrack = %v, want ErrConflict", err)
	}

	// SaveWorkTrack does not invalidate the undo token when every member is already bound to the same remote entry
	// (e.g. RefreshWork / AdvanceWork after linking already-bound editions).
	e := addWorkManga(t, f.db, source, "/edition/e")
	g := addWorkManga(t, f.db, source, "/edition/g")
	for _, mid := range []model.MangaID{e, g} {
		if _, err := f.db.SaveTrack(ctx, model.Track{
			UserID: f.alice, MangaID: mid, Tracker: model.TrackerAniList, RemoteID: 2002, Title: "Star", Status: 1, LastChapterRead: 3,
		}); err != nil {
			t.Fatal(err)
		}
	}
	w2 := createTestWork(t, f.db, f.alice, e, e, g)
	if _, err := f.db.SaveWorkTrack(ctx, f.alice, w2.ID, model.Track{
		UserID: f.alice, Tracker: model.TrackerAniList, RemoteID: 2002, Title: "Star", Status: 1, LastChapterRead: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, w2.ID, w2.Revision); err != nil {
		t.Fatalf("UndoWorkLink after no-new-binding SaveWorkTrack = %v, want nil", err)
	}
}

func TestLibraryWorksIncludesExternalMemberCategories(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	// m1 (f.manga) is in library; m2 is an outside-library work member; m3 is a standalone outside-library manga;
	// m0 is an uncategorized in-library manga added later so it sorts first (out[0]) and detects index-0 pollution.
	m1 := f.manga
	m2 := addWorkManga(t, f.db, f.source, "/ext-work/m2")
	m3 := addWorkManga(t, f.db, f.source, "/ext-work/m3")
	m0 := addWorkManga(t, f.db, f.source, "/ext-work/m0")
	if err := f.db.AddToLibrary(ctx, f.alice, m0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `UPDATE library_entry SET added_at = added_at + 1000 WHERE user_id = ? AND manga_id = ?`, f.alice, m0); err != nil {
		t.Fatal(err)
	}

	makeExternalCat := func(name string) model.Category {
		t.Helper()
		cat, err := f.db.CreateCategory(ctx, f.alice, name)
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision})
		if err != nil {
			t.Fatal(err)
		}
		return cat
	}
	extCat := makeExternalCat("ExternalOnly")
	sharedCat := makeExternalCat("Shared")
	strayCat := makeExternalCat("StrayExternal")

	// Place m2 on extCat and sharedCat, and m3 on strayCat, then remove both from library so their
	// allow_outside_library memberships live in category_external_manga.
	for _, tc := range []struct {
		mid  model.MangaID
		cats []model.CategoryID
	}{
		{m2, []model.CategoryID{extCat.ID, sharedCat.ID}},
		{m3, []model.CategoryID{strayCat.ID}},
	} {
		if err := f.db.AddToLibrary(ctx, f.alice, tc.mid); err != nil {
			t.Fatal(err)
		}
		if err := f.db.SetMangaCategories(ctx, f.alice, tc.mid, tc.cats); err != nil {
			t.Fatal(err)
		}
		if err := f.db.RemoveFromLibrary(ctx, f.alice, tc.mid); err != nil {
			t.Fatal(err)
		}
	}
	// Put m1 on sharedCat too so both category_manga and category_external_manga hold sharedCat for the work.
	if err := f.db.SetMangaCategories(ctx, f.alice, m1, []model.CategoryID{sharedCat.ID}); err != nil {
		t.Fatal(err)
	}
	// Reorder categories so sharedCat sorts before extCat, testing c.sort, c.id ordering across both tables.
	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var order []model.CategoryID
	for _, c := range cats {
		if c.ID != extCat.ID && c.ID != sharedCat.ID {
			order = append(order, c.ID)
		}
	}
	order = append(order, sharedCat.ID, extCat.ID)
	if err := f.db.ReorderCategories(ctx, f.alice, order); err != nil {
		t.Fatal(err)
	}

	work := createTestWork(t, f.db, f.alice, m1, m1, m2)

	// Linking must not implicitly insert m2 into library_entry.
	var inLib int
	if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM library_entry WHERE user_id = ? AND manga_id = ?`, f.alice, m2).Scan(&inLib); err != nil || inLib != 0 {
		t.Fatalf("m2 library_entry count = %d, err = %v; want 0", inLib, err)
	}

	cards, err := f.db.LibraryWorks(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 {
		t.Fatalf("LibraryWorks len = %d (%+v), want 2 (m3 must not enter library cards)", len(cards), cards)
	}
	if cards[0].PrimaryMangaID != m0 {
		t.Fatalf("cards[0].PrimaryMangaID = %d, want %d", cards[0].PrimaryMangaID, m0)
	}
	if len(cards[0].Categories) != 0 {
		t.Fatalf("cards[0].Categories = %v, want empty (must not be polluted by standalone outside-library manga m3)", cards[0].Categories)
	}
	if cards[1].ID != work.ID {
		t.Fatalf("cards[1].ID = %d, want %d", cards[1].ID, work.ID)
	}
	wantCats := []model.CategoryID{sharedCat.ID, extCat.ID}
	if !slices.Equal(cards[1].Categories, wantCats) {
		t.Fatalf("work card Categories = %v, want %v (ordered by sort,id and deduplicated)", cards[1].Categories, wantCats)
	}
}

func TestSaveAndDeleteMangaTrack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a := f.manga
	source := mustManga(t, f.db, a).SourceID
	b := addWorkManga(t, f.db, source, "/manga-track/b")
	c := addWorkManga(t, f.db, source, "/manga-track/c")

	// Unknown manga fails with ErrNotFound.
	if _, err := f.db.SaveMangaTrack(ctx, f.alice, 999_999, model.Track{
		Tracker: model.TrackerAniList, RemoteID: 1001, Title: "Missing",
	}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("SaveMangaTrack unknown manga = %v, want ErrNotFound", err)
	}

	// Standalone save writes only that manga and returns its assigned TrackID.
	solo, err := f.db.SaveMangaTrack(ctx, f.alice, c, model.Track{
		Tracker: model.TrackerAniList, RemoteID: 1002, Title: "Solo", LastChapterRead: 4,
	})
	if err != nil || solo.ID <= 0 || solo.MangaID != c || solo.RemoteID != 1002 || solo.LastChapterRead != 4 {
		t.Fatalf("standalone SaveMangaTrack = %+v, %v", solo, err)
	}

	// Work member save syncs all members, returns target member's own Track, and invalidates UndoWorkLink.
	work := createTestWork(t, f.db, f.alice, a, a, b)
	savedB, err := f.db.SaveMangaTrack(ctx, f.alice, b, model.Track{
		Tracker: model.TrackerAniList, RemoteID: 1001, Title: "Work", LastChapterRead: 5,
	})
	if err != nil || savedB.ID <= 0 || savedB.MangaID != b || savedB.RemoteID != 1001 || savedB.LastChapterRead != 5 {
		t.Fatalf("work member SaveMangaTrack = %+v, %v", savedB, err)
	}
	tracks, err := f.db.Tracks(ctx, f.alice, a, b)
	if err != nil || len(tracks) != 2 || tracks[0].RemoteID != 1001 || tracks[1].RemoteID != 1001 {
		t.Fatalf("work member tracks = %+v, %v", tracks, err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, work.ID, work.Revision); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("UndoWorkLink after SaveMangaTrack = %v, want ErrConflict", err)
	}

	// Conflicting work member save fails atomically with ErrConflict.
	if _, err := f.db.SaveMangaTrack(ctx, f.alice, a, model.Track{
		Tracker: model.TrackerAniList, RemoteID: 9999, Title: "Conflict",
	}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("conflicting SaveMangaTrack = %v, want ErrConflict", err)
	}

	// DeleteMangaTrack on standalone manga removes only that manga and returns ErrNotFound on repeat.
	if err := f.db.DeleteMangaTrack(ctx, f.alice, c, model.TrackerAniList, 1002); err != nil {
		t.Fatalf("standalone DeleteMangaTrack = %v", err)
	}
	if err := f.db.DeleteMangaTrack(ctx, f.alice, c, model.TrackerAniList, 1002); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("repeat standalone DeleteMangaTrack = %v, want ErrNotFound", err)
	}

	// DeleteMangaTrack on work member removes all members' matching bindings and invalidates UndoWorkLink.
	work2 := createTestWork(t, f.db, f.alice, c, c, addWorkManga(t, f.db, source, "/manga-track/d"))
	if _, err := f.db.SaveMangaTrack(ctx, f.alice, c, model.Track{
		Tracker: model.TrackerAniList, RemoteID: 1003, Title: "Work2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteMangaTrack(ctx, f.alice, c, model.TrackerAniList, 1003); err != nil {
		t.Fatalf("work member DeleteMangaTrack = %v", err)
	}
	if _, tracks, err := f.db.WorkTracks(ctx, f.alice, work2.ID); err != nil || len(tracks) != 0 {
		t.Fatalf("work2 tracks after DeleteMangaTrack = %+v, %v; want empty", tracks, err)
	}
	if err := f.db.DeleteMangaTrack(ctx, f.alice, c, model.TrackerAniList, 1003); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("repeat work DeleteMangaTrack = %v, want ErrNotFound", err)
	}
}
