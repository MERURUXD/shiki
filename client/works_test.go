package client_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func TestWorkLibraryAcrossTransports(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		ctx := context.Background()
		c := connect()
		if login != nil {
			login(c)
		}
		if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 6 {
			t.Fatalf("work API missing from /info: %+v", info)
		}
		if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
			t.Fatalf("import: %+v", job)
		}
		legacy := must[api.Library](t)(c.Library(ctx))
		if len(legacy.Entries) != 2 {
			t.Fatalf("want two source entries: %+v", legacy.Entries)
		}
		newer, older := legacy.Entries[0], legacy.Entries[1]

		request := api.SaveWork{PrimaryMangaID: newer.Manga.ID, MangaIDs: []int64{newer.Manga.ID, older.Manga.ID}}
		work := must[api.Work](t)(c.CreateWork(ctx, request))
		if work.ID <= 0 || work.Revision != 1 || len(work.MangaIDs) != 2 {
			t.Fatalf("create = %+v", work)
		}
		for _, read := range []api.Work{
			must[api.Work](t)(c.CreateWork(ctx, request)),
			must[api.Work](t)(c.Work(ctx, work.ID)),
			must[api.Work](t)(c.WorkForManga(ctx, older.Manga.ID)),
		} {
			if !reflect.DeepEqual(read, work) {
				t.Fatalf("work read = %+v, want %+v", read, work)
			}
		}
		if got := must[api.Library](t)(c.Library(ctx)); !reflect.DeepEqual(got, legacy) {
			t.Fatalf("old library changed after linking: %+v, want %+v", got, legacy)
		}
		projected := must[api.WorkLibrary](t)(c.LibraryWorks(ctx))
		if len(projected.Entries) != 1 {
			t.Fatalf("want one work card: %+v", projected.Entries)
		}
		entry := projected.Entries[0]
		if entry.ID != work.ID || entry.Manga.ID != newer.Manga.ID || !entry.AddedAt.Equal(older.AddedAt) ||
			!slices.Equal(entry.Categories, older.Categories) {
			t.Fatalf("work summary or favorite projection: %+v", entry)
		}
		if _, err := c.Migrate(ctx, older.Manga.ID, api.MigrateRequest{TargetID: newer.Manga.ID}); !client.IsCode(err, api.CodeConflict) {
			t.Fatalf("legacy move involving a work: %v, want conflict", err)
		}

		if err := c.RemoveFromLibrary(ctx, newer.Manga.ID); err != nil {
			t.Fatal(err)
		}
		projected = must[api.WorkLibrary](t)(c.LibraryWorks(ctx))
		if len(projected.Entries) != 1 || projected.Entries[0].Manga.ID != newer.Manga.ID ||
			projected.Entries[0].InLibrary || len(projected.Entries[0].MangaIDs) != 2 {
			t.Fatalf("work after old client removed primary from library: %+v", projected.Entries)
		}
		request.Revision = work.Revision
		request.PrimaryMangaID = older.Manga.ID
		request.MangaIDs = []int64{older.Manga.ID}
		updated := must[api.Work](t)(c.ReplaceWork(ctx, work.ID, request))
		if updated.ID != work.ID || updated.Revision != 2 || updated.PrimaryMangaID != older.Manga.ID ||
			!slices.Equal(updated.MangaIDs, request.MangaIDs) {
			t.Fatalf("work after unlink = %+v", updated)
		}
		if _, err := c.WorkForManga(ctx, newer.Manga.ID); !client.IsCode(err, api.CodeNotFound) {
			t.Fatalf("unlinked manga still resolves to a work: %v", err)
		}
		if err := c.DeleteWork(ctx, work.ID, work.Revision); !client.IsCode(err, api.CodeConflict) {
			t.Fatalf("stale delete: %v, want conflict", err)
		}
		if err := c.DeleteWork(ctx, updated.ID, updated.Revision); err != nil {
			t.Fatal(err)
		}
		projected = must[api.WorkLibrary](t)(c.LibraryWorks(ctx))
		if len(projected.Entries) != 1 || projected.Entries[0].ID != 0 || projected.Entries[0].Manga.ID != older.Manga.ID {
			t.Fatalf("want original favorite after dissolving: %+v", projected.Entries)
		}
		detail := must[api.MangaDetail](t)(c.Manga(ctx, newer.Manga.ID))
		historyKept := slices.ContainsFunc(detail.Chapters, func(ch api.Chapter) bool {
			return ch.State.Read && ch.State.LastReadAt != nil
		})
		if !historyKept {
			t.Fatal("unlink and dissolve lost the removed manga's reading state")
		}
	})
}

func TestWorkMarksAcrossTransports(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		ctx := t.Context()
		c := connect()
		if login != nil {
			login(c)
		}
		if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 8 {
			t.Fatalf("work marks capability missing: %+v", info)
		}
		if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
			t.Fatalf("import: %+v", job)
		}
		lib := must[api.Library](t)(c.Library(ctx))
		a, b := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
		if err := c.SetWorkMarks(ctx, []api.WorkMarkEdit{{MangaID: a, Feature: "favorite", Value: "101"}}); err != nil {
			t.Fatal(err)
		}
		work := must[api.Work](t)(c.CreateWork(ctx, api.SaveWork{PrimaryMangaID: a, MangaIDs: []int64{a, b}}))
		marks := must[api.WorkMarks](t)(c.WorkMarks(ctx))
		if len(marks.Works) != 1 || marks.Works[0].ID != work.ID || marks.Works[0].Values["favorite"] != "101" {
			t.Fatalf("migrated marks: %+v", marks)
		}
		if err := c.SetWorkMarks(ctx, []api.WorkMarkEdit{{MangaID: b, WorkID: work.ID, Feature: "favorite", Previous: "101"}}); err != nil {
			t.Fatal(err)
		}
		marks = must[api.WorkMarks](t)(c.WorkMarks(ctx))
		if value, exists := marks.Works[0].Values["favorite"]; !exists || value != "" {
			t.Fatalf("clear via secondary: %+v", marks)
		}
	})
}

