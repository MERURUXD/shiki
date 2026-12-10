package store

import (
	"context"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestReadingStats(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	c1, c2 := f.chapters[0], f.chapters[1]
	late := time.Date(2026, 11, 29, 23, 30, 0, 0, time.UTC)
	sessions := []ReadSession{
		{Chapter: c1, StartedAt: late, Duration: 10 * time.Minute},
		{Chapter: c1, StartedAt: late, Duration: 15 * time.Minute}, // the same session, grown
		{Chapter: c2, StartedAt: late.Add(time.Hour), Duration: 5 * time.Minute},
		{Chapter: 999, StartedAt: late, Duration: time.Minute},
	}
	if skipped, err := f.db.RecordReading(ctx, f.alice, sessions); err != nil || skipped != 1 {
		t.Fatalf("record = %d, %v", skipped, err)
	}
	// Sent again after a lost reply: nothing doubles or shrinks.
	if _, err := f.db.RecordReading(ctx, f.alice, sessions[:1]); err != nil {
		t.Fatal(err)
	}
	f.db.RecordReading(ctx, f.bob, []ReadSession{{Chapter: c1, StartedAt: late, Duration: time.Minute}})
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(true), ReadAt: late.Add(10 * time.Minute)})

	s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5})
	if err != nil {
		t.Fatal(err)
	}
	if s.Duration != 20*time.Minute || s.Sessions != 2 || s.ChaptersRead != 1 {
		t.Fatalf("totals = %+v", s)
	}
	oneSession := ReadingActivity{ReportedSessions: 1}
	if len(s.Days) != 2 || s.Days[0] != (DayStats{Date: "2026-11-29", Duration: 15 * time.Minute, ChaptersRead: 1, Reading: oneSession}) ||
		s.Days[1] != (DayStats{Date: "2026-11-30", Duration: 5 * time.Minute, Reading: oneSession}) {
		t.Fatalf("days = %+v", s.Days)
	}
	if s.Library != (LibraryStats{Manga: 1, Chapters: 2, Read: 1}) {
		t.Fatalf("library = %+v", s.Library)
	}
	if len(s.TopManga) != 1 || s.TopManga[0].Manga.ID != f.manga || s.TopManga[0].Duration != 20*time.Minute {
		t.Fatalf("top = %+v", s.TopManga)
	}

	// At UTC+8 both sessions fall on the same day.
	s, _ = f.db.Stats(ctx, f.alice, StatsQuery{Offset: 8 * time.Hour})
	if len(s.Days) != 1 || s.Days[0].Date != "2026-11-30" || s.Days[0].Duration != 20*time.Minute {
		t.Fatalf("days at +8 = %+v", s.Days)
	}
	s, _ = f.db.Stats(ctx, f.alice, StatsQuery{Since: late.Add(30 * time.Minute)})
	if s.Duration != 5*time.Minute || s.ChaptersRead != 0 {
		t.Fatalf("since = %+v", s)
	}

	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c2}, StatePatch{Read: ptr(true)})
	if s, _ := f.db.Stats(ctx, f.alice, StatsQuery{}); s.Library.Finished != 1 {
		t.Fatalf("finished = %+v", s.Library)
	}
	if s, _ := f.db.Stats(ctx, f.bob, StatsQuery{}); s.Duration != time.Minute || s.Library.Read != 0 {
		t.Fatalf("bob = %+v", s)
	}
}
