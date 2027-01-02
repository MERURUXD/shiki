package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

type fixture struct {
	db       *DB
	alice    model.UserID
	bob      model.UserID
	manga    model.MangaID
	source   model.SourceID
	chapters []model.ChapterID
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	db := openTest(t)
	f := fixture{db: db}
	for _, p := range []struct {
		name string
		id   *model.UserID
	}{{"alice", &f.alice}, {"bob", &f.bob}} {
		u, err := db.CreateUser(ctx, p.name, model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		*p.id = u.ID
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/comic/fiction", Title: "Fiction"}})
	if err != nil {
		t.Fatal(err)
	}
	f.manga, f.source = ms[0].ID, src
	sync, err := db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1},
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.chapters = sync.IDs
	for _, u := range []model.UserID{f.alice, f.bob} {
		if err := db.AddToLibrary(ctx, u, f.manga); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func ptr[T any](v T) *T { return &v }

func TestCategoriesAreIsolated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	fav, err := f.db.CreateCategory(ctx, f.alice, "Fav")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{fav.ID}); err != nil {
		t.Fatal(err)
	}

	if cats, _ := f.db.Categories(ctx, f.bob); len(cats) != 3 || slices.ContainsFunc(cats, func(c model.Category) bool { return c.Preset == "" || c.ID == fav.ID }) {
		t.Fatalf("bob sees categories %v", cats)
	}
	lib, err := f.db.Library(ctx, f.bob)
	if err != nil {
		t.Fatal(err)
	}
	if len(lib) != 1 || len(lib[0].Categories) != 0 {
		t.Fatalf("bob's library = %+v, want the manga in the default category", lib)
	}
	if _, err := f.db.CreateCategory(ctx, f.bob, "Fav"); err != nil {
		t.Fatalf("bob cannot reuse a name alice uses: %v", err)
	}

	// Bob's own link must survive his refused change, which replaces the
	// manga's categories only if every one is his.
	mine, err := f.db.CreateCategory(ctx, f.bob, "我的")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.bob, f.manga, []model.CategoryID{mine.ID}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.bob, f.manga, []model.CategoryID{fav.ID}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("bob linking alice's category = %v, want ErrNotFound", err)
	}
	if lib, _ := f.db.Library(ctx, f.bob); len(lib) != 1 || !slices.Equal(lib[0].Categories, []model.CategoryID{mine.ID}) {
		t.Fatalf("bob's library after the refused change = %+v", lib)
	}
	if err := f.db.DeleteCategory(ctx, f.bob, fav.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("bob deleting alice's category = %v, want ErrNotFound", err)
	}
	lib, _ = f.db.Library(ctx, f.alice)
	if len(lib) != 1 || len(lib[0].Categories) != 1 || lib[0].Categories[0] != fav.ID {
		t.Fatalf("alice's library changed: %+v", lib)
	}
}

func TestChapterStatesAreIsolated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c1 := f.chapters[0]
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(true), LastPage: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.db.ChapterStates(ctx, f.bob, f.manga); len(got) != 0 {
		t.Fatalf("bob sees states %v", got)
	}
	if err := f.db.PatchChapterStates(ctx, f.bob, []model.ChapterID{c1}, StatePatch{Bookmarked: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	a, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if s := a[c1]; !s.Read || s.LastPage != 5 || s.Bookmarked {
		t.Fatalf("alice's state = %+v", s)
	}
	b, _ := f.db.ChapterStates(ctx, f.bob, f.manga)
	if s := b[c1]; s.Read || s.LastPage != 0 || !s.Bookmarked {
		t.Fatalf("bob's state = %+v", s)
	}
}

func TestMetaIsIsolated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	key := model.MetaKey{Scope: model.MetaManga, TargetID: int64(f.manga), Key: "sukimi.reader.mode"}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "webtoon"}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.bob, map[model.MetaKey]string{key: "single"}); err != nil {
		t.Fatal(err)
	}
	for u, want := range map[model.UserID]string{f.alice: "webtoon", f.bob: "single"} {
		got, err := f.db.ListMeta(ctx, u, MetaFilter{Scope: model.MetaManga, Prefix: "sukimi.reader."})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[key] != want {
			t.Fatalf("user %d meta = %v, want %s", u, got, want)
		}
	}
}

func TestDeleteUserKeepsSharedDataAndOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.bob, f.chapters, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	cat, err := f.db.CreateCategory(ctx, f.alice, "Fav")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{{Scope: model.MetaGlobal, Key: "k"}: "v"}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.DeleteUser(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	// Every table with a user_id column, including ones added later, must
	// be empty for the deleted user.
	rows, err := f.db.r.QueryContext(ctx, `SELECT m.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND p.name = 'user_id'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if len(tables) < 5 {
		t.Fatalf("found only %d per-user tables: %v", len(tables), tables)
	}
	for _, table := range tables {
		var n int
		if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = ?`, f.alice).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s keeps %d rows of the deleted user", table, n)
		}
	}
	if _, err := f.db.Manga(ctx, f.manga); err != nil {
		t.Fatalf("shared manga lost: %v", err)
	}
	if got, _ := f.db.ChapterStates(ctx, f.bob, f.manga); len(got) != 2 {
		t.Fatalf("bob's states = %v, want 2", got)
	}
}

func TestReAddingToLibraryKeepsProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{LastPage: ptr(7)}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	got, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if got[f.chapters[0]].LastPage != 7 {
		t.Fatalf("progress lost: %+v", got)
	}
}

