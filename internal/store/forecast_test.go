package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

var forecastEpoch = time.Date(2022, 1, 1, 22, 30, 0, 0, time.UTC)

func forecastChapters(days ...int) []model.ChapterInfo {
	var chapters []model.ChapterInfo
	for i, d := range days {
		ch := model.ChapterInfo{Name: fmt.Sprintf("第%d话", i+1), URL: fmt.Sprintf("fiction/%d", i+1), Number: float64(i + 1), SourceOrder: len(days) - i}
		if d >= 0 {
			ch.UploadedAt = forecastEpoch.AddDate(0, 0, d)
		}
		chapters = append(chapters, ch)
	}
	return chapters
}

func forecastSync(t *testing.T, f fixture, mid model.MangaID, chapters []model.ChapterInfo) {
	t.Helper()
	if _, err := f.db.SyncChapters(t.Context(), mid, chapters); err != nil {
		t.Fatal(err)
	}
}

func oneForecast(t *testing.T, f fixture, w model.WorkID, m model.MangaID, at time.Time) Forecast {
	t.Helper()
	got, err := f.db.Forecasts(t.Context(), f.alice, w, m, at)
	if err != nil || len(got) != 1 {
		t.Fatalf("forecasts = %+v, %v", got, err)
	}
	return got[0]
}

func TestForecastWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "second", Kind: model.SourcePlugin, Name: "Second", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	b := addWorkManga(t, f.db, src, "/second")
	at := forecastEpoch.AddDate(0, 0, 31)
	forecastSync(t, f, f.manga, forecastChapters(0, 7, 14, 21, 28))
	forecastSync(t, f, b, forecastChapters(2, 9, 16, 23))
	if got := oneForecast(t, f, 0, b, at); got.Work != 0 || got.Primary != b {
		t.Fatal(got)
	}
	w := createTestWork(t, f.db, f.alice, b, f.manga, b)
	got := oneForecast(t, f, 0, 0, at)
	if got.Work != w.ID || got.Primary != b || len(got.Predictions) != 2 || len(got.History) != 5 {
		t.Fatal(got)
	}
	for i, r := range got.History {
		if r.Source != f.source || r.Manga != f.manga || r.Chapter == 0 || r.At != forecastEpoch.AddDate(0, 0, 7*i) {
			t.Fatal(r)
		}
	}
	a, lag := got.Predictions[0], got.Predictions[1]
	next := forecastEpoch.AddDate(0, 0, 35)
	if a.Samples != 4 || a.Reason != "" || !a.Start.Before(next) || !a.End.After(next) || !a.OverdueSince.IsZero() || lag.Source != src || lag.Reason != "behind" || !lag.Start.IsZero() || !lag.End.IsZero() {
		t.Fatal(got)
	}
	for _, detail := range []Forecast{oneForecast(t, f, w.ID, 0, at.In(time.FixedZone("west", -8*3600))), oneForecast(t, f, 0, b, at.In(time.FixedZone("east", 9*3600)))} {
		if !reflect.DeepEqual(got, detail) {
			t.Fatal(detail)
		}
	}
	if _, err := f.db.Forecasts(ctx, f.bob, w.ID, 0, at); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.db.Forecasts(ctx, f.alice, w.ID, b, at); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	bob, err := f.db.Forecasts(ctx, f.bob, 0, 0, at)
	if err != nil || len(bob) != 1 || bob[0].Work != 0 || len(bob[0].Predictions) != 1 {
		t.Fatal(bob, err)
	}
	forecastSync(t, f, b, forecastChapters(2, 9, 16, 23, 30))
	caught := oneForecast(t, f, 0, b, at)
	if !reflect.DeepEqual(caught.History, got.History) || caught.Predictions[1].Start != a.Start.Add(48*time.Hour) {
		t.Fatal(caught)
	}
}

func TestForecastExpiryAndSpecial(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := forecastChapters(0, 7, 14, 21, 28, -1)
	chs[5].Name = "番外"
	forecastSync(t, f, f.manga, chs)
	prediction := func(day int) Prediction {
		return oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, day)).Predictions[0]
	}
	p := prediction(30)
	if p.End != forecastEpoch.AddDate(0, 0, 35).Add(12*time.Hour) {
		t.Fatal(p)
	}
	for day, reason := range map[int]string{37: "overdue", 50: "overdue", 60: "stale"} {
		q := prediction(day)
		if q.Reason != reason || q.OverdueSince != p.End || !q.Start.IsZero() || !q.End.IsZero() {
			t.Fatal(q)
		}
	}
	chs[4].URL = "fiction/new-undated"
	chs[4].UploadedAt = time.Time{}
	chs[5].UploadedAt = forecastEpoch.AddDate(0, 0, 29)
	forecastSync(t, f, f.manga, chs)
	if q := prediction(30); q.Reason != "missing_date" {
		t.Fatal(q)
	}
}

