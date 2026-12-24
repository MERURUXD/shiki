package client_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func importAndWait(t *testing.T, c *client.Client, file []byte) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	events := must[<-chan api.Event](t)(c.Events(ctx))
	job := must[api.Job](t)(c.ImportBackup(ctx, file))
	deadline := time.After(10 * time.Second)
	for job.State == api.JobRunning {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed")
			}
			if ev.Type == api.EventJob && ev.Job.ID == job.ID {
				job = *ev.Job
			}
		case <-deadline:
			t.Fatal("import did not finish")
		}
	}
	if job.State != api.JobSucceeded {
		t.Fatalf("job = %+v", job)
	}
}

func TestResolveManga(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	ctx := context.Background()
	importAndWait(t, c, fictionalBackup(t))
	lib := must[api.Library](t)(c.Library(ctx))
	known := lib.Entries[slices.IndexFunc(lib.Entries, func(e api.LibraryEntry) bool { return e.Manga.Title == "甲" })].Manga

	refs := []api.MihonManga{
		{Source: 42, URL: "/comic/甲", Title: "不该覆盖", ThumbnailURL: "https://img.invalid/a.jpg"},
		{Source: 42, URL: "/comic/丙", Title: "丙"},
		{Source: 9_000_000_000_000_000_001, SourceName: "新\x00源", URL: "/x/1", Title: "丁"},
		{Source: 42, URL: "/comic/丙", Title: "丙"},
	}
	ids := must[[]int64](t)(c.ResolveManga(ctx, refs...))
	if len(ids) != 4 || ids[0] != known.ID || ids[1] != ids[3] || ids[1] == ids[0] || ids[2] == ids[1] {
		t.Fatalf("ids = %v, known %d", ids, known.ID)
	}
	if again := must[[]int64](t)(c.ResolveManga(ctx, refs...)); !slices.Equal(again, ids) {
		t.Fatalf("second resolve = %v, want %v", again, ids)
	}

	sums := must[[]api.MangaSummary](t)(c.MangaSummaries(ctx, ids[:3]...))
	if sums[0].Manga.Title != "甲" || sums[0].Manga.ThumbnailURL != "https://img.invalid/a.jpg" {
		t.Errorf("known manga = %+v: title must stay, empty thumbnail fill", sums[0].Manga)
	}
	if sums[1].Manga.Title != "丙" || sums[1].InLibrary || sums[1].Manga.SourceID != known.SourceID {
		t.Errorf("added manga = %+v", sums[1])
	}
	srcs := must[[]api.Source](t)(c.Sources(ctx))
	i := slices.IndexFunc(srcs, func(s api.Source) bool { return s.ID == sums[2].Manga.SourceID })
	if i < 0 || srcs[i].Name != "新源" || !slices.Equal(srcs[i].MihonIDs, []string{"9000000000000000001"}) {
		t.Errorf("foreign source = %+v", srcs)
	}
	if n := len(must[api.Library](t)(c.Library(ctx)).Entries); n != len(lib.Entries) {
		t.Errorf("library grew to %d entries", n)
	}

	if got := must[[]int64](t)(c.ResolveManga(ctx)); len(got) != 0 {
		t.Errorf("empty resolve = %v", got)
	}
	if err := second(c.ResolveManga(ctx, api.MihonManga{Source: 42})); !client.IsCode(err, api.CodeInvalid) {
		t.Errorf("missing url: %v", err)
	}
}
