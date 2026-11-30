package settings

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestServerSettingsStoreOnlyWhatDiffers(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	s, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Server() != DefaultServer() {
		t.Fatalf("fresh settings = %+v", s.Server())
	}
	var applied []Server
	s.OnServerChange(func(c Server) { applied = append(applied, c) })

	got, err := s.UpdateServer(ctx, func(c *Server) { c.DownloadsAtOnce = 5; c.BackupKeep = 7 })
	if err != nil || got.DownloadsAtOnce != 5 {
		t.Fatalf("update = %+v, %v", got, err)
	}
	stored, _ := db.ServerSettings(ctx)
	if len(stored) != 1 || stored["downloadsAtOnce"] != "5" {
		t.Fatalf("stored = %v", stored) // backupKeep 7 is the default
	}
	if len(applied) != 1 || applied[0] != got {
		t.Fatalf("applied = %+v", applied)
	}

	// All or nothing: one bad value refuses the whole change.
	if _, err := s.UpdateServer(ctx, func(c *Server) { c.BackupKeep = 3; c.ImageCacheMiB = 1 }); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("tiny image cache: %v", err)
	}
	if s.Server() != got || len(applied) != 1 {
		t.Fatalf("after a refused change: %+v, applied %d", s.Server(), len(applied))
	}
	// Setting a value back to its default removes it.
	if _, err := s.UpdateServer(ctx, func(c *Server) { c.DownloadsAtOnce = 3 }); err != nil {
		t.Fatal(err)
	}
	if stored, _ := db.ServerSettings(ctx); len(stored) != 0 {
		t.Fatalf("stored = %v", stored)
	}
}

func TestStoredSettingsThatNoLongerFitAreIgnored(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	err := db.ReplaceServerSettings(ctx, map[string]string{
		"backupKeep":      "12",
		"downloadsAtOnce": "500",    // out of range
		"imageCacheMiB":   `"big"`,  // wrong type
		"flareSolverr":    `"http"`, // no such setting
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultServer()
	want.BackupKeep = 12
	if s.Server() != want {
		t.Fatalf("loaded %+v, want %+v", s.Server(), want)
	}
}

func TestUserSettingsArePerUser(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	s, _ := Open(ctx, db, nil)
	alice, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	bob, _ := db.CreateUser(ctx, "bob", model.RoleUser, "")

	got, err := s.UpdateUser(ctx, alice.ID, func(u *User) {
		u.UpdateSkipUnread = false
		u.UpdateDefaultCategory = model.InclusionExclude
	})
	if err != nil || got.UpdateSkipUnread || got.UpdateDefaultCategory != model.InclusionExclude {
		t.Fatalf("update = %+v, %v", got, err)
	}
	if u, _ := s.User(ctx, alice.ID); u != got {
		t.Fatalf("read back %+v", u)
	}
	if u, _ := s.User(ctx, bob.ID); u != DefaultUser() {
		t.Fatalf("bob's settings changed: %+v", u)
	}
	if _, err := s.UpdateUser(ctx, alice.ID, func(u *User) { u.UpdateDefaultCategory = "sometimes" }); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad inclusion: %v", err)
	}
	for _, change := range []func(*User){func(u *User) { u.UpdateSkipUnread = false }, func(*User) {}} {
		if _, err := s.UpdateUser(ctx, 999, change); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("unknown user: %v", err)
		}
	}

	if err := db.DeleteUser(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if stored, _ := db.UserSettings(ctx, alice.ID); len(stored) != 0 {
		t.Fatalf("settings outlived their user: %v", stored)
	}
}

func TestUpdateTargets(t *testing.T) {
	const (
		reading model.CategoryID = 1
		done    model.CategoryID = 2
		later   model.CategoryID = 3
	)
	item := func(id model.MangaID, chapters, unread int, status model.MangaStatus, cats ...model.CategoryID) store.LibraryItem {
		it := store.LibraryItem{ChapterCount: chapters, UnreadCount: unread}
		it.MangaID, it.Categories = id, cats
		it.Manga.ID, it.Manga.Status = id, status
		return it
	}
	items := []store.LibraryItem{
		item(1, 10, 0, model.StatusOngoing, reading),       // caught up
		item(2, 10, 3, model.StatusOngoing, reading),       // unread chapters
		item(3, 10, 10, model.StatusOngoing, later),        // not started
		item(4, 10, 0, model.StatusCompleted, done),        // completed
		item(5, 0, 0, model.StatusOngoing),                 // never fetched, no category
		item(6, 10, 0, model.StatusOngoing, reading, done), // in two categories
	}
	all := User{UpdateDefaultCategory: model.InclusionUnset}
	cats := func(modes ...model.Inclusion) []model.Category {
		var out []model.Category
		for i, m := range modes {
			out = append(out, model.Category{ID: model.CategoryID(i + 1), InUpdate: m})
		}
		return out
	}
	unset := cats("unset", "unset", "unset")
	cat := func(id model.CategoryID) *model.CategoryID { return &id }
	tests := []struct {
		name     string
		user     User
		cats     []model.Category
		category *model.CategoryID
		want     []model.MangaID
		skipped  int
	}{
		{"everything", all, unset, nil, []model.MangaID{1, 2, 3, 4, 5, 6}, 0},
		{"Mihon's skip rules", DefaultUser(), unset, nil, []model.MangaID{1, 5, 6}, 3},
		{"included category only", all, cats("include", "unset", "unset"), nil, []model.MangaID{1, 2, 6}, 0},
		{"excluded category wins", all, cats("include", "exclude", "unset"), nil, []model.MangaID{1, 2}, 0},
		{"default category excluded", User{UpdateDefaultCategory: model.InclusionExclude}, unset, nil, []model.MangaID{1, 2, 3, 4, 6}, 0},
		{"default category included", User{UpdateDefaultCategory: model.InclusionInclude}, unset, nil, []model.MangaID{5}, 0},
		{"one category ignores inclusion", DefaultUser(), cats("exclude", "exclude", "exclude"), cat(reading), []model.MangaID{1, 6}, 1},
		{"no category", all, unset, cat(0), []model.MangaID{5}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, skipped := tt.user.UpdateTargets(items, tt.cats, tt.category)
			if !slices.Equal(got, tt.want) || skipped != tt.skipped {
				t.Fatalf("got %v skipped %d, want %v skipped %d", got, skipped, tt.want, tt.skipped)
			}
		})
	}
}

