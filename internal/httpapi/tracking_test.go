package httpapi

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

func TestMangaTrackEndpointsNotifyAllWorkMembers(t *testing.T) {
	t.Parallel()
	al := trackingtest.NewAniList(t)
	e := newEnv(t, func(cfg *Config) {
		cfg.Tracking = tracking.New(cfg.DB, nil, tracking.NewAniList(al.Config()))
	})
	login := e.setupAdmin()
	tok := login.AccessToken
	uid := model.UserID(login.User.ID)

	a, _ := e.seedManga("alpha", 3)
	b, _ := e.seedManga("beta", 2)
	if _, _, err := e.db.SaveWork(t.Context(), uid, 0, 0, model.MangaID(a), []model.MangaID{model.MangaID(a), model.MangaID(b)}); err != nil {
		t.Fatal(err)
	}
	e.want(200, "POST", fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), tok, api.TrackerLogin{Token: "al-token"}, nil)

	ch, unsub := e.s.bus.Subscribe(uid)
	defer unsub()

	nextMangaEvent := func(label string) []int64 {
		t.Helper()
		for {
			select {
			case ev := <-ch:
				if ev.Type == api.EventManga && ev.Changed != nil {
					return ev.Changed.MangaIDs
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: timed out waiting for manga change event", label)
			}
		}
	}

	wantMembers := []int64{a, b}

	// Bind via manga-level endpoint returns api.Track and notifies all work members.
	var bound api.Track
	e.want(200, "POST", fmt.Sprintf("/api/v1/manga/%d/tracks", a), tok, api.TrackBind{
		TrackerID: int64(model.TrackerAniList), RemoteID: 1001,
	}, &bound)
	if bound.MangaID != a || bound.RemoteID != 1001 {
		t.Fatalf("bind response = %+v", bound)
	}
	if got := nextMangaEvent("bind"); !slices.Equal(got, wantMembers) {
		t.Fatalf("bind event manga IDs = %v, want %v", got, wantMembers)
	}

	// Conflicting bind on member B returns HTTP 409.
	e.want(409, "POST", fmt.Sprintf("/api/v1/manga/%d/tracks", b), tok, api.TrackBind{
		TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
	}, nil)

	// Patch via manga-level endpoint returns api.Track and notifies all work members.
	var patched api.Track
	e.want(200, "PATCH", fmt.Sprintf("/api/v1/tracks/%d", bound.ID), tok, api.TrackPatch{
		LastChapterRead: ptr(10.0),
	}, &patched)
	if patched.MangaID != a || patched.LastChapterRead != 10 {
		t.Fatalf("patch response = %+v", patched)
	}
	if got := nextMangaEvent("patch"); !slices.Equal(got, wantMembers) {
		t.Fatalf("patch event manga IDs = %v, want %v", got, wantMembers)
	}

	// Refresh via manga-level endpoint returns api.Track and notifies all work members.
	var refreshed api.Track
	e.want(200, "POST", fmt.Sprintf("/api/v1/tracks/%d/refresh", bound.ID), tok, nil, &refreshed)
	if refreshed.MangaID != a || refreshed.LastChapterRead != 10 {
		t.Fatalf("refresh response = %+v", refreshed)
	}
	if got := nextMangaEvent("refresh"); !slices.Equal(got, wantMembers) {
		t.Fatalf("refresh event manga IDs = %v, want %v", got, wantMembers)
	}

	// Unbind via manga-level endpoint notifies all work members.
	e.want(204, "DELETE", fmt.Sprintf("/api/v1/tracks/%d?remote=true", bound.ID), tok, nil, nil)
	if got := nextMangaEvent("unbind"); !slices.Equal(got, wantMembers) {
		t.Fatalf("unbind event manga IDs = %v, want %v", got, wantMembers)
	}
}

