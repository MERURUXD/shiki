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