func TestScheduledUpdateTargetsJoinEveryLibrary(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	s, _ := Open(ctx, db, nil)
	local, _ := db.EnsureLocalUser(ctx)
	alice, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	src, _ := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/a", Title: "A"}, {URL: "/b", Title: "B"}, {URL: "/c", Title: "C"}})
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := ms[0].ID, ms[1].ID, ms[2].ID
	for _, e := range []struct {
		uid   model.UserID
		manga model.MangaID
	}{{local.ID, a}, {local.ID, b}, {alice.ID, b}, {alice.ID, c}} {
		if err := db.AddToLibrary(ctx, e.uid, e.manga); err != nil {
			t.Fatal(err)
		}
	}
	// Alice keeps C out of her updates; nobody else follows it.
	later, _ := db.CreateCategory(ctx, alice.ID, "Later")
	db.SetMangaCategories(ctx, alice.ID, c, []model.CategoryID{later.ID})
	ex := model.InclusionExclude
	if _, err := db.UpdateCategory(ctx, alice.ID, later.ID, store.CategoryPatch{InUpdate: &ex}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ScheduledUpdateTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []model.MangaID{a, b}) {
		t.Fatalf("targets = %v, want %v", got, []model.MangaID{a, b})
	}
	if _, _, err := s.LibraryUpdateTargets(ctx, alice.ID, &[]model.CategoryID{9999}[0]); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown category: %v", err)
	}
}

func TestLibraryUpdateIntervalHasAFloor(t *testing.T) {
	for hours, ok := range map[int]bool{0: true, 1: false, MinLibraryUpdateInterval - 1: false, MinLibraryUpdateInterval: true, 24 * 365: true, 24*365 + 1: false} {
		c := DefaultServer()
		c.LibraryUpdateIntervalHours = hours
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("%d hours: %v", hours, err)
		}
	}
}
