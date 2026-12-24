package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.CreateUser(ctx, "Alice", model.RoleAdmin, "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateUser(ctx, "alice", model.RoleUser, ""); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate name differing in case = %v, want ErrConflict", err)
	}
	if _, err := db.CreateUser(ctx, "carol", "owner", ""); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad role = %v, want ErrInvalid", err)
	}

	l1, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l1.ID != l2.ID || !l1.IsLocal || l1.Role != model.RoleAdmin {
		t.Fatalf("local users %+v and %+v", l1, l2)
	}
}

func TestLocalUserNameIsReserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	for _, name := range []string{LocalUserName, "Local", "LOCAL"} {
		if _, err := db.CreateUser(ctx, name, model.RoleUser, "h"); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("CreateUser(%q) = %v, want ErrInvalid", name, err)
		}
		if _, err := db.CreateFirstAdmin(ctx, name, "h"); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("CreateFirstAdmin(%q) = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := db.EnsureLocalUser(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureLocalUserRefusesNameTakenByRegularUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	// Possible only in databases written before the name was reserved.
	if _, err := db.w.ExecContext(ctx, `INSERT INTO users (name, role, created_at) VALUES ('Local', 'user', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureLocalUser(ctx); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("EnsureLocalUser = %v, want ErrConflict", err)
	}
}

func TestLocalUserCannotBeDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	local, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteUser(ctx, local.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("DeleteUser(local) = %v, want ErrNotFound", err)
	}
	if _, err := db.User(ctx, local.ID); err != nil {
		t.Fatalf("local user gone: %v", err)
	}
}

func TestConcurrentWritesAndReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 16 {
		wg.Go(func() {
			uid := []model.UserID{f.alice, f.bob}[i%2]
			if err := f.db.PatchChapterStates(ctx, uid, f.chapters, StatePatch{LastPage: ptr(i + 1)}); err != nil {
				errs <- err
			}
			if _, err := f.db.ChapterStates(ctx, uid, f.manga); err != nil {
				errs <- err
			}
			if err := f.db.SetMeta(ctx, uid, map[model.MetaKey]string{{Scope: model.MetaGlobal, Key: "k"}: "v"}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	// Alice wrote odd pages and bob even ones; none is the unset 0.
	for uid, wrote := range map[model.UserID][]int{f.alice: {1, 3, 5, 7, 9, 11, 13, 15}, f.bob: {2, 4, 6, 8, 10, 12, 14, 16}} {
		got, _ := f.db.ChapterStates(ctx, uid, f.manga)
		if len(got) != 2 || !slices.Contains(wrote, got[f.chapters[0]].LastPage) || got[f.chapters[0]].LastPage != got[f.chapters[1]].LastPage {
			t.Fatalf("user %d's states = %+v", uid, got)
		}
	}
}

func TestActiveLocalBooks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	localSrc, err := db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourceForeign, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	otherSrc, err := db.UpsertSource(ctx, model.Source{Key: "other-foreign", Kind: model.SourceForeign, Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	localManga, err := db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{
		{URL: "local:a", Title: "Book A"},
		{URL: "local:b", Title: "Book B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	otherManga, err := db.AddBrowsedManga(ctx, otherSrc, []model.MangaInfo{{URL: "other:1", Title: "Other"}})
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range append(slices.Clone(localManga), otherManga...) {
		if _, err := db.SyncChaptersByURL(ctx, m.ID, []model.ChapterInfo{{URL: "ch", Name: "1", Number: float64(i + 1)}}); err != nil {
			t.Fatal(err)
		}
	}

	active, err := db.ActiveLocalBooks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 || active["local:a"] != localManga[0].ID || active["local:b"] != localManga[1].ID {
		t.Fatalf("ActiveLocalBooks = %+v, want local:a and local:b only", active)
	}

	if err := db.MarkLocalBooksMissing(ctx, map[string]model.MangaID{"local:a": localManga[0].ID}); err != nil {
		t.Fatal(err)
	}
	active, err = db.ActiveLocalBooks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active["local:b"] != localManga[1].ID {
		t.Fatalf("ActiveLocalBooks after marking local:a missing = %+v, want local:b only", active)
	}
}

func TestHasChaptersAndMangaInSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	localSrc, err := db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourceForeign, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	remoteSrc, err := db.UpsertSource(ctx, model.Source{Key: "synthetic:remote", Kind: model.SourcePlugin, Name: "Remote"})
	if err != nil {
		t.Fatal(err)
	}
	localManga, err := db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "local:book1", Title: "Local Book 1"}})
	if err != nil {
		t.Fatal(err)
	}
	remoteManga, err := db.AddBrowsedManga(ctx, remoteSrc, []model.MangaInfo{
		{URL: "remote:book1", Title: "Remote Book 1"},
		{URL: "remote:book2", Title: "Remote Book 2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	localCh, err := db.SyncChapters(ctx, localManga[0].ID, []model.ChapterInfo{
		{URL: "local:ch1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "local:ch2", Name: "Ch 2", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteCh, err := db.SyncChapters(ctx, remoteManga[0].ID, []model.ChapterInfo{
		{URL: "remote:ch1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "remote:ch2", Name: "Ch 2", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	lm := localManga[0].ID
	rm1, rm2 := remoteManga[0].ID, remoteManga[1].ID
	lc1, lc2 := localCh.IDs[0], localCh.IDs[1]
	rc1, rc2 := remoteCh.IDs[0], remoteCh.IDs[1]

	chapterCases := []struct {
		name   string
		ids    []model.ChapterID
		source model.SourceID
		want   bool
	}{
		{"nil slice", nil, localSrc, false},
		{"empty slice", []model.ChapterID{}, localSrc, false},
		{"zero source", []model.ChapterID{lc1}, 0, false},
		{"unknown IDs", []model.ChapterID{0, 999999}, localSrc, false},
		{"remote only", []model.ChapterID{rc1, rc2}, localSrc, false},
		{"local only", []model.ChapterID{lc1}, localSrc, true},
		{"mixed remote and local", []model.ChapterID{rc1, lc2, rc2}, localSrc, true},
		{"mixed unknown and local", []model.ChapterID{0, 999999, lc1}, localSrc, true},
		{"duplicate remote", []model.ChapterID{rc1, rc1, rc2, rc2}, localSrc, false},
		{"duplicate local", []model.ChapterID{lc1, lc1}, localSrc, true},
		{"other source matches remote", []model.ChapterID{rc1}, remoteSrc, true},
		{"other source ignores local", []model.ChapterID{lc1}, remoteSrc, false},
	}
	for _, tc := range chapterCases {
		t.Run("chapters/"+tc.name, func(t *testing.T) {
			got, err := db.HasChaptersInSource(ctx, tc.ids, tc.source)
			if err != nil {
				t.Fatalf("HasChaptersInSource(%v, %d): %v", tc.ids, tc.source, err)
			}
			if got != tc.want {
				t.Fatalf("HasChaptersInSource(%v, %d) = %v, want %v", tc.ids, tc.source, got, tc.want)
			}
		})
	}

	mangaCases := []struct {
		name   string
		ids    []model.MangaID
		source model.SourceID
		want   bool
	}{
		{"nil slice", nil, localSrc, false},
		{"empty slice", []model.MangaID{}, localSrc, false},
		{"zero source", []model.MangaID{lm}, 0, false},
		{"unknown IDs", []model.MangaID{0, 999999}, localSrc, false},
		{"remote only", []model.MangaID{rm1, rm2}, localSrc, false},
		{"local only", []model.MangaID{lm}, localSrc, true},
		{"mixed remote and local", []model.MangaID{rm1, lm, rm2}, localSrc, true},
		{"mixed unknown and local", []model.MangaID{0, 999999, lm}, localSrc, true},
		{"duplicate remote", []model.MangaID{rm1, rm1, rm2}, localSrc, false},
		{"duplicate local", []model.MangaID{lm, lm}, localSrc, true},
		{"other source matches remote", []model.MangaID{rm2}, remoteSrc, true},
		{"other source ignores local", []model.MangaID{lm}, remoteSrc, false},
	}
	for _, tc := range mangaCases {
		t.Run("manga/"+tc.name, func(t *testing.T) {
			got, err := db.HasMangaInSource(ctx, tc.ids, tc.source)
			if err != nil {
				t.Fatalf("HasMangaInSource(%v, %d): %v", tc.ids, tc.source, err)
			}
			if got != tc.want {
				t.Fatalf("HasMangaInSource(%v, %d) = %v, want %v", tc.ids, tc.source, got, tc.want)
			}
		})
	}
}
