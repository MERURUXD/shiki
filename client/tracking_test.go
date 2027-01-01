package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/store/storetest"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

func TestTracking(t *testing.T) {
	t.Parallel()
	for _, tcp := range []bool{false, true} {
		t.Run(map[bool]string{false: "in-process", true: "tcp"}[tcp], func(t *testing.T) { testTracking(t, tcp) })
	}
}

func testTracking(t *testing.T, tcp bool) {
	ctx := context.Background()
	db := storetest.Open(t)
	set, err := settings.Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	al, bgm := trackingtest.NewAniList(t), trackingtest.NewBangumi(t)
	h := httpapi.New(httpapi.Config{DB: db, Settings: set, SetupToken: "tok",
		Tracking: tracking.New(db, nil, tracking.NewAniList(al.Config()), tracking.NewBangumi(bgm.Config()))})
	t.Cleanup(h.Close)
	newClient := func() *client.Client { return client.NewInProcess(h) }
	if tcp {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		newClient = func() *client.Client { return client.New(srv.URL, srv.Client()) }
	}
	admin := newClient()
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader := newClient()
	if _, err := reader.Login(ctx, "reader", "reader-pass"); err != nil {
		t.Fatal(err)
	}
	evCtx, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
	readerEvents := must[<-chan api.Event](t)(reader.Events(evCtx))
	// trackersChanged waits for the reader to be told to reload trackers.
	trackersChanged := func(step string) {
		t.Helper()
		for {
			ev := nextChange(t, readerEvents)
			if ev.Type == api.EventTrackers {
				if len(ev.Changed.MangaIDs) != 0 {
					t.Fatalf("%s: %+v", step, ev.Changed)
				}
				return
			}
		}
	}
	src, _ := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, _ := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/m", Title: "Fictional Moon"}})
	manga := int64(ms[0].ID)

	trackers := must[[]api.Tracker](t)(reader.Trackers(ctx))
	if len(trackers) != 2 || trackers[0].ID != 2 || trackers[1].ID != 5 || trackers[0].LoggedIn || trackers[0].AuthURL == "" ||
		!trackers[0].SupportsDeletion || trackers[1].SupportsReadingDates || len(trackers[1].Statuses) != 5 {
		t.Fatalf("trackers = %+v", trackers)
	}
	if _, err := reader.LoginTracker(ctx, 2, api.TrackerLogin{}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("login with nothing: %v", err)
	}
	if _, err := reader.LoginTracker(ctx, 99, api.TrackerLogin{Token: "x"}); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unknown tracker: %v", err)
	}
	if _, err := reader.BindTrack(ctx, manga, api.TrackBind{TrackerID: 2, RemoteID: 1001}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bind before login: %v", err)
	}
	// A backup's tracking entries: AniList and Bangumi are supported, MAL
	// is not and is never reported.
	var entries []byte
	for _, e := range []mihon.Tracking{{SyncID: 2, MediaID: 1001}, {SyncID: 5, MediaID: 2001}, {SyncID: 1, MediaID: 3001}} {
		entries = mihon.AppendTracking(entries, e)
	}
	var file bytes.Buffer
	if err := mihon.Encode(&file, &mihon.Backup{Manga: []mihon.Manga{{Source: 42, URL: "/m", Title: "Fictional Moon", Unknown: entries}}}); err != nil {
		t.Fatal(err)
	}
	missingTrackers := func() []api.MissingTracker {
		t.Helper()
		return must[api.BackupValidation](t)(reader.ValidateBackup(ctx, file.Bytes())).MissingTrackers
	}
	if got := missingTrackers(); len(got) != 2 || got[0].ID != 2 || got[1].ID != 5 || got[0].Name == "" {
		t.Fatalf("missing trackers before login = %+v", got)
	}
	tr := must[api.Tracker](t)(reader.LoginTracker(ctx, 2, api.TrackerLogin{Token: "al-token"}))
	trackersChanged("login")
	if got := missingTrackers(); len(got) != 1 || got[0].ID != 5 {
		t.Fatalf("missing trackers after AniList login = %+v", got)
	}
	if raw, _ := json.Marshal(tr); !tr.LoggedIn || strings.Contains(string(raw), "al-token") {
		t.Fatalf("login reply %s", raw)
	}
	// Search works without a login too.
	res := must[[]api.TrackSearchResult](t)(reader.SearchTracker(ctx, 5, "虚构"))
	if len(res) != 1 || res[0].RemoteID != 2001 || res[0].Title != "虚构之月" {
		t.Fatalf("search = %+v", res)
	}

	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(reader.Events(evCtx))
	bound := must[api.Track](t)(reader.BindTrack(ctx, manga, api.TrackBind{TrackerID: 2, RemoteID: 1001}))
	if ev := nextChange(t, events); ev.Type != api.EventManga || !slices.Equal(ev.Changed.MangaIDs, []int64{manga}) {
		t.Fatalf("bind event %s %+v", ev.Type, ev.Changed)
	}
	if bound.MangaID != manga || bound.TrackerID != 2 || bound.Status != 5 || bound.StartDate != "" || bound.DisplayScore != "0" {
		t.Fatalf("bound = %+v", bound) // nothing read: planned
	}
	eight, ch := "8", 4.0
	up := must[api.Track](t)(reader.UpdateTrack(ctx, bound.ID, api.TrackPatch{Score: &eight, LastChapterRead: &ch}))
	if up.DisplayScore != "8" || up.Score != 80 || up.Status != 1 || up.LastChapterRead != 4 {
		t.Fatalf("updated = %+v", up)
	}
	if e, _ := al.Entry(1001); e.Score != 80 || e.Progress != 4 || e.Status != "CURRENT" {
		t.Fatalf("remote = %+v", e)
	}
	// Reading dates are days.
	start, none, bad := "2024-03-02", "", "2024-03-02T10:00:00Z"
	if up := must[api.Track](t)(reader.UpdateTrack(ctx, bound.ID, api.TrackPatch{StartDate: &start})); up.StartDate != start {
		t.Fatalf("start date = %q", up.StartDate)
	}
	if e, _ := al.Entry(1001); e.Started != [3]int{2024, 3, 2} {
		t.Fatalf("remote start = %v", e.Started)
	}
	if _, err := reader.UpdateTrack(ctx, bound.ID, api.TrackPatch{StartDate: &bad}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("an instant for a day: %v", err)
	}
	if up := must[api.Track](t)(reader.UpdateTrack(ctx, bound.ID, api.TrackPatch{StartDate: &none})); up.StartDate != "" {
		t.Fatalf("cleared start date = %q", up.StartDate)
	}
	if got := must[[]api.Track](t)(reader.Tracks(ctx, manga)); len(got) != 1 || got[0].ID != bound.ID {
		t.Fatalf("tracks of the manga = %+v", got)
	}
	if _, err := reader.Tracks(ctx, -1); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bad manga id: %v", err)
	}

	// Records are the caller's own.
	if got := must[[]api.Track](t)(admin.Tracks(ctx)); len(got) != 0 {
		t.Fatalf("admin sees %+v", got)
	}
	if _, err := admin.RefreshTrack(ctx, bound.ID); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("admin refreshes the reader's record: %v", err)
	}

	// A token revoked on the tracker shows as expired, not as the
	// caller's own session failing.
	al.SetToken("revoked")
	if _, err := reader.RefreshTrack(ctx, bound.ID); !client.IsCode(err, api.CodeUpstream) {
		t.Fatalf("refresh with a revoked token: %v", err)
	}
	if trackers := must[[]api.Tracker](t)(reader.Trackers(ctx)); !trackers[0].TokenExpired {
		t.Fatalf("trackers = %+v", trackers)
	}
	trackersChanged("token refused")
	al.SetToken("al-token")
	must[api.Tracker](t)(reader.LoginTracker(ctx, 2, api.TrackerLogin{Token: "al-token"}))
	trackersChanged("login again")

	if err := reader.UnbindTrack(ctx, bound.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := al.Entry(1001); ok {
		t.Fatal("the remote entry stayed")
	}
	if err := reader.LogoutTracker(ctx, 2); err != nil {
		t.Fatal(err)
	}
	trackersChanged("logout")
	if trackers := must[[]api.Tracker](t)(reader.Trackers(ctx)); trackers[0].LoggedIn {
		t.Fatalf("after logout = %+v", trackers[0])
	}
}

func TestTrackingAuthorizeAndOAuthLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	set, err := settings.Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	mal, bgm, al := trackingtest.NewMyAnimeList(t), trackingtest.NewBangumi(t), trackingtest.NewAniList(t)
	h := httpapi.New(httpapi.Config{
		DB: db, Settings: set, SetupToken: "tok",
		Tracking: tracking.New(db, nil, tracking.NewAniList(al.Config()), tracking.NewBangumi(bgm.Config()), tracking.NewMyAnimeList(mal.Config())),
	})
	t.Cleanup(h.Close)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	admin := client.New(srv.URL, srv.Client())
	if info := must[api.ServerInfo](t)(admin.Info(ctx)); info.APILevel < 32 {
		t.Fatalf("tracker authorize requires API level 32, got %d", info.APILevel)
	}
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader := client.New(srv.URL, srv.Client())
	if _, err := reader.Login(ctx, "reader", "reader-pass"); err != nil {
		t.Fatal(err)
	}

	authA := must[api.TrackerAuth](t)(reader.AuthorizeTracker(ctx, int64(model.TrackerMyAnimeList)))
	authAdmin := must[api.TrackerAuth](t)(admin.AuthorizeTracker(ctx, int64(model.TrackerMyAnimeList)))
	if authA.AuthURL == "" || authAdmin.AuthURL == "" || authA.AuthURL == authAdmin.AuthURL {
		t.Fatalf("expected distinct per-user authorize URLs, got %q vs %q", authA.AuthURL, authAdmin.AuthURL)
	}
	if !authA.RequireState || !authAdmin.RequireState {
		t.Fatalf("expected RequireState=true for MAL, got reader=%v admin=%v", authA.RequireState, authAdmin.RequireState)
	}
	cbA := mal.Authorize(t, authA.AuthURL)
	if _, err := admin.LoginTracker(ctx, int64(model.TrackerMyAnimeList), api.TrackerLogin{CallbackURL: cbA, RequireState: authA.RequireState}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("cross-user login = %v, want CodeInvalid", err)
	}
	if mal.TokenRequests() != 0 {
		t.Fatalf("token requests after cross-user = %d, want 0", mal.TokenRequests())
	}
	tr := must[api.Tracker](t)(reader.LoginTracker(ctx, int64(model.TrackerMyAnimeList), api.TrackerLogin{CallbackURL: cbA, RequireState: authA.RequireState}))
	if !tr.LoggedIn {
		t.Fatalf("reader MAL login = %+v", tr)
	}
	if _, err := reader.LoginTracker(ctx, int64(model.TrackerMyAnimeList), api.TrackerLogin{CallbackURL: cbA, RequireState: authA.RequireState}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("replay login = %v, want CodeInvalid", err)
	}

	// Bangumi via AuthorizeTracker + RequireState.
	bgmAuth := must[api.TrackerAuth](t)(reader.AuthorizeTracker(ctx, int64(model.TrackerBangumi)))
	if !bgmAuth.RequireState {
		t.Fatalf("expected RequireState=true for Bangumi, got %+v", bgmAuth)
	}
	cbBgm := bgm.Authorize(t, bgmAuth.AuthURL)
	trBgm := must[api.Tracker](t)(reader.LoginTracker(ctx, int64(model.TrackerBangumi), api.TrackerLogin{CallbackURL: cbBgm, RequireState: bgmAuth.RequireState}))
	if !trBgm.LoggedIn {
		t.Fatalf("reader Bangumi login = %+v", trBgm)
	}

	// AniList (implicit grant) reports RequireState=false so passing auth.RequireState succeeds.
	alAuth := must[api.TrackerAuth](t)(reader.AuthorizeTracker(ctx, int64(model.TrackerAniList)))
	if alAuth.AuthURL == "" || alAuth.RequireState {
		t.Fatalf("AniList AuthorizeTracker = %+v, want non-empty AuthURL with RequireState=false", alAuth)
	}
	alCB := "http://127.0.0.1:4581/tracker/anilist#access_token=" + al.Token + "&expires_in=3600"
	trAL := must[api.Tracker](t)(reader.LoginTracker(ctx, int64(model.TrackerAniList), api.TrackerLogin{CallbackURL: alCB, RequireState: alAuth.RequireState}))
	if !trAL.LoggedIn {
		t.Fatalf("reader AniList login = %+v", trAL)
	}
}