func TestForecastAbstains(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason string
		status model.MangaStatus
		days   []int
	}{
		{"completed", model.StatusCompleted, []int{0, 7, 14, 21}},
		{"hiatus", model.StatusOnHiatus, []int{0, 7, 14, 21}},
		{"cancelled", model.StatusCancelled, []int{0, 7, 14, 21}},
		{"insufficient_samples", 0, []int{0, 7, 14}},
		{"insufficient_samples", 0, []int{0, 0, 0, 0, 7, 7}},
		{"irregular", 0, []int{0, 1, 8, 23}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newFixture(t)
			chs := forecastChapters(tc.days...)
			forecastSync(t, f, f.manga, chs)
			if err := f.db.UpdateMangaDetails(t.Context(), f.manga, model.MangaInfo{Title: "Fiction", Status: tc.status}); err != nil {
				t.Fatal(err)
			}
			got := oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 36))
			q := got.Predictions[0]
			if q.Reason != tc.reason || !q.Start.IsZero() || !q.End.IsZero() || !q.OverdueSince.IsZero() {
				t.Fatal(q)
			}
			if (tc.status != 0 || tc.reason == "irregular") && len(got.History) != len(chs) {
				t.Fatalf("%s forecast lost release history: got %d, want %d", tc.reason, len(got.History), len(chs))
			}
		})
	}
}

func TestForecastLongIntervals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := forecastChapters(0, 1, 2, 3, 4)
	for i := range chs {
		chs[i].UploadedAt = forecastEpoch.AddDate((i-4)*300, 0, 0)
	}
	forecastSync(t, f, f.manga, chs)
	q := oneForecast(t, f, 0, 0, forecastEpoch).Predictions[0]
	if q.Reason != "irregular" || !q.Start.IsZero() {
		t.Fatal(q)
	}
}

func TestForecastBackfillAndDelay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := forecastChapters(0, 7, 44, 21, 30, 35, 42)
	forecastSync(t, f, f.manga, chs)
	got := oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 45))
	next := forecastEpoch.AddDate(0, 0, 49)
	p := got.Predictions[0]
	if len(got.History) != 6 || !p.Start.Before(next) || !p.End.After(next) {
		t.Fatal(got)
	}
}

func TestForecastReupload(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := forecastChapters(0, 7, 14, 21, 28, 35, 42, 49)
	chs[1].Name = chs[0].Name
	chs[1].Number = chs[0].Number
	forecastSync(t, f, f.manga, chs)
	got := oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 52))
	if len(got.History) != 6 || got.Predictions[0].Reason != "" || got.Predictions[0].Samples != 5 {
		t.Fatal(got)
	}
	// Distinct scanlator labels let Unify confirm both versions.
	chs[0].Scanlator, chs[1].Scanlator = "A", "B"
	forecastSync(t, f, f.manga, chs)
	got = oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 52))
	if len(got.History) != 7 || got.Predictions[0].Samples != 6 {
		t.Fatal(got)
	}
}

func TestForecastSeparatesVolumesAndSpecials(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := forecastChapters(0, 7, 14, 21, 28, 35, 42, 49)
	chs = append(chs,
		model.ChapterInfo{Name: "第1卷", URL: "fiction/volume-1", Number: 1, UploadedAt: forecastEpoch.AddDate(0, 0, 10)},
		model.ChapterInfo{Name: "第2卷", URL: "fiction/volume-2", Number: 2, UploadedAt: forecastEpoch.AddDate(0, 0, 20)},
		model.ChapterInfo{Name: "番外", URL: "fiction/extra", UploadedAt: forecastEpoch.AddDate(0, 0, 30)},
		model.ChapterInfo{Name: "公告", URL: "fiction/notice", UploadedAt: forecastEpoch.AddDate(0, 0, 40)},
	)
	forecastSync(t, f, f.manga, chs)
	p := oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 56)).Predictions[0]
	if p.Reason != "" || p.Samples != 7 || p.Start.IsZero() || p.End.IsZero() {
		t.Fatal(p)
	}
}

