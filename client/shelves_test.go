package client_test

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func customShelves(t *testing.T, c *client.Client) []api.ShelfResult {
	t.Helper()
	var custom []api.ShelfResult
	for _, s := range must[[]api.ShelfResult](t)(c.Shelves(t.Context())) {
		if s.System == "" {
			custom = append(custom, s)
		}
	}
	return custom
}

func TestShelvesOverAPI(t *testing.T) {
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 15 {
		t.Fatal(info.APILevel)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatal(job.State)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	i := slices.IndexFunc(lib.Categories, func(c api.Category) bool { return c.Name == "收藏" })
	if i < 0 {
		t.Fatal(lib.Categories)
	}
	cat := lib.Categories[i]
	req := api.SaveShelf{Name: "Catch up", Match: "all", Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 2}, {Field: "category", Op: "is", Number: cat.ID}}}
	s := must[api.Shelf](t)(c.CreateShelf(ctx, req))
	list := func() api.ShelfResult {
		t.Helper()
		shelves := customShelves(t, c)
		if len(shelves) != 1 || shelves[0].ID != s.ID {
			t.Fatalf("shelves = %+v", shelves)
		}
		return shelves[0]
	}
	initial := list()
	if len(initial.Matched) != 1 || len(initial.Unknown) != 0 || initial.BackgroundBlock != "" {
		t.Fatalf("initial = %+v", initial)
	}
	m := must[api.MangaDetail](t)(c.Manga(ctx, initial.Matched[0]))
	for _, ch := range m.Chapters {
		if !ch.State.Read {
			must[[]api.MangaUnread](t)(c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{ch.ID}, Read: new(true)}))
			break
		}
	}
	if got := list(); len(got.Matched) != 0 || len(got.Unknown) != 0 {
		t.Fatalf("after reading = %+v", got)
	}
	if err := c.DeleteCategory(ctx, cat.ID); err != nil {
		t.Fatal(err)
	}
	invalid := list()
	if invalid.BackgroundBlock != "missingCategory" || len(invalid.Matched) != 0 || invalid.Revision <= s.Revision {
		t.Fatalf("after category deletion = %+v", invalid)
	}
	if err := c.DeleteShelf(ctx, s.ID, s.Revision); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	req.Revision = invalid.Revision
	req.Rules = []api.ShelfRule{{Field: "estimatedMinutes", Op: "lte", Number: 10}}
	updated := must[api.Shelf](t)(c.ReplaceShelf(ctx, s.ID, req))
	if got := list(); got.BackgroundBlock != "clientOnly" || len(got.Unknown) != 2 {
		t.Fatalf("client-only rule = %+v", got)
	}
	if err := c.DeleteShelf(ctx, updated.ID, updated.Revision); err != nil {
		t.Fatal(err)
	}
	if got := must[api.Library](t)(c.Library(ctx)); len(got.Entries) != 2 {
		t.Fatal("shelf deletion changed favorites")
	}
}

func TestShelfOverridesOverAPI(t *testing.T) {
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 21 {
		t.Fatal(info.APILevel)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatal(job.State)
	}
	s := must[api.Shelf](t)(c.CreateShelf(ctx, api.SaveShelf{Name: "Never", Match: "all", Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 100000}}}))
	lib := must[api.Library](t)(c.Library(ctx))
	id := lib.Entries[0].Manga.ID
	if err := c.SetShelfOverrides(ctx, s.ID, api.ShelfOverrides{MangaIDs: []int64{id}, Mode: "include"}); err != nil {
		t.Fatal(err)
	}
	shelves := customShelves(t, c)
	if len(shelves) != 1 || len(shelves[0].Matched) != 1 || shelves[0].Matched[0] != id || len(shelves[0].Included) != 1 {
		t.Fatalf("shelves = %+v", shelves)
	}
	if err := c.SetShelfOverrides(ctx, s.ID, api.ShelfOverrides{MangaIDs: []int64{id}, Mode: "pin"}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bad mode: %v", err)
	}
	if err := c.SetShelfOverrides(ctx, s.ID, api.ShelfOverrides{MangaIDs: []int64{id}, Mode: "clear"}); err != nil {
		t.Fatal(err)
	}
	if got := customShelves(t, c); len(got[0].Matched) != 0 || len(got[0].Included) != 0 {
		t.Fatalf("after clear = %+v", got)
	}
}

