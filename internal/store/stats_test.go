package store

import (
	"context"
	"math"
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

func TestReadingDurationsSaturate(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	manga, err := f.db.Manga(ctx, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	// The largest per-chapter total a backup import accepts.
	huge := time.Duration(math.MaxInt64/int64(time.Millisecond)) * time.Millisecond
	at := time.Date(2025, 10, 1, 12, 0, 0, 0, time.UTC)
	if _, err := f.db.ImportManga(ctx, f.alice, manga.SourceID, ImportManga{
		Info: model.MangaInfo{URL: manga.URL, Title: manga.Title},
		Chapters: []ImportChapter{
			{Info: model.ChapterInfo{URL: "fiction/1"}, LastReadAt: at, ReadDuration: huge},
			{Info: model.ChapterInfo{URL: "fiction/2"}, LastReadAt: at, ReadDuration: huge},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordReading(ctx, f.alice, []ReadSession{{Chapter: f.chapters[0], StartedAt: at.Add(time.Hour), Duration: time.Minute}}); err != nil {
		t.Fatal(err)
	}
	const most = time.Duration(math.MaxInt64)
	s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 1})
	if err != nil {
		t.Fatal(err)
	}
	if s.Duration != most || len(s.Days) != 1 || s.Days[0].Duration != most ||
		len(s.TopManga) != 1 || s.TopManga[0].Duration != most {
		t.Fatalf("stats = %v, days %+v, top %+v; want saturated totals", s.Duration, s.Days, s.TopManga)
	}
	s, err = f.db.Stats(ctx, f.alice, StatsQuery{Top: 1, GroupByWork: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.TopWorks) != 1 || s.TopWorks[0].Duration != most {
		t.Fatalf("top works = %+v", s.TopWorks)
	}
	exp, err := f.db.ExportUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range exp.Manga {
		for _, c := range m.Chapters {
			if c.ReadDuration < huge {
				t.Fatalf("exported chapter %s duration = %v, want at least %v", c.URL, c.ReadDuration, huge)
			}
		}
	}
}
