package client_test

import (
	"context"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func TestReadingStatsOverAPI(t *testing.T) {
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
	if _, err := c.RecordReading(ctx); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("no sessions: %v", err)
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
