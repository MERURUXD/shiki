package client_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func TestReadingStatsOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if j := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	d := must[api.MangaDetail](t)(c.Manga(ctx, lib.Entries[0].Manga.ID))
	start := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	session := api.ReadingSession{ChapterID: d.Chapters[0].ID, StartedAt: start, DurationMs: 90_000}
	if n, err := c.RecordReading(ctx, session, api.ReadingSession{ChapterID: 999_999, StartedAt: start}); err != nil || n != 1 {
		t.Fatalf("record = %d, %v", n, err)
	}
	if _, err := c.RecordReading(ctx, api.ReadingSession{ChapterID: d.Chapters[0].ID, StartedAt: time.Now().Add(time.Hour)}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("future session: %v", err)
	}
	if n, err := c.RecordReading(ctx); err != nil || n != 0 {
		t.Fatalf("no sessions: %d, %v", n, err)
	}

	st := must[api.Stats](t)(c.Stats(ctx, client.StatsQuery{Since: start.Add(-time.Hour), UTCOffset: 8 * time.Hour}))
	if st.DurationMs != 90_000 || st.Sessions != 1 || len(st.Days) != 1 || st.Days[0].Date != "2026-11-30" ||
		len(st.TopManga) != 1 || st.TopManga[0].Manga.ID != d.Manga.ID || st.Library.Manga != 2 || st.Library.Chapters != 6 || st.Library.Read != 2 {
		t.Fatalf("stats = %+v", st)
	}
	if _, err := c.Stats(ctx, client.StatsQuery{UTCOffset: 20 * time.Hour}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bad offset: %v", err)
	}
}

func TestReadingSessionDetailsOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if j := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	d := must[api.MangaDetail](t)(c.Manga(ctx, lib.Entries[0].Manga.ID))
	chapter, other := d.Chapters[0].ID, d.Chapters[1].ID
	start := time.Date(2026, 11, 29, 23, 59, 0, 500_000_000, time.UTC)
	completed := start.Add(2 * time.Minute)
	reread := start.Add(5 * time.Minute)
	legacy := api.ReadingSession{ChapterID: chapter, StartedAt: start, DurationMs: 30_000}
	report := func(reports ...api.ReadingSession) {
		t.Helper()
		if n, err := c.RecordReading(ctx, reports...); err != nil || n != 0 {
			t.Fatalf("record = %d, %v", n, err)
		}
	}

	report(legacy)
	checkpoint := legacy
	checkpoint.SessionID = "visit-a"
	checkpoint.PageCount = new(100)
	checkpoint.Pages = &[]api.PageRange{{Start: 60, End: 66}, {Start: 0, End: 2}}
	report(checkpoint)
	final := checkpoint
	final.EndedAt = new(start.Add(4 * time.Minute))
	final.CompletedAt = &completed
	final.DurationMs = 90_000
	final.Pages = &[]api.PageRange{{Start: 64, End: 70}}
	report(final, checkpoint, final)
	report(
		api.ReadingSession{SessionID: "visit-b", ChapterID: chapter, StartedAt: start, DurationMs: 25_000,
			Pages: &[]api.PageRange{{Start: 65, End: 67}}},
		api.ReadingSession{SessionID: "visit-c", ChapterID: chapter, StartedAt: reread, DurationMs: 10_000,
			CompletedAt: new(reread.Add(15 * time.Second)), Pages: &[]api.PageRange{{Start: 0, End: 1}}},
		api.ReadingSession{SessionID: "visit-d", ChapterID: other, StartedAt: reread, Pages: &[]api.PageRange{{Start: 0, End: 1}}},
		api.ReadingSession{SessionID: "visit-e", ChapterID: other, StartedAt: reread, Pages: &[]api.PageRange{}},
	)
	// An old client cannot disambiguate the two visits at this start time.
	report(legacy)
	_, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{chapter, other}, Read: new(true), ReadAt: new(reread)})
	if err != nil {
		t.Fatal(err)
	}

	q := client.ReadingQuery{Since: start, MangaID: d.Manga.ID, ChapterID: chapter, Limit: 1}
	for _, id := range []string{"visit-c", "visit-b", "visit-a"} {
		page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q))
		if len(page.Entries) != 1 || page.Entries[0].SessionID != id || page.Entries[0].MangaID != d.Manga.ID {
			t.Fatalf("page for %s = %+v", id, page)
		}
		row := page.Entries[0]
		if id == "visit-a" && (row.DurationMs != 90_000 || row.EndedAt == nil || !row.EndedAt.Equal(*final.EndedAt) ||
			row.CompletedAt == nil || !row.CompletedAt.Equal(completed) || row.PageCount == nil || *row.PageCount != 100 ||
			row.Pages == nil || !slices.Equal(*row.Pages, []api.PageRange{{Start: 0, End: 2}, {Start: 60, End: 70}})) {
			t.Fatalf("merged record = %+v", row)
		}
		if (page.Next == "") != (id == "visit-a") {
			t.Fatalf("cursor for %s = %q", id, page.Next)
		}
		q.Cursor = page.Next
	}
	q.Since, q.Limit = start.Add(time.Nanosecond), 10
	if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q)); len(page.Entries) != 1 || page.Entries[0].SessionID != "visit-c" {
		t.Fatalf("subsecond lower bound = %+v", page)
	}
	q.Since, q.Until = start, start.Add(time.Nanosecond)
	if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q)); len(page.Entries) != 2 || page.Next != "" {
		t.Fatalf("subsecond upper bound = %+v", page)
	}

	qStats := client.StatsQuery{Since: start, MangaID: d.Manga.ID, ChapterID: chapter}
	stats := must[api.Stats](t)(c.Stats(ctx, qStats))
	want := api.ReadingTotals{
		ReadingActivity: api.ReadingActivity{ReportedSessions: 3, SessionsWithPages: 3, PagesRead: 15, Completions: 2},
		UniquePages:     12,
	}
	if stats.Reading.FirstCompletedAt == nil || !stats.Reading.FirstCompletedAt.Equal(completed) {
		t.Fatalf("first completion = %v", stats.Reading.FirstCompletedAt)
	}
	if stats.Reading.ReadingActivity != want.ReadingActivity || stats.Reading.UniquePages != want.UniquePages ||
		stats.DurationMs != 125_000 || len(stats.TopManga) != 1 ||
		stats.TopManga[0].DurationMs != 125_000 || len(stats.Days) != 2 {
		t.Fatalf("chapter stats = %+v", stats)
	}
	day1 := api.ReadingActivity{ReportedSessions: 2, SessionsWithPages: 2, PagesRead: 14}
	day2 := api.ReadingActivity{ReportedSessions: 1, SessionsWithPages: 1, PagesRead: 1, Completions: 2}
	if stats.Days[0].Date != "2026-11-29" || stats.Days[0].Reading != day1 ||
		stats.Days[1].Date != "2026-11-30" || stats.Days[1].Reading != day2 {
		t.Fatalf("daily reading = %+v", stats.Days)
	}
	qStats.Until = start.Add(time.Nanosecond)
	stats = must[api.Stats](t)(c.Stats(ctx, qStats))
	if stats.Reading.ReadingActivity != day1 || stats.DurationMs != 115_000 {
		t.Fatalf("subsecond stats upper bound = %+v", stats)
	}
	qStats.Since, qStats.Until = completed, reread
	stats = must[api.Stats](t)(c.Stats(ctx, qStats))
	if stats.Reading.ReadingActivity != (api.ReadingActivity{Completions: 1}) || stats.Reading.UniquePages != 0 ||
		len(stats.Days) != 1 || stats.Days[0].Date != "2026-11-30" {
		t.Fatalf("completion-only window = %+v", stats)
	}
	qStats.Since, qStats.Until, qStats.ChapterID = start, time.Time{}, 0
	stats = must[api.Stats](t)(c.Stats(ctx, qStats))
	if stats.Reading.UniquePages != 13 || stats.Reading.PagesRead != 16 ||
		stats.Reading.Completions != 2 || stats.Reading.SessionsWithPages != 5 {
		t.Fatalf("manga reading = %+v", stats.Reading)
	}

	if n := must[int](t)(c.DeleteHistory(ctx, api.HistoryDelete{ChapterIDs: []int64{chapter}})); n != 1 {
		t.Fatalf("clear history = %d", n)
	}
	q.Since, q.Until = start, time.Time{}
	if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q)); len(page.Entries) != 0 {
		t.Fatalf("cleared sessions = %+v", page)
	}
	stats = must[api.Stats](t)(c.Stats(ctx, qStats))
	if stats.Reading.Completions != 0 || stats.Reading.UniquePages != 1 || stats.Library.Read < 2 {
		t.Fatalf("stats after clearing chapter history = %+v", stats)
	}
}

func TestReadingSessionValidationOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	start := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	for _, tc := range []struct {
		name    string
		session api.ReadingSession
	}{
		{"duration overflow", api.ReadingSession{DurationMs: 1 << 58}},
		{"active time exceeds elapsed time", api.ReadingSession{SessionID: "test", DurationMs: 3000, EndedAt: new(start.Add(time.Second))}},
		{"completion after end", api.ReadingSession{SessionID: "test", EndedAt: &start, CompletedAt: new(start.Add(time.Second))}},
		{"page beyond snapshot", api.ReadingSession{SessionID: "test", PageCount: new(2), Pages: &[]api.PageRange{{Start: 2, End: 3}}}},
		{"details with no ID", api.ReadingSession{Pages: &[]api.PageRange{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.session.StartedAt = start
			if _, err := c.RecordReading(ctx, tc.session); !client.IsCode(err, api.CodeInvalid) {
				t.Fatalf("invalid report: %v", err)
			}
		})
	}
}
