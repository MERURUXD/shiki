package store

import (
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestImportUnchangedChapterKeepsStateTimestamp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	manga, err := f.db.Manga(ctx, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	chapter := ImportChapter{
		Info:       model.ChapterInfo{URL: "fiction/1", Name: "Chapter 1"},
		Read:       true,
		Bookmarked: true,
		LastPage:   7,
		LastReadAt: time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC),
	}
	importChapter := func() model.ChapterState {
		t.Helper()
		if _, err := f.db.ImportManga(ctx, f.alice, manga.SourceID, ImportManga{
			Info:     model.MangaInfo{URL: manga.URL, Title: manga.Title},
			Chapters: []ImportChapter{chapter},
		}); err != nil {
			t.Fatal(err)
		}
		state, err := f.db.ChapterStates(ctx, f.alice, f.manga)
		if err != nil {
			t.Fatal(err)
		}
		return state[f.chapters[0]]
	}
	importChapter()
	stored := time.Date(2025, 10, 2, 0, 0, 0, 0, time.UTC)
	if _, err := f.db.w.ExecContext(ctx, `UPDATE chapter_state SET updated_at = ? WHERE user_id = ? AND chapter_id = ?`,
		stored.UnixMilli(), f.alice, f.chapters[0]); err != nil {
		t.Fatal(err)
	}
	if state := importChapter(); !state.UpdatedAt.Equal(stored) || state.LastPage != 7 || !state.Read || !state.Bookmarked {
		t.Fatalf("unchanged import returned %+v, want original state and timestamp %v", state, stored)
	}
	chapter.LastPage = 8
	if state := importChapter(); !state.UpdatedAt.After(stored) || state.LastPage != 8 {
		t.Fatalf("changed import returned %+v, want page 8 and a new timestamp", state)
	}
}
