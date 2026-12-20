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
