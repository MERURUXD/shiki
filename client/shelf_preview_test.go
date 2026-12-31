package client_test

import (
	"context"
	"errors"
	"net/http"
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

func TestPreviewShelfOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 25 {
		t.Fatal(info.APILevel)
	}
	list := func() []api.ShelfResult { return must[[]api.ShelfResult](t)(c.Shelves(ctx)) }
	before := list()
	system := before[0]
	req := api.PreviewShelf{Match: "all", Rules: system.Rules}
	check := func(want api.ShelfPreview) {
		t.Helper()
		got := must[api.ShelfPreview](t)(c.PreviewShelf(ctx, req))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("preview %+v = %+v, want %+v", req, got, want)
		}
	}
	check(api.ShelfPreview{UnverifiedDownloads: []int64{}, Matched: []int64{}, Unknown: []int64{}, Rules: []api.ShelfRulePreview{{}}})
	if after := list(); !reflect.DeepEqual(before, after) {
		t.Fatalf("new preview changed shelves: %+v", after)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatal(job.State)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	a, b := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
	for mode, id := range map[string]int64{"include": a, "exclude": b} {
		if err := c.SetShelfOverrides(ctx, system.ID, api.ShelfOverrides{Mode: mode, MangaIDs: []int64{id}}); err != nil {
			t.Fatal(err)
		}
	}
	before = list()
	eventCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(c.Events(eventCtx))
	want := api.ShelfPreview{UnverifiedDownloads: []int64{}, Matched: []int64{a}, Unknown: []int64{}, Rules: []api.ShelfRulePreview{{Matched: 1}}}
	check(want)
	req.ID = system.ID
	want.Included, want.Excluded = []int64{a}, []int64{b}
	check(want)
	if after := list(); !reflect.DeepEqual(before, after) {
		t.Fatalf("system preview changed shelves: %+v", after)
	}
	// The next change must be the explicit write after both previews.
	if err := c.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "global", Key: "test"}, Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if ev := nextChange(t, events); ev.Type != api.EventMeta {
		t.Fatalf("unexpected preview event: %+v", ev)
	}
	stop()
	for _, cat := range must[[]api.Category](t)(c.Categories(ctx)) {
		if cat.Preset == "favorite" {
			if err := c.DeleteCategory(ctx, cat.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	req = api.PreviewShelf{Match: "any", Rules: []api.ShelfRule{{Field: "favorite", Op: "isNot"}, system.Rules[0]}}
	check(api.ShelfPreview{UnverifiedDownloads: []int64{}, Matched: []int64{}, Unknown: []int64{min(a, b), max(a, b)}, Rules: []api.ShelfRulePreview{
		{Unknown: 2, Missing: true, Without: ptr(1)}, {Matched: 1, Without: ptr(0)},
	}})
}

func TestPreviewShelfErrorsOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srv, dir := newServer(t, false)
	admin := client.NewInProcess(srv.Handler())
	token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
	must[api.Session](t)(admin.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
	must[api.User](t)(admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}))
	c := client.NewInProcess(srv.Handler())
	must[api.Session](t)(c.Login(ctx, "reader", "reader-pass-1"))
	system := must[[]api.ShelfResult](t)(c.Shelves(ctx))[0]
	foreign := must[[]api.ShelfResult](t)(admin.Shelves(ctx))[0]
	rules := system.Rules
	for _, req := range []api.PreviewShelf{
		{Match: "some", Rules: rules},
		{Match: "all"},
		{Match: "all", Rules: slices.Repeat(rules, 33)},
		{Match: "all", Rules: []api.ShelfRule{rules[0], {Field: "category", Op: "is"}}},
		{ID: -1, Match: "all", Rules: rules},
		{ID: system.ID, Match: "any", Rules: rules},
		{ID: system.ID, Match: "all", Rules: []api.ShelfRule{{Field: "started", Op: "is"}}},
	} {
		_, err := c.PreviewShelf(ctx, req)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.Status != http.StatusBadRequest || e.Code != api.CodeInvalid {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	for _, id := range []int64{foreign.ID, system.ID + 1000} {
		_, err := c.PreviewShelf(ctx, api.PreviewShelf{ID: id, Match: "all", Rules: rules})
		if e, ok := errors.AsType[*client.Error](err); !ok || e.Status != http.StatusNotFound || e.Code != api.CodeNotFound {
			t.Fatalf("shelf %d: %v", id, err)
		}
	}
}
