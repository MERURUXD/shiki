package sources_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// TestUpdateMangaGoesOnPastFailures: one manga failing or lacking a plugin
// does not stop the others.
func TestUpdateMangaGoesOnPastFailures(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	mg, _ := e.db.Manga(e.ctx, e.manga)
	gone, err := e.db.AddBrowsedManga(e.ctx, mg.SourceID, []model.MangaInfo{{URL: strings.TrimSuffix(mg.URL, "1") + "404", Title: "不存在"}})
	if err != nil {
		t.Fatal(err)
	}
	orphanSrc, err := e.db.UpsertSource(e.ctx, model.Source{Key: "nobody:serves", Kind: model.SourcePlugin, Name: "无插件"})
	if err != nil {
		t.Fatal(err)
	}
	orphan, _ := e.db.AddBrowsedManga(e.ctx, orphanSrc, []model.MangaInfo{{URL: "/x", Title: "孤儿"}})

	e.site.chapters.Store(3)
	var last [2]int
	rep, err := e.m.UpdateManga(e.ctx, []model.MangaID{orphan[0].ID, gone[0].ID, e.manga, 999}, func(done, total int) { last = [2]int{done, total} })
	if err != nil {
		t.Fatal(err)
	}
	if rep.Refreshed != 1 || rep.NewChapters != 2 || rep.Unavailable != 1 || len(rep.Failed) != 1 || rep.Failed[0].Manga.ID != gone[0].ID {
		t.Fatalf("report = %+v", rep)
	}
	if last != [2]int{3, 3} {
		t.Fatalf("progress ended at %v", last)
	}
	if chs, _ := e.db.Chapters(e.ctx, e.manga); len(chs) != 3 {
		t.Fatalf("%d chapters", len(chs))
	}

	ctx, cancel := context.WithCancel(e.ctx)
	cancel()
	if _, err := e.m.UpdateManga(ctx, []model.MangaID{e.manga}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled update: %v", err)
	}
}

// TestOverlappingUpdatesTakeTurnsPerSource: updates running at once (say
// a user's and the scheduled one) and lone refreshes never refresh one
// source's manga at the same time.
func TestOverlappingUpdatesTakeTurnsPerSource(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	e.site.slowDetail.Store(true)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if rep, err := e.m.UpdateManga(e.ctx, []model.MangaID{e.manga}, nil); err != nil || rep.Refreshed != 1 {
				t.Errorf("update = %+v, %v", rep, err)
			}
		})
		wg.Go(func() {
			if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
				t.Errorf("refresh: %v", err)
			}
		})
	}
	wg.Wait()
	if n := e.site.maxInDet.Load(); n != 1 {
		t.Fatalf("%d refreshes of one source at once", n)
	}
}

// TestLoneRefreshTakesTheNextTurn: a reader refreshing one manga waits for
// the refresh in progress on its source, not for the whole update.
func TestLoneRefreshTakesTheNextTurn(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	e.site.slowDetail.Store(true)
	updated := make(chan struct{})
	go func() {
		defer close(updated)
		ids := slices.Repeat([]model.MangaID{e.manga}, 8) // 8 turns of 50 ms
		if _, err := e.m.UpdateManga(e.ctx, ids, nil); err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, "the update to start", func() bool { return e.site.inDetail.Load() == 1 })
	if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
		t.Fatal(err)
	}
	select {
	case <-updated:
		t.Fatal("the lone refresh waited for the whole update")
	default:
	}
	<-updated
}