// TestDeletedUserIDsAreNotReused: a new account never gets the id of a
// deleted one, which jobs, imports and event streams may still hold.
func TestDeletedUserIDsAreNotReused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	a, err := db.CreateUser(ctx, "a", model.RoleUser, "h")
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateUser(ctx, "b", model.RoleUser, "h")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteUser(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	c, err := db.CreateUser(ctx, "c", model.RoleUser, "h")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID <= b.ID {
		t.Fatalf("new user got id %d after deleting %d", c.ID, b.ID)
	}
	// Deleting a lower id leaves the numbering where it is.
	if _, err := db.DeleteUser(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	local, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if local.ID != c.ID+1 {
		t.Fatalf("local user id %d, want %d", local.ID, c.ID+1)
	}
}

func TestCategoriesExcludingSourceIsolatesMixedWorks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "synthetic.local", Kind: model.SourcePlugin, Name: "SyntheticLocal", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	localMangaList, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "/local/mixed", Title: "Synthetic Local Mixed"}})
	if err != nil {
		t.Fatal(err)
	}
	localM := localMangaList[0].ID
	if err := f.db.AddToLibrary(ctx, f.alice, localM); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, f.manga, []model.MangaID{f.manga, localM}); err != nil {
		t.Fatal(err)
	}

	catA, err := f.db.CreateCategory(ctx, f.alice, "CatA")
	if err != nil {
		t.Fatal(err)
	}
	catB, err := f.db.CreateCategory(ctx, f.alice, "CatB")
	if err != nil {
		t.Fatal(err)
	}
	// Put both members into catA initially (ExcludeSource=0).
	if _, err := f.db.SetMangaCategoriesWithMeta(ctx, f.alice, f.manga, []model.CategoryID{catA.ID}); err != nil {
		t.Fatal(err)
	}

	catsOf := func(mid model.MangaID) []model.CategoryID {
		t.Helper()
		lib, err := f.db.Library(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range lib {
			if item.MangaID == mid {
				return item.Categories
			}
		}
		t.Fatalf("manga %d missing from library", mid)
		return nil
	}

	// SetMangaCategoriesWithMetaExcludingSource on remote member updates remote only.
	if _, err := f.db.SetMangaCategoriesWithMetaExcludingSource(ctx, f.alice, f.manga, []model.CategoryID{catB.ID}, localSrc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(catsOf(f.manga), []model.CategoryID{catB.ID}) {
		t.Fatalf("remote categories = %v, want [%d]", catsOf(f.manga), catB.ID)
	}
	if !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("local categories changed on excluded SetMangaCategories: %v, want [%d]", catsOf(localM), catA.ID)
	}

	// Direct SetMangaCategoriesWithMetaExcludingSource on excluded local manga returns ErrNotFound.
	if _, err := f.db.SetMangaCategoriesWithMetaExcludingSource(ctx, f.alice, localM, []model.CategoryID{catB.ID}, localSrc); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("direct excluded SetMangaCategories err = %v, want ErrNotFound", err)
	}
	if !slices.Equal(catsOf(f.manga), []model.CategoryID{catB.ID}) || !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("failed excluded SetMangaCategories mutated state: remote=%v local=%v", catsOf(f.manga), catsOf(localM))
	}

	// ChangeMangaCategoriesWithMetaExcludingSource on remote member updates remote only.
	if _, err := f.db.ChangeMangaCategoriesWithMetaExcludingSource(ctx, f.alice, []model.MangaID{f.manga}, []model.CategoryID{catA.ID}, []model.CategoryID{catB.ID}, localSrc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(catsOf(f.manga), []model.CategoryID{catA.ID}) || !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("after excluded ChangeMangaCategories: remote=%v local=%v", catsOf(f.manga), catsOf(localM))
	}
	if _, err := f.db.ChangeMangaCategoriesWithMetaExcludingSource(ctx, f.alice, []model.MangaID{f.manga}, nil, []model.CategoryID{catA.ID}, localSrc); err != nil {
		t.Fatal(err)
	}
	if len(catsOf(f.manga)) != 0 || !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("excluded ChangeMangaCategories remove affected local member: remote=%v local=%v", catsOf(f.manga), catsOf(localM))
	}

	// Mixed list containing excluded local manga returns ErrNotFound without partial writes.
	if _, err := f.db.ChangeMangaCategoriesWithMetaExcludingSource(ctx, f.alice, []model.MangaID{f.manga, localM}, []model.CategoryID{catB.ID}, nil, localSrc); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("mixed excluded ChangeMangaCategories err = %v, want ErrNotFound", err)
	}
	if len(catsOf(f.manga)) != 0 || !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("rejected mixed ChangeMangaCategories mutated state: remote=%v local=%v", catsOf(f.manga), catsOf(localM))
	}

	// ExcludeSource=0 still fans out across all members of the mixed work.
	if _, err := f.db.ChangeMangaCategoriesWithMeta(ctx, f.alice, []model.MangaID{f.manga}, []model.CategoryID{catB.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(catsOf(f.manga), []model.CategoryID{catB.ID}) || !slices.Equal(catsOf(localM), []model.CategoryID{catA.ID, catB.ID}) {
		t.Fatalf("unexcluded ChangeMangaCategories did not fan out: remote=%v local=%v", catsOf(f.manga), catsOf(localM))
	}
}