func TestForecastSourcesPredictIndependently(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	volume := addWorkManga(t, f.db, f.source, "/volume")
	regular := addWorkManga(t, f.db, f.source, "/regular")
	forecastSync(t, f, volume, []model.ChapterInfo{
		{Name: "第1卷", URL: "volume/1", UploadedAt: forecastEpoch},
		{Name: "第2卷", URL: "volume/2", UploadedAt: forecastEpoch.AddDate(0, 0, 7)},
		{Name: "第3卷", URL: "volume/3", UploadedAt: forecastEpoch.AddDate(0, 0, 14)},
		{Name: "第4卷", URL: "volume/4", UploadedAt: forecastEpoch.AddDate(0, 0, 21)},
		{Name: "第5卷", URL: "volume/5", UploadedAt: forecastEpoch.AddDate(0, 0, 28)},
	})
	forecastSync(t, f, regular, forecastChapters(0, 7, 14, 21, 28, 35, 42, 49))
	createTestWork(t, f.db, f.alice, regular, volume, regular)
	got := oneForecast(t, f, 0, 0, forecastEpoch.AddDate(0, 0, 56))
	for _, p := range got.Predictions {
		if p.Manga == regular && (p.Reason != "" || p.Start.IsZero()) {
			t.Fatal("regular source was affected by volume source", p)
		}
	}
}

func TestForecastEmptyCards(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	m := addWorkManga(t, f.db, f.source, "/empty")
	if err := f.db.AddToLibrary(ctx, f.alice, m); err != nil {
		t.Fatal(err)
	}
	got, err := f.db.Forecasts(ctx, f.alice, 0, 0, forecastEpoch)
	if err != nil || len(got) != 2 || got[0].Primary != f.manga || got[1].Primary != m || len(got[1].History) != 0 || len(got[1].Predictions) != 1 || got[1].Predictions[0].Reason != "insufficient_samples" {
		t.Fatal(got, err)
	}
	if _, err := f.db.Forecasts(ctx, f.alice, 0, m+1, forecastEpoch); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestForecastResumesAfterDelay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	at := forecastEpoch.AddDate(0, 0, 38)
	forecastSync(t, f, f.manga, forecastChapters(0, 7, 14, 21, 28))
	before := oneForecast(t, f, 0, 0, at).Predictions[0]
	if before.OverdueSince.IsZero() {
		t.Fatal(before)
	}
	forecastSync(t, f, f.manga, forecastChapters(0, 7, 14, 21, 28, 38))
	after := oneForecast(t, f, 0, 0, at).Predictions[0]
	if !after.OverdueSince.IsZero() || after.Reason != "" || after.Start.Add(after.End.Sub(after.Start)/2) != at.AddDate(0, 0, 7) {
		t.Fatal(after)
	}
}

