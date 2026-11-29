package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestUpsertKeepsIDsAndReadingState(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	m, err := f.db.Manga(ctx, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	m.Title = "Fiction (renamed)"
	again, err := f.db.UpsertManga(ctx, m.SourceID, m.MangaInfo)
	if err != nil || again != f.manga {
		t.Fatalf("re-upsert manga = %d, %v; want %d", again, err, f.manga)
	}
	ids, err := f.db.UpsertChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/3", Name: "第3话", Number: 3},
		{URL: "fiction/1", Name: "第1话 (fixed)", Number: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ids[1] != f.chapters[0] {
		t.Fatalf("existing chapter got a new id: %d, want %d", ids[1], f.chapters[0])
	}
	states, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if !states[f.chapters[0]].Read {
		t.Fatal("read state lost on chapter update")
	}
	if m, _ := f.db.Manga(ctx, f.manga); m.Title != "Fiction (renamed)" {
		t.Fatalf("title = %q", m.Title)
	}
	chs, _ := f.db.Chapters(ctx, f.manga)
	if len(chs) != 3 {
		t.Fatalf("got %d chapters, want 3", len(chs))
	}
}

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
			if err := f.db.PatchChapterStates(ctx, uid, f.chapters, StatePatch{LastPage: ptr(i)}); err != nil {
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
	got, _ := f.db.ChapterStates(ctx, f.alice, f.manga)
	if len(got) != 2 || !slices.Contains([]int{0, 2, 4, 6, 8, 10, 12, 14}, got[f.chapters[0]].LastPage) {
		t.Fatalf("alice's states = %+v", got)
	}
}
