package settings

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestNewChapterDownloads(t *testing.T) {
	t.Parallel()
	const (
		fav   model.CategoryID = 1
		later model.CategoryID = 2
	)
	// Newest first, as the source lists them; 1 is read by nobody but no
	// longer listed.
	chapter := func(id model.ChapterID, number float64, scanlator string) model.Chapter {
		return model.Chapter{ID: id, Number: number, Scanlator: scanlator}
	}
	view := func() store.MangaView {
		gone := chapter(1, 1, "")
		gone.MissingSince = time.Unix(1, 0)
		return store.MangaView{InLibrary: true, Categories: []model.CategoryID{fav},
			Chapters: []model.Chapter{
				chapter(10, 5, ""), chapter(11, 4, "B"), chapter(12, 4, ""), chapter(13, -1, ""), chapter(14, 2.5, ""),
				chapter(3, 3, ""), chapter(2, 2, ""), gone,
			},
			States: map[model.ChapterID]model.ChapterState{2: {Read: true}, 3: {Read: true}}}
	}
	res := store.SyncResult{New: []model.ChapterID{14, 13, 12, 11, 10}, LatestBefore: 3}
	cats := func(modes ...model.Inclusion) []model.Category {
		var out []model.Category
		for i, m := range modes {
			out = append(out, model.Category{ID: model.CategoryID(i + 1), InDownload: m})
		}
		return out
	}
	on := func(change func(*User)) User {
		u := DefaultUser()
		u.AutoDownload = true
		if change != nil {
			change(&u)
		}
		return u
	}
	all := []model.ChapterID{14, 13, 12, 11, 10}
	tests := []struct {
		name string
		user User
		cats []model.Category
		view func(*store.MangaView)
		want []model.ChapterID
	}{
		{"off by default", DefaultUser(), nil, nil, nil},
		{"every new chapter", on(nil), nil, nil, all},
		{"not in the library", on(nil), nil, func(v *store.MangaView) { v.InLibrary = false }, nil},
		{"other unread chapters", on(nil), nil, func(v *store.MangaView) { delete(v.States, 2) }, nil},
		{"unread chapters allowed", on(func(u *User) { u.AutoDownloadSkipUnread = false }), nil,
			func(v *store.MangaView) { delete(v.States, 2) }, all},
		{"limit takes the oldest", on(func(u *User) { u.AutoDownloadLimit = 1 }), nil, nil, []model.ChapterID{14}},
		{"a number's scanlators count once", on(func(u *User) { u.AutoDownloadLimit = 3 }), nil, nil, []model.ChapterID{14, 13, 12, 11}},
		{"re-uploads ignored", on(func(u *User) { u.AutoDownloadIgnoreReuploads = true }), nil, nil, []model.ChapterID{13, 12, 11, 10}},
		{"limit after re-uploads", on(func(u *User) { u.AutoDownloadIgnoreReuploads, u.AutoDownloadLimit = true, 1 }), nil, nil, []model.ChapterID{13}},
		{"excluded category", on(nil), cats("exclude", "unset"), nil, nil},
		{"included category", on(nil), cats("include", "exclude"), nil, all},
		{"another category included", on(nil), cats("unset", "include"), nil, nil},
		{"default category excluded", on(func(u *User) { u.DownloadDefaultCategory = model.InclusionExclude }), cats("unset", "unset"),
			func(v *store.MangaView) { v.Categories = nil }, nil},
		{"update inclusion does not count", on(nil), []model.Category{{ID: fav, InUpdate: model.InclusionExclude}}, nil, all},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := view()
			if tt.view != nil {
				tt.view(&v)
			}
			if got := tt.user.NewChapterDownloads(tt.cats, v, res); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewChapterDownloadsJoinFollowers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openDB(t)
	s, _ := Open(ctx, db, nil)
	local, _ := db.EnsureLocalUser(ctx)
	alice, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	bob, _ := db.CreateUser(ctx, "bob", model.RoleUser, "")
	src, _ := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/a", Title: "A"}})
	if err != nil {
		t.Fatal(err)
	}
	manga := ms[0].ID
	first, err := db.SyncChapters(ctx, manga, []model.ChapterInfo{{URL: "a/1", Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	read := true
	for _, uid := range []model.UserID{local.ID, alice.ID} {
		if err := db.AddToLibrary(ctx, uid, manga); err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, uid, first.IDs, store.StatePatch{Read: &read}); err != nil {
			t.Fatal(err)
		}
	}
	turnOn := func(uid model.UserID, limit int) {
		t.Helper()
		if _, err := s.UpdateUser(ctx, uid, func(u *User) { u.AutoDownload, u.AutoDownloadLimit = true, limit }); err != nil {
			t.Fatal(err)
		}
	}
	turnOn(local.ID, 1)
	turnOn(bob.ID, 0) // wants everything, but does not follow the manga
	res, err := db.SyncChapters(ctx, manga, []model.ChapterInfo{{URL: "a/3", Number: 3}, {URL: "a/2", Number: 2, SourceOrder: 1}, {URL: "a/1", Number: 1, SourceOrder: 2}})
	if err != nil || len(res.New) != 2 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	two, three := res.New[0], res.New[1]

	if got, err := s.NewChapterDownloads(ctx, manga, res); err != nil || !slices.Equal(got, []model.ChapterID{two}) {
		t.Fatalf("local's pick = %v, %v", got, err)
	}
	turnOn(alice.ID, 0)
	if got, err := s.NewChapterDownloads(ctx, manga, res); err != nil || !slices.Equal(got, []model.ChapterID{two, three}) {
		t.Fatalf("both followers' picks = %v, %v", got, err)
	}
}

func TestAutoDownloadLimitBounds(t *testing.T) {
	t.Parallel()
	for limit, ok := range map[int]bool{-1: false, 0: true, MaxAutoDownloadLimit: true, MaxAutoDownloadLimit + 1: false} {
		u := DefaultUser()
		u.AutoDownloadLimit = limit
		if err := u.Validate(); (err == nil) != ok {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
}