func TestWorkChangesArePrivate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, dir := newServer(t, false)
	c := client.NewInProcess(s.Handler())
	token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
	must[api.Session](t)(c.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
	must[api.User](t)(c.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}))
	reader := client.NewInProcess(s.Handler())
	must[api.Session](t)(reader.Login(ctx, "reader", "reader-pass-1"))

	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatalf("import: %+v", job)
	}
	library := must[api.Library](t)(c.Library(ctx))
	left, right := library.Entries[0].Manga.ID, library.Entries[1].Manga.ID
	adminEvents := must[<-chan api.Event](t)(c.Events(ctx))
	readerEvents := must[<-chan api.Event](t)(reader.Events(ctx))

	work := must[api.Work](t)(c.CreateWork(ctx, api.SaveWork{PrimaryMangaID: left, MangaIDs: []int64{left, right}}))
	if got := nextChange(t, adminEvents); got.Type != api.EventLibrary {
		t.Fatalf("owner's change event = %+v", got)
	}
	if _, err := reader.Work(ctx, work.ID); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("another user's work lookup: %v", err)
	}
	if err := reader.DeleteWork(ctx, work.ID, work.Revision); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("another user's work deletion: %v", err)
	}
	if _, err := reader.WorkForManga(ctx, left); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("another user's member lookup: %v", err)
	}
	other := must[api.Work](t)(reader.CreateWork(ctx, api.SaveWork{PrimaryMangaID: right, MangaIDs: []int64{left, right}}))
	if other.ID == work.ID || other.PrimaryMangaID != right {
		t.Fatalf("independent grouping: %+v", other)
	}
	if err := reader.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "global", Key: "marker"}, Value: "1"}); err != nil {
		t.Fatal(err)
	}
	if got := nextChange(t, readerEvents); got.Type != api.EventLibrary {
		t.Fatalf("reader's own library event = %+v", got)
	}
	if got := nextChange(t, readerEvents); got.Type != api.EventMeta {
		t.Fatalf("unexpected event from another user's work mutation: %+v", got)
	}
}

func TestEditWorkLibraryAcrossTransports(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := connect()
		if login != nil {
			login(c)
		}
		if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 11 {
			t.Fatalf("missing work library edits: %+v", info)
		}
		if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
			t.Fatalf("import: %+v", job)
		}
		lib := must[api.Library](t)(c.Library(ctx))
		a, b := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
		before := must[api.MangaDetail](t)(c.Manga(ctx, a))
		cat := must[api.Category](t)(c.CreateCategory(ctx, "Extra"))
		work := must[api.Work](t)(c.CreateWork(ctx, api.SaveWork{PrimaryMangaID: a, MangaIDs: []int64{a, b}}))
		targets := []api.WorkLibraryTarget{{MangaID: b, WorkID: work.ID, Revision: work.Revision}}
		events := must[<-chan api.Event](t)(c.Events(ctx))
		edit := api.WorkLibraryEdit{Targets: targets, Action: "set", Categories: []int64{cat.ID}}
		for range 2 {
			if err := c.EditWorkLibrary(ctx, edit); err != nil {
				t.Fatal(err)
			}
		}
		if ev := nextChange(t, events); ev.Type != api.EventLibrary || ev.Changed == nil || !slices.Equal(ev.Changed.MangaIDs, work.MangaIDs) {
			t.Fatalf("wanted one invalidation covering both members, got %+v", ev)
		}
		edit.Action, edit.Categories = "remove", nil
		if err := c.EditWorkLibrary(ctx, edit); !client.IsCode(err, api.CodeConflict) {
			t.Fatalf("stale removal: %v", err)
		}
		after := must[api.Library](t)(c.Library(ctx))
		if len(after.Entries) != 2 {
			t.Fatalf("stale removal changed the library: %+v", after.Entries)
		}
		for i, entry := range after.Entries {
			if !slices.Equal(entry.Categories, []int64{cat.ID}) || !entry.AddedAt.Equal(lib.Entries[i].AddedAt) {
				t.Fatalf("source entry after set: %+v", entry)
			}
		}
		if err := c.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "global", Key: "marker"}, Value: "1"}); err != nil {
			t.Fatal(err)
		}
		if ev := nextChange(t, events); ev.Type != api.EventMeta {
			t.Fatalf("retry or conflict emitted a change: %+v", ev)
		}
		targets[0].Revision++
		if err := c.EditWorkLibrary(ctx, edit); err != nil {
			t.Fatal(err)
		}
		if got := must[api.Library](t)(c.Library(ctx)); len(got.Entries) != 0 {
			t.Fatalf("members left after removal: %+v", got.Entries)
		}
		if got := must[api.MangaDetail](t)(c.Manga(ctx, a)); !reflect.DeepEqual(before.Chapters, got.Chapters) {
			t.Fatal("removal changed chapter data")
		}
		targets[0].Revision++
		edit.Action, edit.Categories = "add", []int64{cat.ID}
		if err := c.EditWorkLibrary(ctx, edit); err != nil {
			t.Fatal(err)
		}
		if got := must[api.Library](t)(c.Library(ctx)); len(got.Entries) != 1 || got.Entries[0].Manga.ID != a || !slices.Equal(got.Entries[0].Categories, edit.Categories) {
			t.Fatalf("expected only the primary favorite: %+v", got.Entries)
		}
	})
}
