package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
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

func TestStatsChaptersReadFiltersUnread(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	alice, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "fiction-stats", Kind: "plugin", Name: "Fiction"})
	if err != nil {
		t.Fatal(err)
	}

	addManga := func(url, title string, chNames ...string) (model.MangaID, []model.ChapterID) {
		t.Helper()
		chs := make([]ImportChapter, len(chNames))
		for i, name := range chNames {
			chs[i] = ImportChapter{
				Info: model.ChapterInfo{
					URL:         url + "/" + name,
					Name:        name,
					Number:      float64(i + 1),
					SourceOrder: len(chNames) - 1 - i,
				},
			}
		}
		mid, err := db.ImportManga(ctx, alice.ID, src, ImportManga{
			Info:      model.MangaInfo{URL: url, Title: title},
			InLibrary: true,
			Chapters:  chs,
		})
		if err != nil {
			t.Fatal(err)
		}
		list, err := db.Chapters(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		byURL := make(map[string]model.ChapterID, len(list))
		for _, c := range list {
			byURL[c.URL] = c.ID
		}
		ids := make([]model.ChapterID, len(chNames))
		for i, name := range chNames {
			ids[i] = byURL[url+"/"+name]
		}
		return mid, ids
	}

	mangaA, chsA := addManga("/work-a", "Work A", "a1", "a2", "a3")
	mangaB, chsB := addManga("/work-b", "Work B", "b1", "b2")
	mangaC, chsC := addManga("/solo-c", "Solo C", "c1")
	chA1, chA2, chA3 := chsA[0], chsA[1], chsA[2]
	chB1, chB2 := chsB[0], chsB[1]
	chC1 := chsC[0]

	work, _, err := db.SaveWork(ctx, alice.ID, 0, 0, mangaA, []model.MangaID{mangaA, mangaB})
	if err != nil {
		t.Fatal(err)
	}

	dayPreviewA := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	dayPreviewB := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	dayPreviewC := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	dayReverted := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	dayReadA := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC) // 2026-11-30 06:00 at UTC+8
	dayReadB := time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC) // 2026-11-30 07:00 at UTC+8

	// 1. Previewed but unread chapters (read = 0, last_read_at set, no read_event).
	for _, tc := range []struct {
		ch   model.ChapterID
		page int
		at   time.Time
	}{
		{chA1, 3, dayPreviewA},
		{chB1, 2, dayPreviewB},
		{chC1, 1, dayPreviewC},
	} {
		if err := db.PatchChapterStates(ctx, alice.ID, []model.ChapterID{tc.ch}, StatePatch{
			LastPage: ptr(tc.page),
			ReadAt:   tc.at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Chapter marked read then reverted to unread (read = 0, last_read_at preserved).
	if err := db.PatchChapterStates(ctx, alice.ID, []model.ChapterID{chA2}, StatePatch{
		Read:   ptr(true),
		ReadAt: dayReverted,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PatchChapterStates(ctx, alice.ID, []model.ChapterID{chA2}, StatePatch{
		Read: ptr(false),
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Truly read chapters (read = 1) crossing UTC midnight into next local day at UTC+8.
	if err := db.PatchChapterStates(ctx, alice.ID, []model.ChapterID{chA3}, StatePatch{
		Read:   ptr(true),
		ReadAt: dayReadA,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PatchChapterStates(ctx, alice.ID, []model.ChapterID{chB2}, StatePatch{
		Read:   ptr(true),
		ReadAt: dayReadB,
	}); err != nil {
		t.Fatal(err)
	}

	// Record reading sessions: reverted chapter has duration without completion;
	// read chapters have duration and completions.
	if skipped, err := db.RecordReading(ctx, alice.ID, []ReadSession{
		{SessionID: "sess-a2", Chapter: chA2, StartedAt: dayReverted, Duration: 4 * time.Minute},
		{SessionID: "sess-a3", Chapter: chA3, StartedAt: dayReadA, Duration: 6 * time.Minute, CompletedAt: dayReadA},
		{SessionID: "sess-b2", Chapter: chB2, StartedAt: dayReadB, Duration: 5 * time.Minute, CompletedAt: dayReadB},
	}); err != nil || skipped != 0 {
		t.Fatalf("RecordReading = %d, %v", skipped, err)
	}

	const utcPlus8 = 8 * time.Hour

	t.Run("global utc+8", func(t *testing.T) {
		for _, groupByWork := range []bool{false, true} {
			s, err := db.Stats(ctx, alice.ID, StatsQuery{Top: 5, GroupByWork: groupByWork, Offset: utcPlus8})
			if err != nil {
				t.Fatal(err)
			}
			if s.ChaptersRead != 2 || s.Library.Read != 2 || s.Reading.Completions != 2 || s.Duration != 15*time.Minute {
				t.Fatalf("groupByWork=%v totals = %+v, want chaptersRead=2 libraryRead=2 completions=2 duration=15m", groupByWork, s)
			}
			wantDays := []DayStats{
				{
					Date:         "2026-11-29",
					Duration:     4 * time.Minute,
					ChaptersRead: 0,
					Reading:      ReadingActivity{ReportedSessions: 1},
				},
				{
					Date:         "2026-11-30",
					Duration:     11 * time.Minute,
					ChaptersRead: 2,
					Reading:      ReadingActivity{ReportedSessions: 2, Completions: 2},
				},
			}
			if len(s.Days) != len(wantDays) || s.Days[0] != wantDays[0] || s.Days[1] != wantDays[1] {
				t.Fatalf("groupByWork=%v days = %+v, want %+v", groupByWork, s.Days, wantDays)
			}
		}
	})

	t.Run("global utc0 timezone bucketing", func(t *testing.T) {
		s, err := db.Stats(ctx, alice.ID, StatsQuery{Top: 5})
		if err != nil {
			t.Fatal(err)
		}
		if s.ChaptersRead != 2 || s.Library.Read != 2 || s.Reading.Completions != 2 {
			t.Fatalf("totals = %+v", s)
		}
		wantDays := []DayStats{
			{
				Date:         "2026-11-29",
				Duration:     15 * time.Minute,
				ChaptersRead: 2,
				Reading:      ReadingActivity{ReportedSessions: 3, Completions: 2},
			},
		}
		if len(s.Days) != 1 || s.Days[0] != wantDays[0] {
			t.Fatalf("days = %+v, want %+v", s.Days, wantDays)
		}
	})

	t.Run("single manga", func(t *testing.T) {
		s, err := db.Stats(ctx, alice.ID, StatsQuery{Manga: mangaA, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		if s.ChaptersRead != 1 || s.Reading.Completions != 1 || s.Duration != 10*time.Minute {
			t.Fatalf("mangaA totals = %+v", s)
		}
		wantDays := []DayStats{
			{
				Date:         "2026-11-29",
				Duration:     4 * time.Minute,
				ChaptersRead: 0,
				Reading:      ReadingActivity{ReportedSessions: 1},
			},
			{
				Date:         "2026-11-30",
				Duration:     6 * time.Minute,
				ChaptersRead: 1,
				Reading:      ReadingActivity{ReportedSessions: 1, Completions: 1},
			},
		}
		if len(s.Days) != len(wantDays) || s.Days[0] != wantDays[0] || s.Days[1] != wantDays[1] {
			t.Fatalf("mangaA days = %+v, want %+v", s.Days, wantDays)
		}

		soloStats, err := db.Stats(ctx, alice.ID, StatsQuery{Manga: mangaC, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		if soloStats.ChaptersRead != 0 || soloStats.Duration != 0 || len(soloStats.Days) != 0 {
			t.Fatalf("mangaC stats = %+v, want 0 chaptersRead and empty days", soloStats)
		}
	})

	t.Run("work scope", func(t *testing.T) {
		s, err := db.Stats(ctx, alice.ID, StatsQuery{Work: work.ID, Top: 5, GroupByWork: true, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		if s.ChaptersRead != 2 || s.Reading.Completions != 2 || s.Duration != 15*time.Minute {
			t.Fatalf("work totals = %+v", s)
		}
		wantDays := []DayStats{
			{
				Date:         "2026-11-29",
				Duration:     4 * time.Minute,
				ChaptersRead: 0,
				Reading:      ReadingActivity{ReportedSessions: 1},
			},
			{
				Date:         "2026-11-30",
				Duration:     11 * time.Minute,
				ChaptersRead: 2,
				Reading:      ReadingActivity{ReportedSessions: 2, Completions: 2},
			},
		}
		if len(s.Days) != len(wantDays) || s.Days[0] != wantDays[0] || s.Days[1] != wantDays[1] {
			t.Fatalf("work days = %+v, want %+v", s.Days, wantDays)
		}
	})

	t.Run("single chapter", func(t *testing.T) {
		previewStats, err := db.Stats(ctx, alice.ID, StatsQuery{Chapter: chA1, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		if previewStats.ChaptersRead != 0 || len(previewStats.Days) != 0 {
			t.Fatalf("preview chapter stats = %+v, want 0 chaptersRead and empty days", previewStats)
		}

		revertedStats, err := db.Stats(ctx, alice.ID, StatsQuery{Chapter: chA2, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		wantRevertedDay := DayStats{
			Date:         "2026-11-29",
			Duration:     4 * time.Minute,
			ChaptersRead: 0,
			Reading:      ReadingActivity{ReportedSessions: 1},
		}
		if revertedStats.ChaptersRead != 0 || revertedStats.Duration != 4*time.Minute ||
			len(revertedStats.Days) != 1 || revertedStats.Days[0] != wantRevertedDay {
			t.Fatalf("reverted chapter stats = %+v, want chaptersRead=0 and day %+v", revertedStats, wantRevertedDay)
		}

		readStats, err := db.Stats(ctx, alice.ID, StatsQuery{Chapter: chA3, Offset: utcPlus8})
		if err != nil {
			t.Fatal(err)
		}
		wantReadDay := DayStats{
			Date:         "2026-11-30",
			Duration:     6 * time.Minute,
			ChaptersRead: 1,
			Reading:      ReadingActivity{ReportedSessions: 1, Completions: 1},
		}
		if readStats.ChaptersRead != 1 || readStats.Duration != 6*time.Minute ||
			len(readStats.Days) != 1 || readStats.Days[0] != wantReadDay {
			t.Fatalf("read chapter stats = %+v, want chaptersRead=1 and day %+v", readStats, wantReadDay)
		}
	})

	// Reading history and last_read_at on reverted/previewed chapters remain intact.
	statesA, err := db.ChapterStates(ctx, alice.ID, mangaA)
	if err != nil {
		t.Fatal(err)
	}
	if statesA[chA2].Read || !statesA[chA2].LastReadAt.Equal(dayReverted) {
		t.Fatalf("reverted chapter state = %+v, want read=false and preserved last_read_at", statesA[chA2])
	}
	if statesA[chA1].Read || !statesA[chA1].LastReadAt.Equal(dayPreviewA) {
		t.Fatalf("preview chapter state = %+v, want read=false and preserved last_read_at", statesA[chA1])
	}
}

func TestStatsNullableDateBuckets(t *testing.T) {
	ctx := t.Context()

	t.Run("historical out-of-range read_event", func(t *testing.T) {
		f := newFixture(t)
		manga, err := f.db.Manga(ctx, f.manga)
		if err != nil {
			t.Fatal(err)
		}
		second, err := f.db.AddBrowsedManga(ctx, manga.SourceID, []model.MangaInfo{{URL: "/second", Title: "Second"}})
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, f.manga, []model.MangaID{f.manga, second[0].ID})
		if err != nil {
			t.Fatal(err)
		}
		// Migration 0030 preserves out-of-range imported read_event rows so total
		// reading duration is not lost.
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, ?, ?, 1)`,
			f.alice, f.chapters[0], int64(253402300800000), int64(60_000)); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"utc0 top0", StatsQuery{}},
			{"utc0 top5", StatsQuery{Top: 5}},
			{"utc0 top5 work", StatsQuery{Top: 5, GroupByWork: true}},
			{"utc+8 top0", StatsQuery{Offset: 8 * time.Hour}},
			{"utc+8 top5", StatsQuery{Top: 5, Offset: 8 * time.Hour}},
			{"utc+8 top5 work", StatsQuery{Top: 5, Offset: 8 * time.Hour, GroupByWork: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, err := f.db.Stats(ctx, f.alice, tc.q)
				if err != nil {
					t.Fatalf("Stats(%+v) error: %v", tc.q, err)
				}
				if s.Duration != time.Minute || s.Sessions != 1 || s.Reading.ReportedSessions != 0 {
					t.Fatalf("totals = %+v, want 1m / 1 session / 0 reported", s)
				}
				if len(s.Days) != 0 {
					t.Fatalf("days = %+v, want empty (no blank or fake 9999-12-31 bucket)", s.Days)
				}
				if tc.q.Top > 0 {
					if tc.q.GroupByWork {
						if len(s.TopWorks) != 1 || s.TopWorks[0].Work != work.ID || s.TopWorks[0].Duration != time.Minute {
							t.Fatalf("top works = %+v, want work %d with 1m", s.TopWorks, work.ID)
						}
					} else {
						if len(s.TopManga) != 1 || s.TopManga[0].Manga.ID != f.manga || s.TopManga[0].Duration != time.Minute {
							t.Fatalf("top manga = %+v, want manga %d with 1m", s.TopManga, f.manga)
						}
					}
				}
			})
		}
	})

	t.Run("max boundary timestamps with positive and negative offsets", func(t *testing.T) {
		f := newFixture(t)
		maxAt := time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC)
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{
			Read:   ptr(true),
			ReadAt: maxAt,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported, session_id, completed_at, pages)
			 VALUES (?, ?, ?, ?, 0, 'max-boundary', ?, '[{"start":0,"end":5},{"start":5,"end":8}]')`,
			f.alice, f.chapters[0], maxMillis, int64(30_000), maxMillis); err != nil {
			t.Fatal(err)
		}

		for _, offset := range []time.Duration{8 * time.Hour, 14 * time.Hour} {
			s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5, Offset: offset})
			if err != nil {
				t.Fatalf("Stats(+%v) error: %v", offset, err)
			}
			if s.Duration != 30*time.Second || s.Sessions != 1 || s.Reading.ReportedSessions != 1 {
				t.Fatalf("reading totals (+%v) = %+v", offset, s)
			}
			if s.ChaptersRead != 1 || s.Reading.Completions != 1 || !s.FirstCompletedAt.Equal(maxAt) {
				t.Fatalf("completion totals (+%v) = chapters:%d completions:%d first:%v", offset, s.ChaptersRead, s.Reading.Completions, s.FirstCompletedAt)
			}
			if s.Reading.SessionsWithPages != 1 || s.Reading.PagesRead != 8 || s.UniquePages != 8 {
				t.Fatalf("page totals (+%v) = %+v unique=%d", offset, s.Reading, s.UniquePages)
			}
			if len(s.Days) != 0 {
				t.Fatalf("days (+%v) = %+v, want empty", offset, s.Days)
			}
		}

		// Negative offset keeps 9999-12-31T23:59:59.999Z within 9999-12-31.
		s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5, Offset: -8 * time.Hour})
		if err != nil {
			t.Fatalf("Stats(-8h) error: %v", err)
		}
		if s.ChaptersRead != 1 || s.Reading.Completions != 1 || s.Reading.PagesRead != 8 || s.UniquePages != 8 {
			t.Fatalf("totals (-8h) = %+v", s)
		}
		wantDay := DayStats{
			Date:         "9999-12-31",
			Duration:     30 * time.Second,
			ChaptersRead: 1,
			Reading: ReadingActivity{
				ReportedSessions:  1,
				SessionsWithPages: 1,
				PagesRead:         8,
				Completions:       1,
			},
		}
		if len(s.Days) != 1 || s.Days[0] != wantDay {
			t.Fatalf("days (-8h) = %+v, want [%+v]", s.Days, wantDay)
		}
	})

	t.Run("min boundary timestamps with negative offset", func(t *testing.T) {
		f := newFixture(t)
		// SQLite date() returns NULL before Julian day 0 (-4713-11-24).
		const belowSQLiteMin int64 = -210866803200000 // -4713-11-24T00:00:00Z
		minAt := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at) VALUES (?, ?, 1, ?, 100)`,
			f.alice, f.chapters[0], belowSQLiteMin); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported, session_id, completed_at, pages)
			 VALUES (?, ?, ?, ?, 0, 'min-boundary', ?, '[{"start":0,"end":4}]')`,
			f.alice, f.chapters[0], belowSQLiteMin, int64(45_000), belowSQLiteMin); err != nil {
			t.Fatal(err)
		}

		s, err := f.db.Stats(ctx, f.alice, StatsQuery{Since: time.UnixMilli(belowSQLiteMin).UTC(), Top: 5, Offset: -8 * time.Hour})
		if err != nil {
			t.Fatalf("Stats(min -8h) error: %v", err)
		}
		if s.Duration != 45*time.Second || s.Sessions != 1 || s.ChaptersRead != 1 ||
			s.Reading.Completions != 1 || !s.FirstCompletedAt.Equal(minAt) ||
			s.Reading.SessionsWithPages != 1 || s.Reading.PagesRead != 4 || s.UniquePages != 4 {
			t.Fatalf("min -8h totals = %+v", s)
		}
		if len(s.Days) != 0 {
			t.Fatalf("min -8h days = %+v, want empty", s.Days)
		}
	})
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

// TestStatsQueriesMatchReference: the library is counted in one pass and the
// period's counted events are materialized once; both give what the queries
// that scanned the library twice and summed each imported event's local
// sessions at every use of its duration gave, for every user and scope.
func TestStatsQueriesMatchReference(t *testing.T) {
	const refLibrary = `WITH lib AS (
			SELECT c.manga_id, c.id, coalesce(st.read, 0) AS read,
				EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done') AS downloaded
			FROM library_entry e
			JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
			LEFT JOIN chapter_state st ON st.user_id = e.user_id AND st.chapter_id = c.id
			WHERE e.user_id = ?1)
		SELECT (SELECT count(*) FROM library_entry WHERE user_id = ?1),
			(SELECT count(*) FROM (SELECT manga_id FROM lib GROUP BY manga_id HAVING min(read) = 1)),
			count(*), coalesce(sum(read), 0), coalesce(sum(downloaded), 0)
		FROM lib`
	refDays := func(scope string) string {
		return `SELECT date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
			total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
			FROM counted_read_event WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3
			AND (imported = 0 OR duration_ms > 0)` + scope + ` GROUP BY day`
	}
	refRank := func(scope string, groupByWork bool) string {
		byManga := `SELECT c.manga_id, total(e.duration_ms) AS ms FROM counted_read_event e JOIN chapter c ON c.id = e.chapter_id
			WHERE e.user_id = ?1 AND e.read_at >= ?2 AND e.read_at < ?3` + scope + `
			GROUP BY c.manga_id`
		if !groupByWork {
			return `SELECT ` + mangaColumns + `, t.ms, 0 FROM (` + byManga + `
				HAVING ms > 0 ORDER BY ms DESC, c.manga_id LIMIT ?4) t
				JOIN manga m ON m.id = t.manga_id ORDER BY t.ms DESC, m.id`
		}
		return `WITH ranked AS (
			SELECT wm.work_id, CASE WHEN wm.work_id IS NULL THEN t.manga_id END AS standalone_id, total(t.ms) AS ms
			FROM (` + byManga + `) t
			LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = t.manga_id
			GROUP BY wm.work_id, standalone_id HAVING total(t.ms) > 0
			ORDER BY ms DESC, wm.work_id, standalone_id LIMIT ?4)
		SELECT ` + mangaColumns + `, r.ms, coalesce(r.work_id, 0)
		FROM ranked r
		LEFT JOIN work_member p ON p.user_id = ?1 AND p.work_id = r.work_id AND p.is_primary = 1
		JOIN manga m ON m.id = coalesce(p.manga_id, r.standalone_id)
		ORDER BY r.ms DESC, r.work_id, r.standalone_id`
	}
	ctx := t.Context()
	all := func(db *DB, q string, args ...any) string {
		t.Helper()
		rows, err := db.r.QueryContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(vals...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, "\n")
	}
	for seed := range uint64(4) {
		db := openTest(t)
		users := exportFixture(t, db, seed)
		// Local sessions before an imported total are taken off it; some
		// add up to more than the total, which leaves it no time.
		if _, err := db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms)
			SELECT user_id, chapter_id, read_at - 1000 * (chapter_id % 4), duration_ms * (chapter_id % 3) / 2
			FROM read_event WHERE imported = 1 AND chapter_id % 4 > 0`); err != nil {
			t.Fatal(err)
		}
		var work model.WorkID
		var chapter model.ChapterID
		if err := db.r.QueryRowContext(ctx, `SELECT (SELECT id FROM work WHERE user_id = ?1),
			(SELECT max(chapter_id) FROM read_event WHERE user_id = ?1 AND imported = 1)`, users[0]).Scan(&work, &chapter); err != nil {
			t.Fatal(err)
		}
		for _, uid := range users {
			if got, want := all(db, libraryStatsQuery, uid), all(db, refLibrary, uid); got != want {
				t.Errorf("seed %d user %d library = %s, want %s", seed, uid, got, want)
			}
			for _, q := range []StatsQuery{
				{},
				{Since: time.UnixMilli(1_700_500_000_000), Until: time.UnixMilli(1_703_000_000_000)},
				{Manga: 3}, {Chapter: chapter}, {Work: work},
			} {
				scope, args := workChapterScope(q.Work, []any{uid, readingBound(q.Since), int64(1 << 62), int64(8 * time.Hour / time.Millisecond)})
				if !q.Until.IsZero() {
					args[2] = readingBound(q.Until)
				}
				if q.Manga != 0 {
					args = append(args, q.Manga)
					scope += fmt.Sprintf(" AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?%d)", len(args))
				}
				if q.Chapter != 0 {
					args = append(args, q.Chapter)
					scope += fmt.Sprintf(" AND chapter_id = ?%d", len(args))
				}
				if got, want := all(db, readingDaysQuery(scope), args...), all(db, refDays(scope), args...); got != want {
					t.Errorf("seed %d user %d %+v days = %s, want %s", seed, uid, q, got, want)
				}
				rankArgs := append(append([]any{}, args[:3]...), 5)
				rankArgs = append(rankArgs, args[4:]...)
				combinedArgs := append(append([]any{}, args...), 5)
				for _, byWork := range []bool{false, true} {
					wantDays := all(db, refDays(scope), args...)
					wantRank := all(db, refRank(scope, byWork), rankArgs...)
					rows, err := db.r.QueryContext(ctx, readingDaysAndRankQuery(scope, byWork, len(combinedArgs)), combinedArgs...)
					if err != nil {
						t.Fatal(err)
					}
					var gotDayRows []string
					var ranked []rankedEntry
					for rows.Next() {
						var kind int
						var d string
						var ms float64
						var a, b int64
						if err := rows.Scan(&kind, &d, &ms, &a, &b); err != nil {
							rows.Close()
							t.Fatal(err)
						}
						if kind == 0 {
							gotDayRows = append(gotDayRows, fmt.Sprint(d, ms, a, b))
						} else {
							ranked = append(ranked, rankedEntry{mangaID: model.MangaID(a), workID: model.WorkID(b), ms: ms})
						}
					}
					rows.Close()
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					if gotDays := strings.Join(gotDayRows, "\n"); gotDays != wantDays {
						t.Errorf("seed %d user %d %+v by work %v: combined days = %s, want %s", seed, uid, q, byWork, gotDays, wantDays)
					}
					var gotStats Stats
					if err := db.readTx(ctx, func(tx *sql.Tx) error {
						return gotStats.hydrateRanked(ctx, tx, ranked, byWork)
					}); err != nil {
						t.Fatal(err)
					}
					var wantTop []WorkTime
					refRows, err := db.r.QueryContext(ctx, refRank(scope, byWork), rankArgs...)
					if err != nil {
						t.Fatal(err)
					}
					for refRows.Next() {
						var wt WorkTime
						var ms float64
						sc := mangaScan{m: &wt.Manga}
						if err := refRows.Scan(append(sc.dest(), &ms, &wt.Work)...); err != nil {
							refRows.Close()
							t.Fatal(err)
						}
						if err := sc.finish(); err != nil {
							refRows.Close()
							t.Fatal(err)
						}
						wt.Duration = millisDuration(ms)
						wantTop = append(wantTop, wt)
					}
					refRows.Close()
					if err := refRows.Err(); err != nil {
						t.Fatal(err)
					}
					if byWork {
						if fmt.Sprint(gotStats.TopWorks) != fmt.Sprint(wantTop) {
							t.Errorf("seed %d user %d %+v by work true: top = %+v, want %+v (raw ref: %s)", seed, uid, q, gotStats.TopWorks, wantTop, wantRank)
						}
					} else {
						var wantManga []MangaTime
						for _, wt := range wantTop {
							wantManga = append(wantManga, wt.MangaTime)
						}
						if fmt.Sprint(gotStats.TopManga) != fmt.Sprint(wantManga) {
							t.Errorf("seed %d user %d %+v by work false: top = %+v, want %+v (raw ref: %s)", seed, uid, q, gotStats.TopManga, wantManga, wantRank)
						}
					}
				}
			}
		}
	}
}

func BenchmarkReadingStats(b *testing.B) {
	ctx := context.Background()
	setup := func(b *testing.B, mangaCount, chaptersPerManga, readPerManga int, withWorks bool) (*DB, model.UserID) {
		b.Helper()
		db, err := Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = db.Close() })
		u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
		if err != nil {
			b.Fatal(err)
		}
		if mangaCount == 0 {
			return db, u.ID
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "bench-src", Kind: "plugin", Name: "Bench"})
		if err != nil {
			b.Fatal(err)
		}
		base := time.UnixMilli(1_700_000_000_000).UTC()
		mangaIDs := make([]model.MangaID, 0, mangaCount)
		for i := range mangaCount {
			mURL := "/comic/" + strconv.Itoa(i)
			chs := make([]ImportChapter, chaptersPerManga)
			for j := range chaptersPerManga {
				ch := ImportChapter{
					Info: model.ChapterInfo{
						URL:         mURL + "/" + strconv.Itoa(j),
						Name:        strconv.Itoa(j),
						Number:      float64(j),
						SourceOrder: chaptersPerManga - 1 - j,
					},
				}
				if j < readPerManga {
					ch.Read = true
					ch.LastReadAt = base.Add(time.Duration(i*readPerManga+j) * time.Minute)
					ch.ReadDuration = time.Duration(1+j%5) * time.Minute
				}
				chs[j] = ch
			}
			mid, err := db.ImportManga(ctx, u.ID, src, ImportManga{
				Info:      model.MangaInfo{URL: mURL, Title: "M" + strconv.Itoa(i)},
				InLibrary: true,
				Chapters:  chs,
			})
			if err != nil {
				b.Fatal(err)
			}
			mangaIDs = append(mangaIDs, mid)
		}
		if withWorks {
			for i := 0; i+1 < len(mangaIDs); i += 4 {
				if _, _, err := db.SaveWork(ctx, u.ID, 0, 0, mangaIDs[i], []model.MangaID{mangaIDs[i], mangaIDs[i+1]}); err != nil {
					b.Fatal(err)
				}
			}
		}
		return db, u.ID
	}

	b.Run("empty", func(b *testing.B) {
		db, uid := setup(b, 0, 0, 0, false)
		b.ResetTimer()
		for range b.N {
			if _, err := db.Stats(ctx, uid, StatsQuery{Top: 10}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("typical", func(b *testing.B) {
		db, uid := setup(b, 50, 20, 10, true)
		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"top10", StatsQuery{Top: 10}},
			{"top10-work", StatsQuery{Top: 10, GroupByWork: true}},
			{"top0", StatsQuery{Top: 0}},
		} {
			b.Run(tc.name, func(b *testing.B) {
				b.ResetTimer()
				for range b.N {
					if _, err := db.Stats(ctx, uid, tc.q); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})

	b.Run("stress", func(b *testing.B) {
		db, uid := setup(b, 500, 100, 50, true)
		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"top10", StatsQuery{Top: 10}},
			{"top10-work", StatsQuery{Top: 10, GroupByWork: true}},
		} {
			b.Run(tc.name, func(b *testing.B) {
				b.ResetTimer()
				for range b.N {
					if _, err := db.Stats(ctx, uid, tc.q); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})
}
