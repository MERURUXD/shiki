package client_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

func TestWorkReadingOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 7 {
		t.Fatalf("work activity API level = %d", info.APILevel)
	}
	start := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	backup := &mihon.Backup{
		Sources: []mihon.Source{{Name: "Fictional A", SourceID: 42}, {Name: "Fictional B", SourceID: 43}},
		Manga: []mihon.Manga{
			{Source: 42, URL: "/solo", Title: "Solo", Favorite: true,
				Chapters: []mihon.Chapter{{URL: "/solo/1", ChapterNumber: 1}}},
			{Source: 42, URL: "/left", Title: "Left", Favorite: true,
				Chapters: []mihon.Chapter{
					{URL: "/left/1", ChapterNumber: 1, SourceOrder: 0},
					{URL: "/left/2", ChapterNumber: 2, SourceOrder: 1, Meta: map[string]string{"marker": "left"}},
				},
				History: []mihon.History{{URL: "/left/1", LastRead: start.Add(10 * time.Second).UnixMilli(), ReadDuration: 80_000}}},
			{Source: 43, URL: "/right", Title: "Right", Favorite: true,
				Chapters: []mihon.Chapter{{URL: "/right/1", ChapterNumber: 1}}},
		},
	}
	var data bytes.Buffer
	if err := mihon.Encode(&data, backup); err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, data.Bytes()))); job.State != api.JobSucceeded {
		t.Fatalf("import = %+v", job)
	}
	details := map[string]api.MangaDetail{}
	for _, entry := range must[api.Library](t)(c.Library(ctx)).Entries {
		details[entry.Manga.Title] = must[api.MangaDetail](t)(c.Manga(ctx, entry.Manga.ID))
	}
	solo, left, right := details["Solo"], details["Left"], details["Right"]
	work := must[api.Work](t)(c.CreateWork(ctx, api.SaveWork{
		PrimaryMangaID: left.Manga.ID, MangaIDs: []int64{left.Manga.ID, right.Manga.ID},
	}))
	if work.ID != solo.Manga.ID || left.Manga.SourceID == right.Manga.SourceID {
		t.Fatalf("fixture needs colliding work/manga IDs and two sources: %+v, %+v, %+v, %+v",
			work, solo.Manga, left.Manga, right.Manga)
	}
	leftChapter, leftExtra, rightChapter := left.Chapters[0], left.Chapters[1], right.Chapters[0]
	if leftChapter.Number != rightChapter.Number || leftExtra.Number != 2 {
		t.Fatalf("fixture chapters = %+v, %+v, %+v", leftChapter, leftExtra, rightChapter)
	}
	leftComplete := start.Add(time.Minute)
	checkpoint := api.ReadingSession{
		SessionID: "left", ChapterID: leftChapter.ID, StartedAt: start, DurationMs: 10_000,
		PageCount: new(20), Pages: &[]api.PageRange{{Start: 0, End: 2}},
	}
	leftFinal := checkpoint
	leftFinal.DurationMs = 40_000
	leftFinal.CompletedAt = &leftComplete
	leftFinal.Pages = &[]api.PageRange{{Start: 1, End: 4}}
	rightVisit := api.ReadingSession{
		SessionID: "right", ChapterID: rightChapter.ID, StartedAt: start, DurationMs: 65_000,
		PageCount: new(32), CompletedAt: new(start.Add(2 * time.Minute)), Pages: &[]api.PageRange{{Start: 0, End: 3}},
	}
	reread := api.ReadingSession{
		SessionID: "again", ChapterID: leftChapter.ID, StartedAt: start.Add(20 * time.Second),
		DurationMs: 12_000, Pages: &[]api.PageRange{{Start: 1, End: 3}},
	}
	if n := must[int](t)(c.RecordReading(ctx, checkpoint, rightVisit, reread, leftFinal, checkpoint, leftFinal,
		api.ReadingSession{ChapterID: solo.Chapters[0].ID, StartedAt: start, DurationMs: 100_000})); n != 0 {
		t.Fatalf("skipped = %d", n)
	}
	t.Run("reading samples across batches and sources", func(t *testing.T) {
		if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 13 {
			t.Fatalf("reading samples level = %d", info.APILevel)
		}
		ids := []int64{left.Manga.ID, solo.Manga.ID}
		for len(ids) < api.MaxSampleManga {
			ids = append(ids, int64(10000+len(ids)))
		}
		ids = append(ids, right.Manga.ID, left.Manga.ID)
		samples := must[[]api.ReadingSample](t)(c.ReadingSamples(ctx, ids...))
		if len(samples) != 3 {
			t.Fatalf("samples = %+v", samples)
		}
		if got := samples[0]; got.SessionID != "again" || got.PageCount != nil || got.ObservedPages != 2 || !got.StartedAt.Equal(reread.StartedAt) {
			t.Errorf("reread = %+v", got)
		}
		if got := samples[1]; got.SessionID != "left" || got.MangaID != left.Manga.ID || got.ChapterID != leftChapter.ID || got.SourceID != left.Manga.SourceID || got.DurationMs != 40000 || got.ObservedPages != 4 || got.PageCount == nil || *got.PageCount != 20 {
			t.Errorf("merged = %+v", got)
		}
		if got := samples[2]; got.SessionID != "right" || got.SourceID != right.Manga.SourceID || got.ObservedPages != 3 {
			t.Errorf("second batch = %+v", got)
		}
		if _, err := c.ReadingSamples(ctx, 0); !client.IsCode(err, api.CodeInvalid) {
			t.Errorf("invalid manga ID: %v", err)
		}
	})
	readAt := start.Add(3 * time.Minute)
	if _, err := c.PatchChapters(ctx, api.PatchChapters{
		ChapterIDs: []int64{leftChapter.ID, leftExtra.ID, rightChapter.ID, solo.Chapters[0].ID},
		Read:       new(true), ReadAt: &readAt, LastPage: new(2),
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("history pages and manga grouping", func(t *testing.T) {
		entries := []api.HistoryEntry{
			{Manga: left.Manga, Chapter: leftChapter},
			{Manga: left.Manga, Chapter: leftExtra},
			{Manga: right.Manga, Chapter: rightChapter},
		}
		slices.SortFunc(entries, func(a, b api.HistoryEntry) int { return cmp.Compare(b.Chapter.ID, a.Chapter.ID) })
		cursor := ""
		for i, want := range entries {
			page := must[api.HistoryPage](t)(c.WorkHistory(ctx, work.ID, cursor, 1))
			if len(page.Entries) != 1 || (page.Next == "") != (i == len(entries)-1) {
				t.Fatalf("history page %d = %+v", i, page)
			}
			got := page.Entries[0]
			if got.Manga.ID != want.Manga.ID || got.Manga.SourceID != want.Manga.SourceID ||
				got.Chapter.ID != want.Chapter.ID || got.Chapter.MangaID != want.Manga.ID ||
				got.Chapter.State.LastReadAt == nil || !got.Chapter.State.LastReadAt.Equal(readAt) ||
				!reflect.DeepEqual(got.Chapter.Meta, want.Chapter.Meta) {
				t.Fatalf("history page %d entry = %+v, expected chapter %d of manga %d", i, got, want.Chapter.ID, want.Manga.ID)
			}
			cursor = page.Next
		}

		httpClient := &http.Client{Transport: client.InProcess(s.Handler())}
		seen := map[int64]bool{}
		cursor = ""
		for i := range 2 {
			req := must[*http.Request](t)(http.NewRequestWithContext(ctx, http.MethodGet,
				fmt.Sprintf("http://shiki.in-process/api/v1/history?workId=%d&group=manga&limit=1&cursor=%s", work.ID, cursor), nil))
			res := must[*http.Response](t)(httpClient.Do(req))
			var page api.HistoryPage
			err := json.NewDecoder(res.Body).Decode(&page)
			res.Body.Close()
			if err != nil || res.StatusCode != http.StatusOK || len(page.Entries) != 1 || (page.Next == "") != (i == 1) {
				t.Fatalf("manga history page %d = %+v, status %d, %v", i, page, res.StatusCode, err)
			}
			e := page.Entries[0]
			expectedChapter := map[int64]int64{
				left.Manga.ID: max(leftChapter.ID, leftExtra.ID), right.Manga.ID: rightChapter.ID,
			}[e.Manga.ID]
			if expectedChapter == 0 || seen[e.Manga.ID] || e.Chapter.ID != expectedChapter {
				t.Fatalf("manga history page %d entry = %+v", i, e)
			}
			seen[e.Manga.ID], cursor = true, page.Next
		}
	})

	t.Run("session pages and intersections", func(t *testing.T) {
		q := client.ReadingQuery{WorkID: work.ID, Since: start, Limit: 1}
		leftFinal.Pages = &[]api.PageRange{{Start: 0, End: 4}}
		for i, want := range []api.ReadingEntry{
			{ReadingSession: reread, MangaID: left.Manga.ID, SourceID: left.Manga.SourceID},
			{ReadingSession: rightVisit, MangaID: right.Manga.ID, SourceID: right.Manga.SourceID},
			{ReadingSession: leftFinal, MangaID: left.Manga.ID, SourceID: left.Manga.SourceID},
		} {
			page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q))
			if !reflect.DeepEqual(page.Entries, []api.ReadingEntry{want}) || (page.Next == "") != (i == 2) {
				t.Fatalf("session page %d = %+v, expected %+v", i, page, want)
			}
			q.Cursor = page.Next
		}
		q.MangaID, q.ChapterID = right.Manga.ID, rightChapter.ID
		if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q)); len(page.Entries) != 1 || page.Entries[0].SessionID != "right" || page.Next != "" {
			t.Fatalf("intersecting session filters = %+v", page)
		}
		q.MangaID = left.Manga.ID
		if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, q)); len(page.Entries) != 0 || page.Next != "" {
			t.Fatalf("disjoint session filters = %+v", page)
		}
	})

	t.Run("stats and regrouping", func(t *testing.T) {
		q := client.StatsQuery{WorkID: work.ID, Since: start}
		st := must[api.Stats](t)(c.Stats(ctx, q))
		want := api.ReadingActivity{ReportedSessions: 3, SessionsWithPages: 3, PagesRead: 9, Completions: 2}
		if st.DurationMs != 157_000 || st.Sessions != 4 || st.ChaptersRead != 3 || st.Library.Manga != 3 ||
			st.Reading.ReadingActivity != want || st.Reading.UniquePages != 7 ||
			st.Reading.FirstCompletedAt == nil || !st.Reading.FirstCompletedAt.Equal(leftComplete) ||
			!reflect.DeepEqual(st.Days, []api.DayStats{{Date: "2025-06-01", DurationMs: 157_000, ChaptersRead: 3, Reading: want}}) ||
			len(st.TopWorks) != 0 || !reflect.DeepEqual(st.TopManga, []api.MangaTime{
			{Manga: left.Manga, DurationMs: 92_000}, {Manga: right.Manga, DurationMs: 65_000},
		}) {
			t.Fatalf("work stats = %+v", st)
		}
		q.MangaID, q.ChapterID, q.GroupByWork = right.Manga.ID, rightChapter.ID, true
		st = must[api.Stats](t)(c.Stats(ctx, q))
		if st.DurationMs != 65_000 || st.Sessions != 1 || st.ChaptersRead != 1 || st.Reading.UniquePages != 3 ||
			!reflect.DeepEqual(st.TopWorks, []api.WorkTime{{WorkID: work.ID, Manga: left.Manga, DurationMs: 65_000}}) {
			t.Fatalf("intersecting stats scope = %+v", st)
		}
		q.MangaID = left.Manga.ID
		st = must[api.Stats](t)(c.Stats(ctx, q))
		if st.DurationMs != 0 || st.Sessions != 0 || st.ChaptersRead != 0 || len(st.TopWorks) != 0 || len(st.Days) != 0 {
			t.Fatalf("disjoint stats scope = %+v", st)
		}

		all := client.StatsQuery{Since: start}
		legacy := must[api.Stats](t)(c.Stats(ctx, all))
		rightStats := must[api.Stats](t)(c.Stats(ctx, client.StatsQuery{MangaID: right.Manga.ID, Since: start}))
		if !reflect.DeepEqual(legacy.TopManga, []api.MangaTime{
			{Manga: solo.Manga, DurationMs: 100_000}, {Manga: left.Manga, DurationMs: 92_000}, {Manga: right.Manga, DurationMs: 65_000},
		}) || len(legacy.TopWorks) != 0 {
			t.Fatalf("legacy top manga = %+v, top works = %+v", legacy.TopManga, legacy.TopWorks)
		}
		all.GroupByWork, all.Top = true, 1
		first := must[api.Stats](t)(c.Stats(ctx, all))
		workRank := api.WorkTime{WorkID: work.ID, Manga: left.Manga, DurationMs: 157_000}
		if !reflect.DeepEqual(first.TopWorks, []api.WorkTime{workRank}) || len(first.TopManga) != 0 {
			t.Fatalf("top 1 grouped = %+v", first)
		}
		all.Top = 2
		soloRank := api.WorkTime{Manga: solo.Manga, DurationMs: 100_000}
		both := must[api.Stats](t)(c.Stats(ctx, all))
		if !reflect.DeepEqual(both.TopWorks, []api.WorkTime{workRank, soloRank}) {
			t.Fatalf("rankings with overlapping IDs = %+v", both.TopWorks)
		}

		must[api.Work](t)(c.ReplaceWork(ctx, work.ID, api.SaveWork{
			PrimaryMangaID: left.Manga.ID, MangaIDs: []int64{left.Manga.ID}, Revision: work.Revision,
		}))
		all.Top = 3
		after := must[api.Stats](t)(c.Stats(ctx, all))
		workRank.DurationMs = 92_000
		if !reflect.DeepEqual(after.TopWorks, []api.WorkTime{soloRank, workRank, {Manga: right.Manga, DurationMs: 65_000}}) {
			t.Fatalf("rankings after unlink = %+v", after.TopWorks)
		}
		after.TopManga, after.TopWorks = legacy.TopManga, nil
		if !reflect.DeepEqual(after, legacy) {
			t.Fatalf("grouping changed account totals: before %+v, after %+v", legacy, after)
		}
		all.GroupByWork = false
		if got := must[api.Stats](t)(c.Stats(ctx, all)); !reflect.DeepEqual(got, legacy) {
			t.Fatalf("unlink changed legacy stats: before %+v, after %+v", legacy, got)
		}
		if got := must[api.Stats](t)(c.Stats(ctx, client.StatsQuery{MangaID: right.Manga.ID, Since: start})); !reflect.DeepEqual(got, rightStats) {
			t.Fatalf("unlink changed edition stats: before %+v, after %+v", rightStats, got)
		}
		if history := must[api.HistoryPage](t)(c.WorkHistory(ctx, work.ID, "", 10)); len(history.Entries) != 2 {
			t.Fatalf("work history after unlink = %+v", history)
		}
		if n := must[int](t)(c.DeleteHistory(ctx, api.HistoryDelete{ChapterIDs: []int64{leftChapter.ID}})); n != 1 {
			t.Fatalf("cleared = %d", n)
		}
		if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, client.ReadingQuery{WorkID: work.ID})); len(page.Entries) != 0 {
			t.Fatalf("work sessions after clearing actual chapter = %+v", page)
		}
		if page := must[api.ReadingPage](t)(c.ReadingSessions(ctx, client.ReadingQuery{MangaID: right.Manga.ID})); len(page.Entries) != 1 || page.Entries[0].ChapterID != rightChapter.ID {
			t.Fatalf("unlinked edition after clearing actual chapter = %+v", page)
		}
	})
}

func TestWorkActivityOwnershipOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, dir := newServer(t, false)
	owner := client.NewInProcess(s.Handler())
	token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
	must[api.Session](t)(owner.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
	must[api.User](t)(owner.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}))
	reader := client.NewInProcess(s.Handler())
	must[api.Session](t)(reader.Login(ctx, "reader", "reader-pass-1"))

	if job := waitJob(t, owner, must[api.Job](t)(owner.ImportBackup(ctx, fictionalBackup(t)))); job.State != api.JobSucceeded {
		t.Fatalf("import = %+v", job)
	}
	lib := must[api.Library](t)(owner.Library(ctx))
	left, right := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
	req := api.SaveWork{PrimaryMangaID: left, MangaIDs: []int64{left, right}}
	work := must[api.Work](t)(owner.CreateWork(ctx, req))
	readerWork := must[api.Work](t)(reader.CreateWork(ctx, req))
	chapter := must[api.MangaDetail](t)(owner.Manga(ctx, left)).Chapters[0].ID
	start := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if n := must[int](t)(reader.RecordReading(ctx, api.ReadingSession{SessionID: "reader", Pages: &[]api.PageRange{}, ChapterID: chapter, StartedAt: start, DurationMs: 42_000})); n != 0 {
		t.Fatalf("reader skipped = %d", n)
	}
	if _, err := reader.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{chapter}, ReadAt: &start}); err != nil {
		t.Fatal(err)
	}
	if got := must[[]api.ReadingSample](t)(owner.ReadingSamples(ctx, left)); len(got) != 0 {
		t.Fatalf("cross-account samples = %+v", got)
	}
	if got := must[[]api.ReadingSample](t)(reader.ReadingSamples(ctx, left)); len(got) != 1 || got[0].ObservedPages != 0 {
		t.Fatalf("known empty pages = %+v", got)
	}
	emptySince, emptyUntil := start.Add(time.Hour), start.Add(time.Minute)
	for _, id := range []int64{work.ID, readerWork.ID + 1000} {
		if _, err := reader.WorkHistory(ctx, id, "", 1); !client.IsCode(err, api.CodeNotFound) {
			t.Errorf("work %d history error = %v", id, err)
		}
		for _, bounds := range [][2]time.Time{{}, {emptySince, emptyUntil}} {
			if _, err := reader.ReadingSessions(ctx, client.ReadingQuery{WorkID: id, Since: bounds[0], Until: bounds[1]}); !client.IsCode(err, api.CodeNotFound) {
				t.Errorf("work %d sessions error = %v", id, err)
			}
			if _, err := reader.Stats(ctx, client.StatsQuery{WorkID: id, Since: bounds[0], Until: bounds[1], GroupByWork: true}); !client.IsCode(err, api.CodeNotFound) {
				t.Errorf("work %d stats error = %v", id, err)
			}
		}
	}
	if page := must[api.HistoryPage](t)(reader.WorkHistory(ctx, readerWork.ID, "", 1)); len(page.Entries) != 1 || page.Entries[0].Chapter.ID != chapter {
		t.Fatalf("reader's own history = %+v", page)
	}
	if page := must[api.ReadingPage](t)(owner.ReadingSessions(ctx, client.ReadingQuery{WorkID: work.ID})); len(page.Entries) != 0 {
		t.Fatalf("owner sees reader's sessions = %+v", page)
	}
	if st := must[api.Stats](t)(reader.Stats(ctx, client.StatsQuery{WorkID: readerWork.ID, GroupByWork: true})); st.DurationMs != 42_000 ||
		len(st.TopWorks) != 1 || st.TopWorks[0].WorkID != readerWork.ID {
		t.Fatalf("reader's own stats = %+v", st)
	}
	if st := must[api.Stats](t)(reader.Stats(ctx, client.StatsQuery{WorkID: readerWork.ID, Since: emptySince, Until: emptyUntil})); st.Sessions != 0 {
		t.Fatalf("owned work with empty time range = %+v", st)
	}
}
