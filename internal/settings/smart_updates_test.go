package settings

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestSmartChecksFallback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	early := store.Prediction{Start: now.Add(6 * day), End: now.Add(7 * day)}
	if got := checkAfter(early, now, now); !got.Equal(now.Add(3 * day)) {
		t.Fatal(got)
	}
	if got := checkAfter(early, now, now.Add(4*day)); got.After(now.Add(4 * day)) {
		t.Fatal("missed fallback", got)
	}
	late := store.Prediction{Reason: "overdue", OverdueSince: now.Add(-7 * day)}
	if got := checkAfter(late, now.Add(-day), now); !got.Equal(now.Add(2 * day)) {
		t.Fatal(got)
	}
	if got := checkAfter(late, now.Add(-4*day), now); got.After(now) {
		t.Fatal("late source never checked")
	}
	if got := checkAfter(store.Prediction{}, now, now); !got.IsZero() {
		t.Fatal(got)
	}
	if got := checkAfter(store.Prediction{Reason: "irregular"}, now, now); !got.IsZero() {
		t.Fatal("irregular forecast should use the ordinary scheduler", got)
	}
}

func TestSmartChecksSharedLibrary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openDB(t)
	service, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.InstallPlugin(ctx, store.PluginRecord{ID: "fiction", Version: "1.0.0"}, []store.PluginSource{{Key: "weekly", Name: "Weekly"}})
	if err != nil {
		t.Fatal(err)
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) != 1 {
		t.Fatal(sources, err)
	}
	src := sources[0].ID
	info := model.MangaInfo{Title: "Weekly", URL: "/weekly", Status: model.StatusOngoing}
	m, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{info})
	if err != nil {
		t.Fatal(err)
	}
	id := m[0].ID
	if err := db.UpdateMangaDetails(ctx, id, info); err != nil {
		t.Fatal(err)
	}
	var chapters []model.ChapterInfo
	for i := range 5 {
		chapters = append(chapters, model.ChapterInfo{URL: fmt.Sprint(i), Name: fmt.Sprintf("第%d话", i+1), Number: float64(i + 1), SourceOrder: 4 - i, UploadedAt: time.Now().Add(-time.Duration(7*(4-i)+1) * 24 * time.Hour)})
	}
	if _, err := db.SyncChapters(ctx, id, chapters); err != nil {
		t.Fatal(err)
	}
	setup := func(uid model.UserID, smart bool) {
		if err := db.AddToLibrary(ctx, uid, id); err != nil {
			t.Fatal(err)
		}
		if _, err := service.UpdateUser(ctx, uid, func(u *User) { u.UpdateSkipUnread = false; u.UpdateSkipUnstarted = false; u.SmartUpdates = smart }); err != nil {
			t.Fatal(err)
		}
	}
	setup(local.ID, true)
	at := time.Now().UTC().Truncate(time.Millisecond)
	forecasts, err := db.Forecasts(ctx, local.ID, 0, id, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.UpdateServer(ctx, func(s *Server) { s.LibraryUpdateIntervalHours = 6 }); err != nil {
		t.Fatal(err)
	}
	if err = db.SetTaskRun(ctx, "library.update", at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Ticks are 5, 11, ..., 71, 77 hours away. The three-day probe
	// comes before the weekly release window and rounds up to hour 77.
	checks, err := service.ForecastChecks(ctx, local.ID, forecasts, at)
	if err != nil || !checks[id].Equal(at.Add(77*time.Hour)) {
		t.Fatalf("check %v %v", checks, err)
	}
	if got, err := service.ScheduledUpdateTargets(ctx); err != nil || len(got) != 0 {
		t.Fatalf("early refresh %v %v", got, err)
	}
	if got, _, err := service.LibraryUpdateTargets(ctx, local.ID, nil); err != nil || !slices.Equal(got, []model.MangaID{id}) {
		t.Fatalf("manual refresh %v %v", got, err)
	}
	other, err := db.CreateUser(ctx, "other", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	setup(other.ID, false)
	if got, err := service.ScheduledUpdateTargets(ctx); err != nil || !slices.Equal(got, []model.MangaID{id}) {
		t.Fatalf("other user %v %v", got, err)
	}
}

func TestForecastChecksScopedToForecasts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openDB(t)
	service, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateServer(ctx, func(s *Server) { s.LibraryUpdateIntervalHours = 6 }); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateUser(ctx, u.ID, func(usr *User) {
		usr.UpdateSkipUnread = false
		usr.UpdateSkipUnstarted = false
		usr.SmartUpdates = true
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InstallPlugin(ctx, store.PluginRecord{ID: "fiction", Version: "1.0.0"}, []store.PluginSource{
		{Key: "src-a", Name: "Source A"},
		{Key: "src-b", Name: "Source B"},
	}); err != nil {
		t.Fatal(err)
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) < 2 {
		t.Fatalf("sources = %+v, %v", sources, err)
	}
	srcA, srcB := sources[0].ID, sources[1].ID

	catReading, err := db.CreateCategory(ctx, u.ID, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	catArchive, err := db.CreateCategory(ctx, u.ID, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	excl := model.InclusionExclude
	if _, err := db.UpdateCategory(ctx, u.ID, catArchive.ID, store.CategoryPatch{InUpdate: &excl}); err != nil {
		t.Fatal(err)
	}

	at := time.Now().UTC().Truncate(time.Millisecond)
	if err := db.SetTaskRun(ctx, "library.update", at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	addManga := func(src model.SourceID, url, title string, inLib bool, catID model.CategoryID, count int) model.MangaID {
		t.Helper()
		info := model.MangaInfo{URL: url, Title: title, Status: model.StatusOngoing}
		ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{info})
		if err != nil {
			t.Fatal(err)
		}
		id := ms[0].ID
		if err := db.UpdateMangaDetails(ctx, id, info); err != nil {
			t.Fatal(err)
		}
		var chs []model.ChapterInfo
		for i := range count {
			chs = append(chs, model.ChapterInfo{
				URL:         fmt.Sprintf("%s/%d", url, i+1),
				Name:        fmt.Sprintf("第%d话", i+1),
				Number:      float64(i + 1),
				SourceOrder: count - i,
				UploadedAt:  at.Add(-time.Duration(7*(count-1-i)+1) * 24 * time.Hour),
			})
		}
		if _, err := db.SyncChapters(ctx, id, chs); err != nil {
			t.Fatal(err)
		}
		if inLib {
			if err := db.AddToLibrary(ctx, u.ID, id); err != nil {
				t.Fatal(err)
			}
			if catID != 0 {
				if err := db.SetMangaCategories(ctx, u.ID, id, []model.CategoryID{catID}); err != nil {
					t.Fatal(err)
				}
			}
		}
		return id
	}

	mIncluded := addManga(srcA, "/included", "Included", true, catReading.ID, 5)
	mExcluded := addManga(srcA, "/excluded", "Excluded", true, catArchive.ID, 5)
	mWorkA := addManga(srcA, "/work-a", "Work A", true, catReading.ID, 5)
	mWorkB := addManga(srcB, "/work-b", "Work B", true, catReading.ID, 4)
	mUncollected := addManga(srcA, "/uncollected", "Uncollected", false, 0, 5)

	w, _, err := db.SaveWork(ctx, u.ID, 0, 0, mWorkA, []model.MangaID{mWorkA, mWorkB})
	if err != nil {
		t.Fatal(err)
	}

	fullForecasts, err := db.Forecasts(ctx, u.ID, 0, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	fullChecks, err := service.ForecastChecks(ctx, u.ID, fullForecasts, at)
	if err != nil {
		t.Fatal(err)
	}
	if fullChecks[mIncluded].IsZero() || !fullChecks[mExcluded].IsZero() || fullChecks[mWorkA].IsZero() || fullChecks[mWorkB].IsZero() {
		t.Fatalf("unexpected full checks: %v", fullChecks)
	}

	// Single-manga detail check matches full-library result for that manga.
	detailForecasts, err := db.Forecasts(ctx, u.ID, 0, mIncluded, at)
	if err != nil {
		t.Fatal(err)
	}
	detailChecks, err := service.ForecastChecks(ctx, u.ID, detailForecasts, at)
	if err != nil || len(detailChecks) != 1 || !detailChecks[mIncluded].Equal(fullChecks[mIncluded]) {
		t.Fatalf("detail checks = %v, want %v (err=%v)", detailChecks, fullChecks[mIncluded], err)
	}

	// Excluded-category manga remains excluded when scoped.
	exclForecasts, err := db.Forecasts(ctx, u.ID, 0, mExcluded, at)
	if err != nil {
		t.Fatal(err)
	}
	exclChecks, err := service.ForecastChecks(ctx, u.ID, exclForecasts, at)
	if err != nil || len(exclChecks) != 0 {
		t.Fatalf("excluded checks = %v, err=%v", exclChecks, err)
	}

	// Dual-source work detail checks match full-library results for both members.
	workForecasts, err := db.Forecasts(ctx, u.ID, w.ID, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	workChecks, err := service.ForecastChecks(ctx, u.ID, workForecasts, at)
	if err != nil || len(workChecks) != 2 || !workChecks[mWorkA].Equal(fullChecks[mWorkA]) || !workChecks[mWorkB].Equal(fullChecks[mWorkB]) {
		t.Fatalf("work checks = %v, want A=%v B=%v (err=%v)", workChecks, fullChecks[mWorkA], fullChecks[mWorkB], err)
	}

	// Uncollected manga is not scheduled.
	uncolForecasts, err := db.Forecasts(ctx, u.ID, 0, mUncollected, at)
	if err != nil {
		t.Fatal(err)
	}
	uncolChecks, err := service.ForecastChecks(ctx, u.ID, uncolForecasts, at)
	if err != nil || len(uncolChecks) != 0 {
		t.Fatalf("uncollected checks = %v, err=%v", uncolChecks, err)
	}

	// Empty forecasts return nil.
	if empty, err := service.ForecastChecks(ctx, u.ID, nil, at); err != nil || len(empty) != 0 {
		t.Fatalf("empty checks = %v, err=%v", empty, err)
	}
}
