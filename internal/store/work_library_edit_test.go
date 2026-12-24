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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestSaveWorkPreservesExternalCategories(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, ctx, alice, bob := f.db, t.Context(), f.alice, f.bob

	makeExtCat := func(uid model.UserID, name string) model.Category {
		t.Helper()
		cat, err := db.CreateCategory(ctx, uid, name)
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		cat, err = db.UpdateCategory(ctx, uid, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision})
		if err != nil {
			t.Fatal(err)
		}
		return cat
	}
	putExternal := func(uid model.UserID, mid model.MangaID, catID model.CategoryID) {
		t.Helper()
		if err := db.AddToLibrary(ctx, uid, mid); err != nil {
			t.Fatal(err)
		}
		if err := db.SetMangaCategories(ctx, uid, mid, []model.CategoryID{catID}); err != nil {
			t.Fatal(err)
		}
		if err := db.RemoveFromLibrary(ctx, uid, mid); err != nil {
			t.Fatal(err)
		}
	}
	rowCount := func(table string, uid model.UserID, mid model.MangaID, catID model.CategoryID) int {
		t.Helper()
		var n int
		if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = ? AND manga_id = ? AND category_id = ?`, uid, mid, catID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	extCat := makeExtCat(alice, "CustomExternal")
	bobCat := makeExtCat(bob, "BobExternal")

	// 1. Pure outside-library work [p1, p2]: p1 has extCat in category_external_manga; Bob also has bobCat on p1.
	p1 := addWorkManga(t, db, f.source, "/ext-detach/pure-1")
	p2 := addWorkManga(t, db, f.source, "/ext-detach/pure-2")
	putExternal(alice, p1, extCat.ID)
	putExternal(bob, p1, bobCat.ID)

	wPure := createTestWork(t, db, alice, p2, p1, p2)
	if _, _, err := db.SaveWork(ctx, alice, wPure.ID, wPure.Revision, p2, []model.MangaID{p2}); err != nil {
		t.Fatal(err)
	}
	if n := rowCount("category_external_manga", alice, p2, extCat.ID); n != 1 {
		t.Fatalf("pure outside-library keeper external category count = %d, want 1", n)
	}
	if n := rowCount("category_external_manga", alice, p1, extCat.ID); n != 1 {
		t.Fatalf("detached p1 external category count = %d, want 1", n)
	}
	var pureInLib int
	if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM library_entry WHERE user_id = ? AND manga_id IN (?, ?)`, alice, p1, p2).Scan(&pureInLib); err != nil || pureInLib != 0 {
		t.Fatalf("pure outside-library work added to library_entry: count=%d, err=%v", pureInLib, err)
	}
	// Multi-user isolation: Bob's row on p1 untouched and p2 has no row for Bob.
	if n := rowCount("category_external_manga", bob, p1, bobCat.ID); n != 1 {
		t.Fatalf("bob external category on p1 = %d, want 1", n)
	}
	if n := rowCount("category_external_manga", bob, p2, bobCat.ID); n != 0 {
		t.Fatalf("bob unexpectedly got external category on p2 = %d", n)
	}

	// 2. Mixed in-library work [m1, m2]: m1 is in library, m2 is outside library with extCat.
	// Detaching m2 must route extCat into category_manga on m1 (never category_external_manga),
	// and subsequent EditWorkLibrary must be able to remove it cleanly.
	m1 := f.manga
	m2 := addWorkManga(t, db, f.source, "/ext-detach/mixed-2")
	putExternal(alice, m2, extCat.ID)

	wMixed := createTestWork(t, db, alice, m1, m1, m2)
	wMixed, _, err := db.SaveWork(ctx, alice, wMixed.ID, wMixed.Revision, m1, []model.MangaID{m1})
	if err != nil {
		t.Fatal(err)
	}
	if n := rowCount("category_manga", alice, m1, extCat.ID); n != 1 {
		t.Fatalf("in-library keeper category_manga count = %d, want 1", n)
	}
	if n := rowCount("category_external_manga", alice, m1, extCat.ID); n != 0 {
		t.Fatalf("in-library keeper category_external_manga count = %d, want 0", n)
	}
	cards, err := db.LibraryWorks(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, card := range cards {
		if card.PrimaryMangaID == m1 {
			found = true
			if !slices.Contains(card.Categories, extCat.ID) {
				t.Fatalf("card %d missing extCat %d in %v", m1, extCat.ID, card.Categories)
			}
		}
	}
	if !found {
		t.Fatalf("card for m1 (%d) not found in %+v", m1, cards)
	}
	if _, err := db.EditWorkLibrary(ctx, alice, WorkLibraryEdit{
		Action:  "change",
		Targets: []WorkLibraryTarget{{MangaID: m1, WorkID: wMixed.ID, Revision: wMixed.Revision}},
		Remove:  []model.CategoryID{extCat.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if n := rowCount("category_manga", alice, m1, extCat.ID); n != 0 {
		t.Fatalf("category_manga still has extCat after EditWorkLibrary remove: %d", n)
	}
	if n := rowCount("category_external_manga", alice, m1, extCat.ID); n != 0 {
		t.Fatalf("category_external_manga still has extCat after EditWorkLibrary remove: %d", n)
	}

	// 3. Replacing an outside-library member with an already-in-library member:
	// before=[r1, r2] (both outside library, r1 has extCat) -> after=[r2, r3] (r3 in library).
	// Keeper is r3 (already in library), so extCat must land in category_manga, not category_external_manga.
	r1 := addWorkManga(t, db, f.source, "/ext-detach/replace-1")
	r2 := addWorkManga(t, db, f.source, "/ext-detach/replace-2")
	r3 := addWorkManga(t, db, f.source, "/ext-detach/replace-3")
	putExternal(alice, r1, extCat.ID)
	if err := db.AddToLibrary(ctx, alice, r3); err != nil {
		t.Fatal(err)
	}
	wReplace := createTestWork(t, db, alice, r2, r1, r2)
	if _, _, err := db.SaveWork(ctx, alice, wReplace.ID, wReplace.Revision, r2, []model.MangaID{r2, r3}); err != nil {
		t.Fatal(err)
	}
	if n := rowCount("category_manga", alice, r3, extCat.ID); n != 1 {
		t.Fatalf("in-library replacement keeper r3 category_manga count = %d, want 1", n)
	}
	if n := rowCount("category_external_manga", alice, r3, extCat.ID); n != 0 {
		t.Fatalf("in-library replacement keeper r3 category_external_manga count = %d, want 0", n)
	}

	// 4. Transaction atomicity: failure after preserveWorkLibrary rolls back external category copy.
	rb1 := addWorkManga(t, db, f.source, "/ext-detach/rb-1")
	rb2 := addWorkManga(t, db, f.source, "/ext-detach/rb-2")
	putExternal(alice, rb1, extCat.ID)
	wRB := createTestWork(t, db, alice, rb2, rb1, rb2)
	if _, err := db.w.ExecContext(ctx, `CREATE TEMP TRIGGER fail_save_work_ext_cat_rollback
		BEFORE DELETE ON user_meta WHEN OLD.key LIKE 'sukimi.work.link.%'
		BEGIN SELECT RAISE(ABORT, 'injected rollback'); END`); err != nil {
		t.Fatal(err)
	}
	defer db.w.ExecContext(ctx, `DROP TRIGGER IF EXISTS temp.fail_save_work_ext_cat_rollback`)
	if _, _, err := db.SaveWork(ctx, alice, wRB.ID, wRB.Revision, rb2, []model.MangaID{rb2}); err == nil {
		t.Fatal("expected SaveWork to fail due to injected trigger")
	}
	if n := rowCount("category_external_manga", alice, rb2, extCat.ID); n != 0 {
		t.Fatalf("external category leaked on rb2 after rollback: %d", n)
	}
}
