package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestWorkKeepsLibraryOnDetach(t *testing.T) {
	f := newFixture(t)
	db, ctx, u := f.db, t.Context(), f.alice
	a, b := f.manga, addWorkManga(t, db, f.source, "/b")
	c, err := db.CreateCategory(ctx, u, "Later")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMangaCategories(ctx, u, a, []model.CategoryID{c.ID}); err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, db, u, a, a, b)
	before, err := db.LibraryWorks(ctx, u)
	if err != nil || len(before) != 1 {
		t.Fatal(before, err)
	}
	w, _, err = db.SaveWork(ctx, u, w.ID, w.Revision, b, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := db.Library(ctx, u); err != nil || len(entries) != 1 || entries[0].MangaID != a {
		t.Fatal(entries, err)
	}
	_, _, err = db.SaveWork(ctx, u, w.ID, w.Revision, b, []model.MangaID{b})
	if err != nil {
		t.Fatal(err)
	}
	cards, err := db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 2 {
		t.Fatalf("detaching sole favorite lost work or detached card: %+v %v", cards, err)
	}
	// The detached manga keeps its time; the keeper joins the library now.
	for _, card := range cards {
		kept := card.PrimaryMangaID == a && card.AddedAt.Equal(before[0].AddedAt) ||
			card.PrimaryMangaID == b && !card.AddedAt.Before(before[0].AddedAt)
		if !kept || !slices.Equal(card.Categories, []model.CategoryID{c.ID}) {
			t.Fatalf("lost time or categories: %+v", card)
		}
	}
}

