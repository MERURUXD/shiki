package client_test

import (
	"context"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

// TestLibraryBatches: bulk category changes are all or nothing, chapters
// of several manga come in one call, and many manga leave the library at
// once.
func TestLibraryBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if j := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	a, b := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
	one := must[api.Category](t)(c.CreateCategory(ctx, "一"))
	two := must[api.Category](t)(c.CreateCategory(ctx, "二"))
	catsOf := func(id int64) []int64 {
		t.Helper()
		return must[api.MangaDetail](t)(c.Manga(ctx, id)).Categories
	}
	base := catsOf(b) // the backup put b in a category already

	// A listing past the server's per-request bound comes in batches, in
	// the order asked and once per manga.
	many := []int64{b}
	for i := range 2*api.MaxChaptersOf + 1 {
		many = append(many, 1_000_000+int64(i))
	}
	many = append(many, a, b)
	want := append(must[[]api.Chapter](t)(c.ChaptersOf(ctx, b)), must[[]api.Chapter](t)(c.ChaptersOf(ctx, a))...)
	if got := must[[]api.Chapter](t)(c.ChaptersOf(ctx, many...)); len(got) != len(want) || got[0].ID != want[0].ID || got[len(got)-1].ID != want[len(want)-1].ID {
		t.Fatalf("chapters of %d manga: %d chapters, want %d", len(many), len(got), len(want))
	}

	if err := c.ChangeCategories(ctx, api.ChangeCategories{MangaIDs: []int64{a, b}, Add: []int64{one.ID, two.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := c.ChangeCategories(ctx, api.ChangeCategories{MangaIDs: []int64{a}, Remove: []int64{one.ID}}); err != nil {
		t.Fatal(err)
	}
	if got := catsOf(a); !slices.Equal(got, []int64{two.ID}) {
		t.Fatalf("a's categories = %v", got)
	}
	if got := catsOf(b); !slices.Equal(got, append(slices.Clone(base), one.ID, two.ID)) {
		t.Fatalf("b's categories = %v, had %v", got, base)
	}
	for name, ch := range map[string]api.ChangeCategories{
		"manga not in the library":  {MangaIDs: []int64{a, 999_999}, Add: []int64{one.ID}},
		"unknown category":          {MangaIDs: []int64{a}, Add: []int64{one.ID, 999_999}},
		"unknown category to leave": {MangaIDs: []int64{a}, Remove: []int64{two.ID, 999_999}},
	} {
		if err := c.ChangeCategories(ctx, ch); !client.IsCode(err, api.CodeNotFound) {
			t.Fatalf("%s: %v", name, err)
		}
		if got := catsOf(a); !slices.Equal(got, []int64{two.ID}) {
			t.Fatalf("%s changed a's categories: %v", name, got)
		}
	}
	// Leaving a category the manga is not in is fine.
	if err := c.ChangeCategories(ctx, api.ChangeCategories{MangaIDs: []int64{a}, Remove: []int64{one.ID}}); err != nil {
		t.Fatal(err)
	}

	chs := must[[]api.Chapter](t)(c.ChaptersOf(ctx, b, a, 999_999, b))
	if len(chs) != 6 || chs[0].MangaID != b || chs[3].MangaID != a {
		t.Fatalf("chapters = %+v", chs)
	}
	read := 0
	for _, ch := range chs {
		if ch.State.Read {
			read++
		}
	}
	if read != 2 {
		t.Fatalf("%d read chapters, want the backup's 2", read)
	}

	if err := c.RemoveManyFromLibrary(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	if lib := must[api.Library](t)(c.Library(ctx)); len(lib.Entries) != 0 {
		t.Fatalf("library = %+v", lib.Entries)
	}
	// Reading state stays.
	if chs := must[[]api.Chapter](t)(c.ChaptersOf(ctx, a)); !chs[len(chs)-1].State.Read && !chs[0].State.Read {
		t.Fatal("reading state lost with the library entry")
	}
}

// TestEmptySelectionsDoNothing: every batch takes an empty selection as a
// no-op, without the change event that would make clients reload all.
func TestEmptySelectionsDoNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if j := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	cat := must[api.Category](t)(c.CreateCategory(ctx, "一"))
	a := must[api.Library](t)(c.Library(ctx)).Entries[0].Manga.ID
	events, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for name, err := range map[string]error{
		"remove":     c.RemoveManyFromLibrary(ctx),
		"categories": c.ChangeCategories(ctx, api.ChangeCategories{Add: []int64{cat.ID}}),
		"patch":      second(c.PatchChapters(ctx, api.PatchChapters{Read: new(bool)})),
		"cancel":     c.CancelDownloads(ctx),
		"set meta":   c.SetMeta(ctx),
		"del meta":   c.DeleteMeta(ctx),
	} {
		if err != nil {
			t.Errorf("%s nothing: %v", name, err)
		}
	}
	if n, err := c.EnqueueDownloads(ctx); err != nil || n != 0 {
		t.Errorf("queue nothing: %d, %v", n, err)
	}
	if chs, err := c.ChaptersOf(ctx); err != nil || len(chs) != 0 {
		t.Errorf("chapters of nothing: %v, %v", chs, err)
	}
	if n, err := c.RecordReading(ctx); err != nil || n != 0 {
		t.Errorf("record no reading: %d, %v", n, err)
	}
	if n, err := c.DeleteHistory(ctx, api.HistoryDelete{ChapterIDs: []int64{}}); err != nil || n != 0 {
		t.Errorf("delete no history: %d, %v", n, err)
	}
	// An empty selection does not excuse an invalid change.
	if _, err := c.PatchChapters(ctx, api.PatchChapters{LastPage: new(-1)}); !client.IsCode(err, api.CodeInvalid) {
		t.Errorf("negative page for no chapters: %v", err)
	}

	if err := c.RemoveFromLibrary(ctx, a); err != nil {
		t.Fatal(err)
	}
	if ev := <-events; ev.Changed == nil || !slices.Equal(ev.Changed.MangaIDs, []int64{a}) {
		t.Fatalf("first event = %+v, want the removal of %d", ev, a)
	}
}
