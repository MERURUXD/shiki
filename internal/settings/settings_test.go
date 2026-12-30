package settings

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	return storetest.Open(t)
}

func TestServerSettingsStoreOnlyWhatDiffers(t *testing.T) {
	t.Parallel()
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

func TestServerSettingsCallbackCanReplaceItself(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, openDB(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	replaced := make(chan struct{})
	var original, replacement []Server
	s.OnServerChange(func(c Server) {
		original = append(original, c)
		if len(original) > 1 {
			return
		}
		// Use a goroutine so a regression can release the callback and
		// finish the test even if registration is waiting for it to return.
		go func() {
			s.OnServerChange(func(c Server) { replacement = append(replacement, c) })
			close(replaced)
		}()
		select {
		case <-replaced:
		case <-time.After(2 * time.Second):
			t.Error("callback replacement blocked until the running callback returned")
		}
	})

	first, err := s.UpdateServer(ctx, func(c *Server) { c.BackupKeep = 9 })
	if err != nil {
		t.Fatal(err)
	}
	<-replaced
	second, err := s.UpdateServer(ctx, func(c *Server) { c.DownloadsAtOnce = 5 })
	if err != nil {
		t.Fatal(err)
	}
	if second.BackupKeep != 9 || second.DownloadsAtOnce != 5 {
		t.Fatalf("second update = %+v, want both changes", second)
	}
	if !slices.Equal(original, []Server{first}) || !slices.Equal(replacement, []Server{second}) {
		t.Fatalf("original applied %+v, replacement applied %+v", original, replacement)
	}
}

func TestServerSettingsUpdatesWaitForCallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, err := Open(ctx, openDB(t), nil)
		if err != nil {
			t.Fatal(err)
		}
		first := DefaultServer()
		first.BackupKeep = 9
		second := first
		second.DownloadsAtOnce = 5

		applying := make(chan struct{})
		release := make(chan struct{})
		applied := make(chan Server, 2)
		s.OnServerChange(func(c Server) {
			if c == first {
				close(applying)
				<-release
			}
			applied <- c
		})
		update := func(want Server, callbacks int, change func(*Server)) {
			if got, err := s.UpdateServer(ctx, change); err != nil || got != want {
				t.Errorf("update returned %+v, %v, want %+v", got, err, want)
			}
			if len(applied) < callbacks {
				t.Error("update returned before its callback completed")
			}
		}
		go update(first, 1, func(c *Server) { c.BackupKeep = 9 })
		synctest.Wait()
		select {
		case <-applying:
		default:
			t.Error("first callback did not start")
		}
		go update(second, 2, func(c *Server) { c.DownloadsAtOnce = 5 })
		synctest.Wait()
		if got := s.Server(); got != first || len(applied) != 0 {
			t.Errorf("during first callback: settings = %+v, completed callbacks = %d", got, len(applied))
		}
		close(release)
		synctest.Wait()
		close(applied)
		var got []Server
		for c := range applied {
			got = append(got, c)
		}
		if !slices.Equal(got, []Server{first, second}) {
			t.Errorf("applied %+v, want %+v followed by %+v", got, first, second)
		}
	})
}

func TestStoredSettingsThatNoLongerFitAreIgnored(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

	if _, err := db.DeleteUser(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if stored, _ := db.UserSettings(ctx, alice.ID); len(stored) != 0 {
		t.Fatalf("settings outlived their user: %v", stored)
	}
}

func TestUpdateTargets(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	for hours, ok := range map[int]bool{0: true, 1: false, MinLibraryUpdateInterval - 1: false, MinLibraryUpdateInterval: true, 24 * 365: true, 24*365 + 1: false} {
		c := DefaultServer()
		c.LibraryUpdateIntervalHours = hours
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("%d hours: %v", hours, err)
		}
	}
}

// TestUserChangesAreReportedInOrder: each change that stored something is
// reported once, in the order the changes applied, even when two devices
// write at the same time; a write that changes nothing is not reported.
func TestUserChangesAreReportedInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openDB(t)
	s, _ := Open(ctx, db, nil)
	alice, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	var reported []bool // AutoDownload as stored when each report ran
	s.OnUserChange(func(uid model.UserID) {
		u, err := s.User(ctx, uid)
		if err != nil {
			t.Error(err)
		}
		reported = append(reported, u.AutoDownload)
	})
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := s.UpdateUser(ctx, alice.ID, func(u *User) { u.AutoDownload = i%2 == 0 }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	final, _ := s.User(ctx, alice.ID)
	if len(reported) == 0 || reported[len(reported)-1] != final.AutoDownload {
		t.Fatalf("reports %v, final %v", reported, final.AutoDownload)
	}
	for i := 1; i < len(reported); i++ {
		if reported[i] == reported[i-1] {
			t.Fatalf("a report without a change: %v", reported)
		}
	}
	n := len(reported)
	if _, err := s.UpdateUser(ctx, alice.ID, func(u *User) { u.AutoDownload = final.AutoDownload }); err != nil || len(reported) != n {
		t.Fatalf("an unchanged write was reported: %v, %v", reported, err)
	}
}

// TestDeleteAfterReadIsStoredAsTheStoreReadsIt: the store checks followers'
// DeleteAfterRead in SQL, as DeleteAfterReadKey stored as true.
func TestDeleteAfterReadIsStoredAsTheStoreReadsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openDB(t)
	s, _ := Open(ctx, db, nil)
	alice, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if _, err := s.UpdateUser(ctx, alice.ID, func(u *User) { u.DeleteAfterRead = true }); err != nil {
		t.Fatal(err)
	}
	if stored, err := db.UserSettings(ctx, alice.ID); err != nil || stored[DeleteAfterReadKey] != "true" {
		t.Fatalf("stored = %v, %v", stored, err)
	}
	if _, err := s.UpdateUser(ctx, alice.ID, func(u *User) { u.DeleteAfterRead = false }); err != nil {
		t.Fatal(err)
	}
	if stored, err := db.UserSettings(ctx, alice.ID); err != nil || len(stored) != 0 {
		t.Fatalf("stored after turning it off = %v, %v", stored, err)
	}
}