func TestNSFWShelfOverAPI(t *testing.T) {
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 22 {
		t.Fatal(info.APILevel)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatal(job.State)
	}
	list := func() api.ShelfResult {
		t.Helper()
		all := must[[]api.ShelfResult](t)(c.Shelves(ctx))
		if len(all) != 1 || all[0].System != "nsfw" || all[0].BackgroundBlock != "" {
			t.Fatalf("shelves = %+v", all)
		}
		return all[0]
	}
	s := list()
	req := s.SaveShelf
	if s.Icon == nil || *s.Icon != "eye-off" {
		t.Fatalf("system icon = %v", s.Icon)
	}
	req.Name = "Private"
	req.Icon = ptr("lock")
	saved := must[api.Shelf](t)(c.ReplaceShelf(ctx, s.ID, req))
	if saved.System != "nsfw" || saved.Name != req.Name || saved.Icon == nil || *saved.Icon != "lock" {
		t.Fatal(saved)
	}
	if err := c.DeleteShelf(ctx, s.ID, saved.Revision); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("delete: %v", err)
	}
	id := must[api.Library](t)(c.Library(ctx)).Entries[0].Manga.ID
	for _, mode := range []string{"include", "exclude", "clear"} {
		if err := c.SetShelfOverrides(ctx, s.ID, api.ShelfOverrides{MangaIDs: []int64{id}, Mode: mode}); err != nil {
			t.Fatal(err)
		}
		got := list()
		if slices.Contains(got.Included, id) != (mode == "include") || slices.Contains(got.Excluded, id) != (mode == "exclude") || mode != "clear" && slices.Contains(got.Matched, id) != (mode == "include") {
			t.Fatalf("%s: %+v", mode, got)
		}
	}
}

func TestSmartShelfPolicyOverAPI(t *testing.T) {
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 24 {
		t.Fatal(info.APILevel)
	}
	list := func() api.Shelf {
		t.Helper()
		all := must[[]api.ShelfResult](t)(c.Shelves(ctx))
		if len(all) != 1 || all[0].System != "nsfw" {
			t.Fatalf("shelves = %+v", all)
		}
		return all[0].Shelf
	}
	s := list()
	want := map[string]bool{
		"quickButton": false, "pinFirst": false,
		"updateNotification": false, "showOnHome": false, "showContinueReading": false,
		"showUnreadCount": false, "blurCovers": true, "hideFromHome": true,
	}
	if !maps.Equal(s.Policy, want) {
		t.Fatalf("default policy = %v", s.Policy)
	}
	want["blurCovers"] = false
	want["quickButton"], want["pinFirst"] = true, true
	s.Icon = nil
	for _, policy := range []map[string]bool{{"blurCovers": false, "hideFromHome": true, "quickButton": true, "pinFirst": true}, nil} {
		s.Policy = policy
		s = must[api.Shelf](t)(c.ReplaceShelf(ctx, s.ID, s.SaveShelf))
		if got := list(); !maps.Equal(s.Policy, want) || !maps.Equal(got.Policy, want) || got.Icon == nil || *got.Icon != "eye-off" {
			t.Fatalf("PUT %v: saved %v, listed %v", policy, s.Policy, got.Policy)
		}
	}
	s.Policy = map[string]bool{"removeAfterRead": true}
	_, err := c.ReplaceShelf(ctx, s.ID, s.SaveShelf)
	if e, ok := errors.AsType[*client.Error](err); !ok || e.Status != http.StatusBadRequest || e.Code != api.CodeInvalid {
		t.Fatalf("removeAfterRead: %v", err)
	}
}

func categoryIDs(cats []api.Category) []int64 {
	ids := make([]int64, len(cats))
	for i, c := range cats {
		ids[i] = c.ID
	}
	return ids
}

func TestRestorePresetsOverAPI(t *testing.T) {
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	cat := must[api.Category](t)(c.CreateCategoryWithIcon(ctx, "Night reading", "moon"))
	if cat.Icon != "moon" || cat.Preset != "" {
		t.Fatal(cat)
	}
	cat = must[api.Category](t)(c.UpdateCategory(ctx, cat.ID, api.CategoryPatch{
		Icon: ptr("moon-star"), Revision: &cat.Revision, ShelfPolicy: map[string]bool{"quickButton": true, "pinFirst": true},
	}))
	for _, p := range must[[]api.Category](t)(c.Categories(ctx)) {
		if p.Preset != "" {
			if err := c.DeleteCategory(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := must[[]api.Category](t)(c.Categories(ctx)); len(got) != 1 || got[0].ID != cat.ID {
		t.Fatal(got)
	}
	restored := must[[]api.Category](t)(c.RestorePresets(ctx))
	if len(restored) != 4 || !slices.ContainsFunc(restored, func(p api.Category) bool {
		return p.ID == cat.ID && p.Icon == "moon-star" && p.ShelfPolicy["quickButton"] && p.ShelfPolicy["pinFirst"]
	}) {
		t.Fatalf("restored categories = %+v", restored)
	}
}