func TestConcurrentWorkLibraryEdits(t *testing.T) {
	f := newFixture(t)
	ctx, u := t.Context(), f.alice
	b := addWorkManga(t, f.db, f.source, "/b")
	w := createTestWork(t, f.db, u, b, b, f.manga)
	type result struct {
		id  model.CategoryID
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for i, db := range []*DB{f.db, openAt(t, f.db.path)} {
		cat, err := db.CreateCategory(ctx, u, []string{"One", "Two"}[i])
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			_, err := db.EditWorkLibrary(ctx, u, WorkLibraryEdit{Action: "set", Targets: []WorkLibraryTarget{{w.MangaIDs[i], w.ID, w.Revision}}, Categories: []model.CategoryID{cat.ID}})
			results <- result{cat.ID, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, model.ErrConflict) {
		t.Fatal(first, second)
	}
	cards, err := f.db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 1 || cards[0].Revision != 2 || !slices.Equal(cards[0].Categories, []model.CategoryID{first.id}) {
		t.Fatal(cards, err)
	}
}

func TestWorkLibraryMergeUndoAndSourceEdits(t *testing.T) {
	f := newFixture(t)
	db, ctx, u := f.db, t.Context(), f.alice
	a, b, c, d := f.manga, addWorkManga(t, db, f.source, "/b"), addWorkManga(t, db, f.source, "/c"), addWorkManga(t, db, f.source, "/d")
	if err := db.AddToLibrary(ctx, u, c); err != nil {
		t.Fatal(err)
	}
	x, err := db.CreateCategory(ctx, u, "X")
	if err != nil {
		t.Fatal(err)
	}
	y, err := db.CreateCategory(ctx, u, "Y")
	if err != nil {
		t.Fatal(err)
	}
	for mid, cat := range map[model.MangaID]model.CategoryID{a: x.ID, c: y.ID} {
		if err := db.SetMangaCategories(ctx, u, mid, []model.CategoryID{cat}); err != nil {
			t.Fatal(err)
		}
	}
	left, right := createTestWork(t, db, u, b, a, b), createTestWork(t, db, u, c, c, d)
	before, err := db.Library(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := db.MergeWorks(ctx, u, left.ID, 1, right.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	cards, err := db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 1 || !slices.Equal(cards[0].Categories, []model.CategoryID{x.ID, y.ID}) {
		t.Fatal(cards, err)
	}
	if err := db.UndoWorkLink(ctx, u, merged.ID, merged.Revision); err != nil {
		t.Fatal(err)
	}
	after, err := db.Library(ctx, u)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(before, after, err)
	}
	merged, err = db.MergeWorks(ctx, u, left.ID, merged.Revision+1, right.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	targets := []WorkLibraryTarget{{b, merged.ID, merged.Revision}, {c, merged.ID, merged.Revision}}
	edit := WorkLibraryEdit{Targets: targets, Action: "change", Categories: []model.CategoryID{y.ID}, Remove: []model.CategoryID{x.ID}}
	changed, err := db.EditWorkLibrary(ctx, u, edit)
	if err != nil || !slices.Equal(changed, merged.MangaIDs) {
		t.Fatal(changed, err)
	}
	if err := db.UndoWorkLink(ctx, u, merged.ID, merged.Revision+1); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	if err := db.RemoveFromLibrary(ctx, u, a); err != nil {
		t.Fatal(err)
	}
	entries, err := db.Library(ctx, u)
	if err != nil || len(entries) != 1 || entries[0].MangaID != c || !slices.Equal(entries[0].Categories, []model.CategoryID{y.ID}) {
		t.Fatal(entries, err)
	}
	targets[0].Revision++
	if _, err := db.EditWorkLibrary(ctx, u, WorkLibraryEdit{Targets: targets[:1], Action: "remove"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.SaveWork(ctx, u, merged.ID, merged.Revision+2, d, []model.MangaID{b, d}); err != nil {
		t.Fatal(err)
	}
	if cards, err := db.LibraryWorks(ctx, u); err != nil || len(cards) != 0 {
		t.Fatal(cards, err)
	}
	if entries, err := db.Library(ctx, f.bob); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}

func TestWorkDetachKeeperAddedAt(t *testing.T) {
	f := newFixture(t)
	db, ctx, u := f.db, t.Context(), f.alice
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.w.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	addedAt := func(id model.MangaID) int64 {
		t.Helper()
		var at int64
		if err := db.r.QueryRowContext(ctx, `SELECT added_at FROM library_entry WHERE user_id = ? AND manga_id = ?`, u, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}

	// A keeper outside the library joins it now, so its old chapters stay out of updates.
	a, b := f.manga, addWorkManga(t, db, f.source, "/detach/b")
	if _, err := db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "b/1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "b/1", Number: 1}, {URL: "b/2", Number: 2}}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE library_entry SET added_at = 100 WHERE user_id = ? AND manga_id = ?`, u, a)
	exec(`UPDATE chapter SET fetched_at = CASE url WHEN 'b/1' THEN 50 ELSE 500 END WHERE manga_id = ?`, b)
	w := createTestWork(t, db, u, b, a, b)
	start := time.Now().UnixMilli()
	if _, _, err := db.SaveWork(ctx, u, w.ID, w.Revision, b, []model.MangaID{b}); err != nil {
		t.Fatal(err)
	}
	if at := addedAt(b); at < start {
		t.Fatalf("new keeper entry added_at = %d, want the current time (>= %d)", at, start)
	}
	if updates, _, err := db.Updates(ctx, u, UpdateCursor{}, 10); err != nil || len(updates) != 0 {
		t.Fatalf("updates after detaching = %+v, %v; want none", updates, err)
	}

	// A keeper already in the library keeps its own time.
	c, d := addWorkManga(t, db, f.source, "/detach/c"), addWorkManga(t, db, f.source, "/detach/d")
	for _, id := range []model.MangaID{c, d} {
		if err := db.AddToLibrary(ctx, u, id); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE library_entry SET added_at = CASE manga_id WHEN ?2 THEN 300 ELSE 100 END WHERE user_id = ?1 AND manga_id IN (?2, ?3)`, u, c, d)
	w = createTestWork(t, db, u, c, c, d)
	if _, _, err := db.SaveWork(ctx, u, w.ID, w.Revision, c, []model.MangaID{c}); err != nil {
		t.Fatal(err)
	}
	if at := addedAt(c); at != 300 {
		t.Fatalf("existing keeper entry added_at = %d, want 300", at)
	}
}