func TestTrackerAuthorizeAndOAuthLogin(t *testing.T) {
	t.Parallel()
	mal := trackingtest.NewMyAnimeList(t)
	bgm := trackingtest.NewBangumi(t)
	al := trackingtest.NewAniList(t)
	e := newEnv(t, func(cfg *Config) {
		cfg.Tracking = tracking.New(cfg.DB, nil,
			tracking.NewAniList(al.Config()),
			tracking.NewBangumi(bgm.Config()),
			tracking.NewMyAnimeList(mal.Config()),
		)
	})
	admin := e.setupAdmin()
	adminTok := admin.AccessToken
	e.want(http.StatusCreated, http.MethodPost, "/api/v1/users", adminTok,
		api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}, nil)
	readerTok := e.login("reader", "reader-pass").AccessToken

	// Authorize accepts empty body and {}, rejects unknown fields and unknown tracker.
	var authA, authB, authAL api.TrackerAuth
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/authorize", model.TrackerMyAnimeList), readerTok, nil, &authA)
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/authorize", model.TrackerMyAnimeList), adminTok, "{}", &authB)
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/authorize", model.TrackerAniList), readerTok, nil, &authAL)
	e.want(http.StatusBadRequest, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/authorize", model.TrackerMyAnimeList), readerTok, `{"extra":1}`, nil)
	e.want(http.StatusNotFound, http.MethodPost, "/api/v1/trackers/99/authorize", readerTok, nil, nil)
	if !authA.RequireState || !authB.RequireState {
		t.Fatalf("MAL authorize must set requireState=true, got A=%v B=%v", authA.RequireState, authB.RequireState)
	}
	if authAL.AuthURL == "" || authAL.RequireState {
		t.Fatalf("AniList authorize = %+v, want non-empty authUrl with requireState=false", authAL)
	}

	uA, err := url.Parse(authA.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	uB, err := url.Parse(authB.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if uA.Query().Get("code_challenge") == uB.Query().Get("code_challenge") || uA.Query().Get("state") == uB.Query().Get("state") {
		t.Fatalf("authorize URLs must have distinct PKCE challenge and state")
	}

	// Cross-user submission is rejected with 400 before reaching MAL /token.
	cbA := mal.Authorize(t, authA.AuthURL)
	var ae api.Error
	e.want(http.StatusBadRequest, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerMyAnimeList),
		adminTok, api.TrackerLogin{CallbackURL: cbA, RequireState: true}, &ae)
	if ae.Code != api.CodeInvalid {
		t.Fatalf("cross-user code = %q, want %q", ae.Code, api.CodeInvalid)
	}
	if mal.TokenRequests() != 0 {
		t.Fatalf("token requests after cross-user = %d, want 0", mal.TokenRequests())
	}

	// Owner completes login once; replay is rejected.
	var loggedIn api.Tracker
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerMyAnimeList),
		readerTok, api.TrackerLogin{CallbackURL: cbA, RequireState: true}, &loggedIn)
	if !loggedIn.LoggedIn {
		t.Fatalf("owner login = %+v", loggedIn)
	}
	e.want(http.StatusBadRequest, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerMyAnimeList),
		readerTok, api.TrackerLogin{CallbackURL: cbA, RequireState: true}, nil)

	// Legacy desktop client path: GET /api/v1/trackers -> overwrite state with client hex -> POST /login without requireState.
	var trackers []api.Tracker
	e.want(http.StatusOK, http.MethodGet, "/api/v1/trackers", adminTok, nil, &trackers)
	var legacyMAL, legacyBGM string
	for _, tr := range trackers {
		switch model.TrackerID(tr.ID) {
		case model.TrackerMyAnimeList:
			legacyMAL = tr.AuthURL
		case model.TrackerBangumi:
			legacyBGM = tr.AuthURL
		}
	}
	withClientState := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("state", "0123456789abcdef0123456789abcdef")
		u.RawQuery = q.Encode()
		return u.String()
	}
	cbLegacyMAL := mal.Authorize(t, withClientState(legacyMAL))
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerMyAnimeList),
		adminTok, api.TrackerLogin{CallbackURL: cbLegacyMAL}, &loggedIn)
	if !loggedIn.LoggedIn {
		t.Fatalf("legacy MAL login = %+v", loggedIn)
	}
	cbLegacyBGM := bgm.Authorize(t, withClientState(legacyBGM))
	e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerBangumi),
		adminTok, api.TrackerLogin{CallbackURL: cbLegacyBGM}, &loggedIn)
	if !loggedIn.LoggedIn {
		t.Fatalf("legacy Bangumi login = %+v", loggedIn)
	}
}
