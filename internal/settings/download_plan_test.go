package settings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

type downloadFixture struct {
	*Service
	uid  model.UserID
	a, b model.MangaID
	x, y []model.ChapterID
}

func downloadPair(t *testing.T, names ...string) downloadFixture {
	t.Helper()
	ctx := context.Background()
	db := openDB(t)
	s, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	user, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	add := func(key string, names []string) (model.MangaID, []model.ChapterID) {
		src, err := db.UpsertSource(ctx, model.Source{Key: key, Kind: model.SourcePlugin, Name: key, Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/book", Title: "灯塔之歌"}})
		if err != nil {
			t.Fatal(err)
		}
		var chapters []model.ChapterInfo
		for i, name := range names {
			chapters = append(chapters, model.ChapterInfo{URL: fmt.Sprintf("/%d", i), Number: float64(i + 1), Name: name, SourceOrder: len(names) - 1 - i})
		}
		r, err := db.SyncChapters(ctx, ms[0].ID, chapters)
		if err != nil {
			t.Fatal(err)
		}
		return ms[0].ID, r.IDs
	}
	a, x := add("alpha", []string{"第1话", "第2话", "第3话"})
	b, y := add("beta", names)
	if err := db.AddToLibrary(ctx, user.ID, a); err != nil {
		t.Fatal(err)
	}
	return downloadFixture{s, user.ID, a, b, x, y}
}

func (f downloadFixture) link(t *testing.T) store.Work {
	t.Helper()
	w, _, err := f.db.SaveWork(context.Background(), f.uid, 0, 0, f.a, []model.MangaID{f.a, f.b})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (f downloadFixture) configure(t *testing.T, edit func(*User)) {
	t.Helper()
	if _, err := f.UpdateUser(context.Background(), f.uid, edit); err != nil {
		t.Fatal(err)
	}
}

func TestPlanAheadPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := downloadPair(t, "第1话", "第2话", "第3话")
	x, y := f.x, f.y
	check := func(anchor, id model.ChapterID, alts ...model.ChapterID) {
		t.Helper()
		got, err := f.PlanAhead(ctx, f.uid, anchor, []model.ChapterID{id})
		if err != nil || len(got) != 1 || got[0].Chapter != id || !slices.Equal(got[0].Alternatives, alts) {
			t.Fatalf("ahead = %+v, %v", got, err)
		}
	}
	reject := func(ids ...model.ChapterID) {
		t.Helper()
		if got, err := f.PlanAhead(ctx, f.uid, x[0], ids); !errors.Is(err, model.ErrInvalid) || len(got) != 0 {
			t.Fatalf("accepted %v: %+v, %v", ids, got, err)
		}
	}
	check(y[0], y[1])
	reject(y[1])
	f.link(t)
	check(x[0], y[1], x[1])
	reject(y[0])
	reject(x[1], y[1])
	reject(x[2], y[1])
	reject(x[1], 99999)
}

func TestPlanDownloadConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := downloadPair(t, "第1话", "第2话上", "第2话下", "第3话")
	f.link(t)
	f.configure(t, func(u *User) { u.AutoDownload = true; u.AutoDownloadSkipUnread = false })
	if got, err := f.PlanAhead(ctx, f.uid, f.x[0], f.x[2:]); !errors.Is(err, model.ErrInvalid) || len(got) != 0 {
		t.Fatalf("crossed conflict: %v %v", got, err)
	}
	if got, err := f.PlanNewDownloads(ctx, f.a, store.SyncResult{New: f.x[1:2]}); err != nil || len(got) != 0 {
		t.Fatalf("selected conflict: %v %v", got, err)
	}
}

func TestPlanNewDownloadsWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := downloadPair(t, "第1话", "第2话", "第3话")
	f.link(t)
	f.configure(t, func(u *User) { u.AutoDownload = true; u.AutoDownloadLimit = 1 })
	res := store.SyncResult{New: f.y[1:], LatestBefore: 3}
	check := func(want, other model.ChapterID) []store.DownloadChoice {
		t.Helper()
		got, err := f.PlanNewDownloads(ctx, f.b, res)
		if err != nil {
			t.Fatal(err)
		}
		if want == 0 && len(got) == 0 {
			return nil
		}
		if len(got) != 1 || got[0].Chapter != want || !slices.Equal(got[0].Alternatives, []model.ChapterID{other}) {
			t.Fatalf("got %+v, want %d with %d", got, want, other)
		}
		return got
	}
	check(0, 0)
	read := true
	if err := f.db.PatchChapterStates(ctx, f.uid, f.x[:1], store.StatePatch{Read: &read}); err != nil {
		t.Fatal(err)
	}
	first := check(f.x[1], f.y[1])
	if err := f.db.PatchChapterStates(ctx, f.uid, f.y[:1], store.StatePatch{ReadAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	second := check(f.y[1], f.x[1])
	for i, choices := range [][]store.DownloadChoice{first, second} {
		if n, err := f.db.EnqueueAutomatic(ctx, choices); err != nil || n != 1-i {
			t.Fatalf("enqueue %d: %d %v", i, n, err)
		}
	}
	f.configure(t, func(u *User) { u.AutoDownloadIgnoreReuploads = true })
	check(f.y[2], f.x[2])
}

func TestDownloadScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := downloadPair(t, "第1话", "第2话", "第3话")
	w := f.link(t)
	f.configure(t, func(u *User) { u.AutoDownload = true; u.AutoDownloadSkipUnread = false; u.AutoDownloadShelfID = 9999 })
	check := func(want int) {
		t.Helper()
		got, err := f.PlanNewDownloads(ctx, f.b, store.SyncResult{New: f.y[2:]})
		if err != nil || len(got) != want {
			t.Fatalf("got %+v %v, want %d", got, err, want)
		}
	}
	check(0)
	for _, field := range []string{"downloaded", "estimatedMinutes", "unread"} {
		shelf, err := f.db.SaveShelf(ctx, f.uid, store.Shelf{Name: field, Match: "all", Rules: []store.ShelfRule{{Field: field, Op: "gte", Number: 0}}})
		if err != nil {
			t.Fatal(err)
		}
		f.configure(t, func(u *User) { u.AutoDownloadShelfID = shelf.ID })
		if field == "unread" {
			check(1)
		} else {
			check(0)
		}
	}
	f.configure(t, func(u *User) { u.AutoDownloadShelfID = 0; u.AutoDownloadFavorites = true })
	check(0)
	cat, err := f.db.CreateCategory(ctx, f.uid, "private")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.uid, f.a, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	set := func(mode model.Inclusion) {
		if _, err := f.db.UpdateCategory(ctx, f.uid, cat.ID, store.CategoryPatch{InDownload: &mode}); err != nil {
			t.Fatal(err)
		}
	}
	set(model.InclusionInclude)
	check(1)
	set(model.InclusionUnset)
	if _, err := f.db.SetWorkMarks(ctx, f.uid, []store.WorkMarkEdit{{MangaID: f.a, WorkID: w.ID, Feature: "favorite", Value: "1"}}); err != nil {
		t.Fatal(err)
	}
	check(1)
	set(model.InclusionExclude)
	check(0)
	if got, err := f.PlanAhead(ctx, f.uid, f.y[0], f.y[1:]); err != nil || len(got) != 0 {
		t.Fatalf("excluded: %v %v", got, err)
	}
}

func TestDownloadAlternativesAcrossFollowers(t *testing.T) {
	t.Parallel()
	f := downloadPair(t, "第1话", "第2话", "第3话")
	ctx := context.Background()
	other, err := f.db.CreateUser(ctx, "grouped", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, other.ID, f.b); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{f.uid, other.ID} {
		f.uid = uid
		f.configure(t, func(u *User) { u.AutoDownload = true; u.AutoDownloadSkipUnread = false })
	}
	f.link(t)
	got, err := f.PlanNewDownloads(ctx, f.a, store.SyncResult{New: f.x[2:]})
	if err != nil || len(got) != 1 || got[0].Chapter != f.x[2] || !slices.Equal(got[0].Alternatives, f.y[2:]) {
		t.Fatalf("shared choice = %+v, %v", got, err)
	}
}