func TestForecastTerminalWorkMember(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	at := forecastEpoch.AddDate(0, 0, 32)

	// Single-source ongoing card reuses card-level unify and predicts the weekly cadence.
	forecastSync(t, f, f.manga, forecastChapters(0, 7, 14, 21, 28))
	single := oneForecast(t, f, 0, f.manga, at)
	nextPrimary := forecastEpoch.AddDate(0, 0, 35)
	if len(single.History) != 5 || len(single.Predictions) != 1 {
		t.Fatalf("single = %+v", single)
	}
	if p := single.Predictions[0]; p.Reason != "" || p.Samples != 4 || !p.Start.Before(nextPrimary) || !p.End.After(nextPrimary) || !p.OverdueSince.IsZero() {
		t.Fatalf("single prediction = %+v", p)
	}

	// Multi-source work with a completed primary and an ongoing secondary:
	// primary keeps Reason="completed" and still populates History & behind detection.
	src2, err := f.db.UpsertSource(ctx, model.Source{Key: "second-term", Kind: model.SourcePlugin, Name: "Second", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	b := addWorkManga(t, f.db, src2, "/second-term")
	if err := f.db.UpdateMangaDetails(ctx, f.manga, model.MangaInfo{Title: "Primary Completed", Status: model.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateMangaDetails(ctx, b, model.MangaInfo{Title: "Secondary Ongoing", Status: model.StatusOngoing}); err != nil {
		t.Fatal(err)
	}
	forecastSync(t, f, b, forecastChapters(2, 9, 16, 23))
	w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)

	lagging := oneForecast(t, f, w.ID, 0, at)
	if len(lagging.History) != 5 || len(lagging.Predictions) != 2 {
		t.Fatalf("lagging = %+v", lagging)
	}
	if p := lagging.Predictions[0]; p.Manga != f.manga || p.Reason != "completed" || !p.Start.IsZero() || !p.End.IsZero() {
		t.Fatalf("completed primary = %+v", p)
	}
	if q := lagging.Predictions[1]; q.Manga != b || q.Reason != "behind" || !q.Start.IsZero() || !q.End.IsZero() {
		t.Fatalf("lagging secondary = %+v", q)
	}

	// Once the ongoing secondary catches up, it predicts normally while primary stays completed.
	forecastSync(t, f, b, forecastChapters(2, 9, 16, 23, 30))
	caught := oneForecast(t, f, w.ID, 0, at)
	nextSecondary := forecastEpoch.AddDate(0, 0, 37)
	if len(caught.History) != 5 || caught.Predictions[0].Reason != "completed" {
		t.Fatalf("caught = %+v", caught)
	}
	if q := caught.Predictions[1]; q.Reason != "" || q.Samples != 4 || !q.Start.Before(nextSecondary) || !q.End.After(nextSecondary) || !q.OverdueSince.IsZero() {
		t.Fatalf("caught secondary = %+v", q)
	}
}

// TestCalendarForecastsKeepWhatShows: leaving out cards before matching their
// chapters never drops one with a release or a window in the period.
func TestCalendarForecastsKeepWhatShows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(3, 1))
	at := forecastEpoch.AddDate(3, 0, 0)
	var ids []model.MangaID
	for i := range 240 {
		id := addWorkManga(t, f.db, f.source, fmt.Sprint("/calendar/", i))
		// Up to the longest cadence that is still predicted, and beyond.
		day := 1095 - rng.IntN(200)
		gap, jitter := 1+rng.IntN(95), rng.IntN(4)
		var days []int
		for range 1 + rng.IntN(8) {
			days = append(days, max(day, 0))
			day -= gap + rng.IntN(jitter+1)
		}
		slices.Reverse(days)
		if rng.IntN(5) == 0 {
			days[rng.IntN(len(days))] = -1 // No date.
		}
		forecastSync(t, f, id, forecastChapters(days...))
		if rng.IntN(3) == 0 {
			if _, err := f.db.w.ExecContext(ctx, `UPDATE manga SET status = ? WHERE id = ?`, model.StatusCompleted, id); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.db.AddToLibrary(ctx, f.alice, id); err != nil {
			t.Fatal(err)
		}
		if ids = append(ids, id); i%4 == 3 {
			createTestWork(t, f.db, f.alice, id, ids[i-1], id)
		}
	}
	all, err := f.db.Forecasts(ctx, f.alice, 0, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, period := range [][2]int{{-30, 0}, {-3, 45}, {0, 30}, {60, 90}, {-400, -300}} {
		since, until := at.AddDate(0, 0, period[0]), at.AddDate(0, 0, period[1])
		shows := func(c Forecast) bool {
			return slices.ContainsFunc(c.History, func(r Release) bool { return !r.At.Before(since) && r.At.Before(until) }) ||
				slices.ContainsFunc(c.Predictions, func(p Prediction) bool { return !p.Start.IsZero() && p.Start.Before(until) && !p.End.Before(since) })
		}
		got, err := f.db.CalendarForecasts(ctx, f.alice, since, until, at)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) >= len(all) {
			t.Errorf("%v: none of %d cards were left out", period, len(all))
		}
		want := slices.DeleteFunc(slices.Clone(all), func(c Forecast) bool { return !shows(c) })
		if got = slices.DeleteFunc(got, func(c Forecast) bool { return !shows(c) }); !reflect.DeepEqual(got, want) {
			t.Errorf("%v: %d cards show, want %d", period, len(got), len(want))
		}
		if len(want) < 10 && period[0] < 60 && period[0] > -400 {
			t.Errorf("%v: only %d cards to compare", period, len(want))
		}
	}
}

func TestCalendarForecastsQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)
	alice, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "plan-src", Kind: model.SourcePlugin, Name: "Plan", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}

	spy := &querySpyConnector{drv: db.r.Driver(), dsn: dsn(db.path, true)}
	spyRead := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyRead.Close() })
	spyDB := &DB{w: db.w, r: spyRead, path: db.path}

	at := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	since := at.AddDate(0, 0, -30)
	until := at.AddDate(0, 0, 30)

	// Empty library must short-circuit without querying chapter.
	spy.reset()
	got, err := spyDB.CalendarForecasts(ctx, alice.ID, since, until, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("empty library returned %d forecasts, want 0", len(got))
	}
	for _, q := range spy.reset() {
		if strings.Contains(q, "chapter") {
			t.Errorf("empty library queried chapter table: %s", q)
		}
	}

	// Small library below the prefilter threshold takes the direct path without matched_members.
	for i := range 5 {
		m := addWorkManga(t, db, src, fmt.Sprintf("/plan-small/%d", i))
		if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	spy.reset()
	if _, err := spyDB.CalendarForecasts(ctx, alice.ID, since, until, at); err != nil {
		t.Fatal(err)
	}
	for _, q := range spy.reset() {
		if strings.Contains(q, "matched_members") {
			t.Errorf("small library unexpectedly used prefilter CTE: %s", q)
		}
	}

	// Populate enough library entries to trigger the prefilter path.
	for i := range 35 {
		m := addWorkManga(t, db, src, fmt.Sprintf("/plan/%d", i))
		if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	spy.reset()
	if _, err := spyDB.CalendarForecasts(ctx, alice.ID, since, until, at); err != nil {
		t.Fatal(err)
	}
	var chapterQuery string
	for _, q := range spy.reset() {
		if strings.Contains(q, "FROM members b") {
			chapterQuery = q
			break
		}
	}
	if chapterQuery == "" {
		t.Fatal("CalendarForecasts did not execute a forecast query for 40-entry library")
	}
	args := calendarForecastArgs(alice.ID, since, until, at)
	plan := queryPlan(t, db, chapterQuery, args...)
	t.Logf("CalendarForecasts plan: %s", plan)
	if !strings.Contains(plan, "MATERIALIZE matched_members") {
		t.Errorf("CalendarForecasts prefilter does not materialize matched_members once: %s", plan)
	}
	if got := strings.Count(plan, "SEARCH c EXISTS USING COVERING INDEX chapter_manga_live (manga_id=?)"); got != 1 {
		t.Errorf("CalendarForecasts prefilter covering index scan count = %d, want 1: %s", got, plan)
	}

	// Few library entries (< threshold) that expand via work_member to >= threshold
	// members must still trigger the SQL prefilter path.
	bob, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	var membersA, membersB []model.MangaID
	for i := range 20 {
		membersA = append(membersA, addWorkManga(t, db, src, fmt.Sprintf("/plan-work-a/%d", i)))
		membersB = append(membersB, addWorkManga(t, db, src, fmt.Sprintf("/plan-work-b/%d", i)))
	}
	if err := db.AddToLibrary(ctx, bob.ID, membersA[0]); err != nil {
		t.Fatal(err)
	}
	if err := db.AddToLibrary(ctx, bob.ID, membersB[0]); err != nil {
		t.Fatal(err)
	}
	createTestWork(t, db, bob.ID, membersA[0], membersA...)
	createTestWork(t, db, bob.ID, membersB[0], membersB...)

	spy.reset()
	if _, err := spyDB.CalendarForecasts(ctx, bob.ID, since, until, at); err != nil {
		t.Fatal(err)
	}
	var bobChapterQuery string
	for _, q := range spy.reset() {
		if strings.Contains(q, "FROM members b") {
			bobChapterQuery = q
			break
		}
	}
	if !strings.Contains(bobChapterQuery, "matched_members") {
		t.Errorf("small library with expanded works (>= threshold members) did not use prefilter CTE: %s", bobChapterQuery)
	}
}

func TestCalendarForecastExcludedStatusesMatchForecastStatus(t *testing.T) {
	t.Parallel()
	var want []model.MangaStatus
	for s := model.StatusUnknown; s.Valid(); s++ {
		if forecastStatus(s) != "" {
			want = append(want, s)
		}
	}
	got := slices.Clone(calendarForecastExcludedStatuses[:])
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("calendarForecastExcludedStatuses = %v, want %v (from forecastStatus)", got, want)
	}
}

func TestCalendarForecastsEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	reference := func(t *testing.T, db *DB, uid model.UserID, since, until, at time.Time) []Forecast {
		t.Helper()
		want, err := db.forecasts(ctx, uid, 0, 0, at, func(c *forecastCard) bool { return c.mayShow(since, until, at) })
		if err != nil {
			t.Fatal(err)
		}
		return want
	}

	assertEqual := func(t *testing.T, db *DB, uid model.UserID, since, until, at time.Time) {
		t.Helper()
		want := reference(t, db, uid, since, until, at)
		got, err := db.CalendarForecasts(ctx, uid, since, until, at)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("CalendarForecasts mismatch: got %d cards, want %d cards\ngot:  %+v\nwant: %+v", len(got), len(want), got, want)
		}
	}

	t.Run("empty_library_with_other_user_data", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		alice, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		bob, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "empty-src", Kind: model.SourcePlugin, Name: "Empty", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		m := addWorkManga(t, db, src, "/bob-only")
		if err := db.AddToLibrary(ctx, bob.ID, m); err != nil {
			t.Fatal(err)
		}
		at := forecastEpoch.AddDate(0, 0, 30)
		assertEqual(t, db, alice.ID, at.AddDate(0, 0, -7), at.AddDate(0, 0, 7), at)
	})

	t.Run("small_all_active", func(t *testing.T) {
		t.Parallel()
		db, uid, since, until, at := seedCalendarForecastBenchDB(t, calendarForecastBenchScale{
			name: "small", manga: 10, chapters: 20, activePct: 100,
		})
		assertEqual(t, db, uid, since, until, at)
	})

	t.Run("prediction_status_and_missing_dates", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		// A withdrawn dated chapter and a live undated one cannot qualify a card.
		forecastSync(t, f, f.manga, forecastChapters(-1, 0))
		forecastSync(t, f, f.manga, forecastChapters(-1))
		for status := model.StatusUnknown; status.Valid(); status++ {
			id := addWorkManga(t, f.db, f.source, fmt.Sprintf("/status/%d", status))
			if err := f.db.UpdateMangaDetails(ctx, id, model.MangaInfo{Title: "Status", Status: status}); err != nil {
				t.Fatal(err)
			}
			forecastSync(t, f, id, forecastChapters(0, 7, 14, 21))
			if err := f.db.AddToLibrary(ctx, f.alice, id); err != nil {
				t.Fatal(err)
			}
		}
		// No release falls in this future window. Compare SQL candidates before
		// mayShow can hide an extra status admitted by the prediction predicate.
		at := forecastEpoch.AddDate(0, 0, 24)
		since, until := at.AddDate(0, 0, 1), at.AddDate(0, 0, 8)
		want := reference(t, f.db, f.alice, since, until, at)
		got, err := f.db.queryForecasts(ctx, calendarForecastMembers, calendarForecastArgs(f.alice, since, until, at), at, false, nil)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("prediction candidates = %+v, %v, want %+v", got, err, want)
		}
	})

	t.Run("typical_sparse_and_multisource", func(t *testing.T) {
		t.Parallel()
		db, uid, since, until, at := seedCalendarForecastBenchDB(t, calendarForecastBenchScale{
			name: "sparse", manga: 200, chapters: 100, activePct: 10,
		})
		sources, err := db.Sources(ctx)
		if err != nil || len(sources) < 2 {
			t.Fatalf("sources = %+v, %v", sources, err)
		}
		srcA, srcB := sources[0].ID, sources[1].ID

		// Multi-source work where primary is completed & old, while secondary has a release in window.
		p1 := addWorkManga(t, db, srcA, "/ms-win-p")
		s1 := addWorkManga(t, db, srcB, "/ms-win-s")
		if err := db.UpdateMangaDetails(ctx, p1, model.MangaInfo{Title: "MS Win P", Status: model.StatusCompleted}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateMangaDetails(ctx, s1, model.MangaInfo{Title: "MS Win S", Status: model.StatusCompleted}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SyncChapters(ctx, p1, []model.ChapterInfo{
			{Name: "第1话", URL: "/ms-win-p/1", Number: 1, SourceOrder: 2, UploadedAt: at.AddDate(0, 0, -500)},
			{Name: "第2话", URL: "/ms-win-p/2", Number: 2, SourceOrder: 1, UploadedAt: at.AddDate(0, 0, -490)},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SyncChapters(ctx, s1, []model.ChapterInfo{
			{Name: "第1话", URL: "/ms-win-s/1", Number: 1, SourceOrder: 2, UploadedAt: at.AddDate(0, 0, -500)},
			{Name: "第2话", URL: "/ms-win-s/2", Number: 2, SourceOrder: 1, UploadedAt: at.AddDate(0, 0, -5)},
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AddToLibrary(ctx, uid, p1); err != nil {
			t.Fatal(err)
		}
		createTestWork(t, db, uid, p1, p1, s1)

		// Multi-source work where primary is completed & old (and ahead), while secondary is ongoing within maxForecastReach.
		p2 := addWorkManga(t, db, srcA, "/ms-reach-p")
		s2 := addWorkManga(t, db, srcB, "/ms-reach-s")
		if err := db.UpdateMangaDetails(ctx, p2, model.MangaInfo{Title: "MS Reach P", Status: model.StatusCompleted}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateMangaDetails(ctx, s2, model.MangaInfo{Title: "MS Reach S", Status: model.StatusOngoing}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SyncChapters(ctx, p2, []model.ChapterInfo{
			{Name: "第1话", URL: "/ms-reach-p/1", Number: 1, SourceOrder: 5, UploadedAt: at.AddDate(0, 0, -500)},
			{Name: "第2话", URL: "/ms-reach-p/2", Number: 2, SourceOrder: 4, UploadedAt: at.AddDate(0, 0, -493)},
			{Name: "第3话", URL: "/ms-reach-p/3", Number: 3, SourceOrder: 3, UploadedAt: at.AddDate(0, 0, -486)},
			{Name: "第4话", URL: "/ms-reach-p/4", Number: 4, SourceOrder: 2, UploadedAt: at.AddDate(0, 0, -479)},
			{Name: "第5话", URL: "/ms-reach-p/5", Number: 5, SourceOrder: 1, UploadedAt: at.AddDate(0, 0, -472)},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SyncChapters(ctx, s2, []model.ChapterInfo{
			{Name: "第1话", URL: "/ms-reach-s/1", Number: 1, SourceOrder: 4, UploadedAt: at.AddDate(0, 0, -100)},
			{Name: "第2话", URL: "/ms-reach-s/2", Number: 2, SourceOrder: 3, UploadedAt: at.AddDate(0, 0, -90)},
			{Name: "第3话", URL: "/ms-reach-s/3", Number: 3, SourceOrder: 2, UploadedAt: at.AddDate(0, 0, -80)},
			{Name: "第4话", URL: "/ms-reach-s/4", Number: 4, SourceOrder: 1, UploadedAt: at.AddDate(0, 0, -70)},
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AddToLibrary(ctx, uid, p2); err != nil {
			t.Fatal(err)
		}
		createTestWork(t, db, uid, p2, p2, s2)

		assertEqual(t, db, uid, since, until, at)
		// Also test a historical window and a future-only window.
		assertEqual(t, db, uid, at.AddDate(0, 0, -510), at.AddDate(0, 0, -480), at)
		assertEqual(t, db, uid, at.AddDate(0, 0, 1), at.AddDate(0, 0, 14), at)
	})

	t.Run("submillisecond_and_fetched_redate_boundaries", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		alice, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "subms-src", Kind: model.SourcePlugin, Name: "SubMS", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		// Pad past the prefilter threshold so the SQL prefilter path is exercised.
		for i := range 36 {
			m := addWorkManga(t, db, src, fmt.Sprintf("/pad/%d", i))
			if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
				t.Fatal(err)
			}
		}

		baseMS := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
		since := time.UnixMilli(baseMS).Add(500 * time.Microsecond)
		until := time.UnixMilli(baseMS + 10_000).Add(500 * time.Microsecond)
		at := time.UnixMilli(baseMS + 20_000).Add(500 * time.Microsecond)
		reachBaseMS := at.Add(-maxForecastReach).UnixMilli()

		insertBoundary := func(url string, status model.MangaStatus, uploadedMS, fetchedMS int64) {
			m := addWorkManga(t, db, src, url)
			if err := db.UpdateMangaDetails(ctx, m, model.MangaInfo{Title: url, Status: status}); err != nil {
				t.Fatal(err)
			}
			if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
				t.Fatal(err)
			}
			if _, err := db.w.ExecContext(ctx,
				`INSERT INTO chapter (manga_id, url, name, number, source_order, uploaded_at, fetched_at) VALUES (?, ?, '第1话', 1, 1, ?, ?)`,
				m, url+"/1", uploadedMS, fetchedMS,
			); err != nil {
				t.Fatal(err)
			}
		}

		// Exact millisecond boundaries around since, until, at, and maxForecastReach.
		insertBoundary("/at-since-floor", model.StatusCompleted, baseMS, baseMS+1000)
		insertBoundary("/at-since-next", model.StatusCompleted, baseMS+1, baseMS+1000)
		insertBoundary("/at-until-floor", model.StatusCompleted, baseMS+10_000, baseMS+15_000)
		insertBoundary("/at-until-next", model.StatusCompleted, baseMS+10_001, baseMS+15_000)
		insertBoundary("/at-now-floor", model.StatusCompleted, baseMS+20_000, baseMS+25_000)
		insertBoundary("/at-now-future", model.StatusOngoing, baseMS+20_001, baseMS+25_000)
		// Redated reupload: uploaded_at is in future (> at), but fetched_at is in window.
		insertBoundary("/redated-into-window", model.StatusCompleted, baseMS+99_000, baseMS+5_000)
		// Reach boundary with sub-millisecond at.
		insertBoundary("/reach-floor", model.StatusOngoing, reachBaseMS, reachBaseMS+1000)
		insertBoundary("/reach-next", model.StatusOngoing, reachBaseMS+1, reachBaseMS+1000)
		insertBoundary("/reach-before", model.StatusOngoing, reachBaseMS-1, reachBaseMS+1000)

		assertEqual(t, db, alice.ID, since, until, at)
		// Also test when until == at with sub-millisecond precision.
		assertEqual(t, db, alice.ID, since, at, at)

		// An RFC 3339 source date with a positive offset can precede year 0 in UTC.
		early := addWorkManga(t, db, src, "/early")
		if err := db.AddToLibrary(ctx, alice.ID, early); err != nil {
			t.Fatal(err)
		}
		first := time.UnixMilli(minMillis).UTC()
		if _, err := db.SyncChapters(ctx, early, []model.ChapterInfo{
			{URL: "/early/1", Name: "Chapter 1", Number: 1, UploadedAt: first.Add(-time.Hour)},
		}); err != nil {
			t.Fatal(err)
		}
		assertEqual(t, db, alice.ID, first, first.Add(time.Hour), at)
	})

	t.Run("all_manga_statuses_prefilter_equivalence", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		alice, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "status-src", Kind: model.SourcePlugin, Name: "Status", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 36 {
			m := addWorkManga(t, db, src, fmt.Sprintf("/status-pad/%d", i))
			if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
				t.Fatal(err)
			}
		}
		at := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		since := at.AddDate(0, 0, -7)
		until := at.AddDate(0, 0, 7)

		// Add one manga per valid MangaStatus with chapters inside maxForecastReach
		// but outside [since, until), so only predictable statuses should show.
		for s := model.StatusUnknown; s.Valid(); s++ {
			m := addWorkManga(t, db, src, fmt.Sprintf("/status/%d", s))
			if err := db.UpdateMangaDetails(ctx, m, model.MangaInfo{Title: fmt.Sprintf("Status %d", s), Status: s}); err != nil {
				t.Fatal(err)
			}
			if err := db.AddToLibrary(ctx, alice.ID, m); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SyncChapters(ctx, m, []model.ChapterInfo{
				{Name: "第1话", URL: fmt.Sprintf("/status/%d/1", s), Number: 1, SourceOrder: 4, UploadedAt: at.AddDate(0, 0, -45)},
				{Name: "第2话", URL: fmt.Sprintf("/status/%d/2", s), Number: 2, SourceOrder: 3, UploadedAt: at.AddDate(0, 0, -38)},
				{Name: "第3话", URL: fmt.Sprintf("/status/%d/3", s), Number: 3, SourceOrder: 2, UploadedAt: at.AddDate(0, 0, -31)},
				{Name: "第4话", URL: fmt.Sprintf("/status/%d/4", s), Number: 4, SourceOrder: 1, UploadedAt: at.AddDate(0, 0, -24)},
			}); err != nil {
				t.Fatal(err)
			}
		}
		assertEqual(t, db, alice.ID, since, until, at)
	})
}
