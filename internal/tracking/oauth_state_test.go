package tracking_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store/storetest"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

type oauthTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *oauthTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *oauthTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newOAuthTestEnv(t *testing.T) (context.Context, *tracking.Service, *trackingtest.MyAnimeList, *trackingtest.Bangumi, model.UserID, model.UserID, *bytes.Buffer, *oauthTestClock) {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	mal := trackingtest.NewMyAnimeList(t)
	bgm := trackingtest.NewBangumi(t)
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := tracking.New(db, log, tracking.NewBangumi(bgm.Config()), tracking.NewMyAnimeList(mal.Config()))
	clock := &oauthTestClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	svc.SetNowForTest(clock.Now)
	userA, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	userB, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	return ctx, svc, mal, bgm, userA.ID, userB.ID, logs, clock
}

func parseQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return u.Query()
}

func TestOAuthPKCEAndStateIsolation(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, bgm, userA, userB, _, _ := newOAuthTestEnv(t)

	authA1, reqA1, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil || !reqA1 {
		t.Fatalf("authorize A1: req=%v err=%v", reqA1, err)
	}
	authA2, reqA2, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil || !reqA2 {
		t.Fatalf("authorize A2: req=%v err=%v", reqA2, err)
	}
	authB, reqB, err := svc.Authorize(ctx, userB, model.TrackerMyAnimeList)
	if err != nil || !reqB {
		t.Fatalf("authorize B: req=%v err=%v", reqB, err)
	}

	qA1, qA2, qB := parseQuery(t, authA1), parseQuery(t, authA2), parseQuery(t, authB)
	chalA1, stateA1 := qA1.Get("code_challenge"), qA1.Get("state")
	chalA2, stateA2 := qA2.Get("code_challenge"), qA2.Get("state")
	chalB, stateB := qB.Get("code_challenge"), qB.Get("state")

	for name, chal := range map[string]string{"A1": chalA1, "A2": chalA2, "B": chalB} {
		if len(chal) < 43 || len(chal) > 128 {
			t.Fatalf("PKCE verifier %s length = %d, want 43..128", name, len(chal))
		}
	}
	if chalA1 == chalB || chalA1 == chalA2 || chalA2 == chalB {
		t.Fatal("PKCE code_challenge values must be unique across users and consecutive attempts")
	}
	if stateA1 == "" || stateA2 == "" || stateB == "" {
		t.Fatal("MyAnimeList Authorize must emit non-empty state")
	}
	if stateA1 == stateB || stateA1 == stateA2 || stateA2 == stateB {
		t.Fatal("MyAnimeList state values must be unique across users and consecutive attempts")
	}

	// Both users can complete interleaved logins with their independent PKCE verifiers.
	cbA := mal.Authorize(t, authA1)
	cbB := mal.Authorize(t, authB)
	if st, err := svc.LoginWithOptions(ctx, userB, model.TrackerMyAnimeList, cbB, "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
		t.Fatalf("userB login: %+v, %v", st, err)
	}
	if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbA, "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
		t.Fatalf("userA login: %+v, %v", st, err)
	}

	// Bangumi also issues distinct per-user, per-attempt states.
	bgmA1, bgmReq1, err := svc.Authorize(ctx, userA, model.TrackerBangumi)
	if err != nil || !bgmReq1 {
		t.Fatalf("authorize bgm A1: req=%v err=%v", bgmReq1, err)
	}
	bgmA2, bgmReq2, err := svc.Authorize(ctx, userA, model.TrackerBangumi)
	if err != nil || !bgmReq2 {
		t.Fatalf("authorize bgm A2: req=%v err=%v", bgmReq2, err)
	}
	bgmB, bgmReqB, err := svc.Authorize(ctx, userB, model.TrackerBangumi)
	if err != nil || !bgmReqB {
		t.Fatalf("authorize bgm B: req=%v err=%v", bgmReqB, err)
	}
	bsA1, bsA2, bsB := parseQuery(t, bgmA1).Get("state"), parseQuery(t, bgmA2).Get("state"), parseQuery(t, bgmB).Get("state")
	if bsA1 == "" || bsA2 == "" || bsB == "" || bsA1 == bsA2 || bsA1 == bsB || bsA2 == bsB {
		t.Fatal("Bangumi state values must be non-empty and unique")
	}
	cbBgmA := bgm.Authorize(t, bgmA1)
	if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, cbBgmA, "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
		t.Fatalf("userA Bangumi login: %+v, %v", st, err)
	}
}

func TestOAuthStateUserBindingAndReplay(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, bgm, userA, userB, _, _ := newOAuthTestEnv(t)

	// MyAnimeList: userB submits userA's callback URL (both strict and legacy modes).
	authMAL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	cbMAL := mal.Authorize(t, authMAL)
	for _, requireState := range []bool{true, false} {
		if _, err := svc.LoginWithOptions(ctx, userB, model.TrackerMyAnimeList, cbMAL, "", tracking.LoginOptions{RequireState: requireState}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("MAL cross-user (requireState=%v) = %v, want ErrInvalid", requireState, err)
		}
	}
	if got := mal.TokenRequests(); got != 0 {
		t.Fatalf("MAL token requests after cross-user rejection = %d, want 0", got)
	}

	// Cross-tracker submission (MAL state sent to Bangumi) is rejected before upstream.
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, cbMAL, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("cross-tracker login = %v, want ErrInvalid", err)
	}
	if got := bgm.TokenRequests(); got != 0 {
		t.Fatalf("Bangumi token requests after cross-tracker rejection = %d, want 0", got)
	}

	// userA's pending state survived userB's attempt and succeeds once.
	if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbMAL, "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
		t.Fatalf("userA MAL login = %+v, %v", st, err)
	}
	if got := mal.TokenRequests(); got != 1 {
		t.Fatalf("MAL token requests after valid login = %d, want 1", got)
	}

	// Replaying the same state is rejected in both strict and legacy modes without touching upstream.
	for _, requireState := range []bool{true, false} {
		if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbMAL, "", tracking.LoginOptions{RequireState: requireState}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("MAL replay (requireState=%v) = %v, want ErrInvalid", requireState, err)
		}
	}
	if got := mal.TokenRequests(); got != 1 {
		t.Fatalf("MAL token requests after replay = %d, want 1", got)
	}

	// Bangumi: userB submits userA's callback URL, then userA succeeds once, then replay fails.
	authBGM, _, err := svc.Authorize(ctx, userA, model.TrackerBangumi)
	if err != nil {
		t.Fatal(err)
	}
	cbBGM := bgm.Authorize(t, authBGM)
	if _, err := svc.LoginWithOptions(ctx, userB, model.TrackerBangumi, cbBGM, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("Bangumi cross-user = %v, want ErrInvalid", err)
	}
	if got := bgm.TokenRequests(); got != 0 {
		t.Fatalf("Bangumi token requests after cross-user = %d, want 0", got)
	}
	if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, cbBGM, "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
		t.Fatalf("userA Bangumi login = %+v, %v", st, err)
	}
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, cbBGM, "", tracking.LoginOptions{RequireState: false}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("Bangumi replay = %v, want ErrInvalid", err)
	}
	if got := bgm.TokenRequests(); got != 1 {
		t.Fatalf("Bangumi token requests after replay = %d, want 1", got)
	}
}

func TestOAuthStateMissingForgedAndExpired(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, bgm, userA, _, _, clock := newOAuthTestEnv(t)

	// Missing state and forged non-prefixed state rejected in strict mode.
	for _, tc := range []struct {
		name      string
		trackerID model.TrackerID
		cb        string
		strict    bool
	}{
		{"mal_missing_strict", model.TrackerMyAnimeList, "http://127.0.0.1:4581/tracker/myanimelist?code=mal-code-1", true},
		{"mal_forged_strict", model.TrackerMyAnimeList, "http://127.0.0.1:4581/tracker/myanimelist?code=mal-code-1&state=forged", true},
		{"mal_forged_prefixed_legacy", model.TrackerMyAnimeList, "http://127.0.0.1:4581/tracker/myanimelist?code=mal-code-1&state=shiki1.forged", false},
		{"bgm_missing_strict", model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code", true},
		{"bgm_forged_strict", model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code&state=forged", true},
		{"bgm_forged_prefixed_legacy", model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code&state=shiki1.forged", false},
	} {
		if _, err := svc.LoginWithOptions(ctx, userA, tc.trackerID, tc.cb, "", tracking.LoginOptions{RequireState: tc.strict}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s = %v, want ErrInvalid", tc.name, err)
		}
	}
	if mal.TokenRequests() != 0 || bgm.TokenRequests() != 0 {
		t.Fatalf("token requests reached upstream: mal=%d bgm=%d", mal.TokenRequests(), bgm.TokenRequests())
	}

	// Expired state rejected for both MAL and Bangumi before touching upstream.
	authMAL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	cbMAL := mal.Authorize(t, authMAL)
	authBGM, _, err := svc.Authorize(ctx, userA, model.TrackerBangumi)
	if err != nil {
		t.Fatal(err)
	}
	cbBGM := bgm.Authorize(t, authBGM)

	clock.Advance(tracking.OAuthFlowTTLForTest + time.Second)
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbMAL, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("expired MAL = %v, want ErrInvalid", err)
	}
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, cbBGM, "", tracking.LoginOptions{RequireState: false}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("expired Bangumi = %v, want ErrInvalid", err)
	}
	if mal.TokenRequests() != 0 || bgm.TokenRequests() != 0 {
		t.Fatalf("expired states reached upstream: mal=%d bgm=%d", mal.TokenRequests(), bgm.TokenRequests())
	}

	// RequireState with pasted token is rejected.
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, "", "some-token", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("requireState with token = %v, want ErrInvalid", err)
	}
}

func TestOAuthFlowPerUserCapAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, _, userA, _, _, _ := newOAuthTestEnv(t)

	// Per-user cap (5): issuing 6 states evicts the 1st while keeping 2..6.
	cbs := make([]string, tracking.MaxPendingFlowsPerUserForTest+1)
	for i := range cbs {
		authURL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
		if err != nil {
			t.Fatalf("authorize %d: %v", i, err)
		}
		cbs[i] = mal.Authorize(t, authURL)
	}
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbs[0], "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("evicted oldest state = %v, want ErrInvalid", err)
	}
	if mal.TokenRequests() != 0 {
		t.Fatalf("evicted oldest state reached upstream (%d)", mal.TokenRequests())
	}
	for i := 1; i < len(cbs); i++ {
		if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cbs[i], "", tracking.LoginOptions{RequireState: true}); err != nil || !st.LoggedIn {
			t.Fatalf("state %d login = (%+v, %v)", i, st, err)
		}
	}

	// Concurrent race on the same state: exactly one goroutine succeeds.
	beforeReqs := mal.TokenRequests()
	authURL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	cb := mal.Authorize(t, authURL)
	const workers = 12
	var okCount, invalidCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			_, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cb, "", tracking.LoginOptions{RequireState: true})
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, model.ErrInvalid):
				invalidCount.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 || invalidCount.Load() != workers-1 {
		t.Fatalf("concurrent consume: ok=%d invalid=%d, want 1 and %d", okCount.Load(), invalidCount.Load(), workers-1)
	}
	if got := mal.TokenRequests() - beforeReqs; got != 1 {
		t.Fatalf("concurrent consume reached upstream %d times, want 1", got)
	}
}

func TestOAuthLegacyDesktopClientCompatibility(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, bgm, userA, _, logs, _ := newOAuthTestEnv(t)

	// Simulate legacy sukimi-desktop:
	// 1. Read AuthURL from Trackers() (GET /api/v1/trackers).
	// 2. Overwrite state with a 16-byte random hex value (oauthcb.Listen).
	// 3. Submit callback URL via Login() without RequireState.
	overwriteClientState := func(raw string) string {
		t.Helper()
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("state", hex.EncodeToString(b[:]))
		u.RawQuery = q.Encode()
		return u.String()
	}

	all, err := svc.Trackers(ctx, userA)
	if err != nil {
		t.Fatal(err)
	}
	var malURL, bgmURL string
	for _, st := range all {
		switch st.ID {
		case model.TrackerMyAnimeList:
			malURL = st.AuthURL
		case model.TrackerBangumi:
			bgmURL = st.AuthURL
		}
	}

	cbMAL := mal.Authorize(t, overwriteClientState(malURL))
	if st, err := svc.Login(ctx, userA, model.TrackerMyAnimeList, cbMAL, ""); err != nil || !st.LoggedIn {
		t.Fatalf("legacy MAL login: %+v, %v", st, err)
	}

	cbBGM := bgm.Authorize(t, overwriteClientState(bgmURL))
	if st, err := svc.Login(ctx, userA, model.TrackerBangumi, cbBGM, ""); err != nil || !st.LoggedIn {
		t.Fatalf("legacy Bangumi login: %+v, %v", st, err)
	}

	if !strings.Contains(logs.String(), "mode=legacy") {
		t.Fatalf("legacy login logs missing mode=legacy:\n%s", logs.String())
	}
}

func TestOAuthLogsAndErrorsRedactSecrets(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, _, userA, userB, logs, _ := newOAuthTestEnv(t)

	authURL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	q := parseQuery(t, authURL)
	state := q.Get("state")
	verifier := q.Get("code_challenge")
	cb := mal.Authorize(t, authURL)
	code := parseQuery(t, cb).Get("code")

	_, crossErr := svc.LoginWithOptions(ctx, userB, model.TrackerMyAnimeList, cb, "", tracking.LoginOptions{RequireState: true})
	if !errors.Is(crossErr, model.ErrInvalid) {
		t.Fatalf("cross-user err = %v", crossErr)
	}
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, cb, "", tracking.LoginOptions{RequireState: true}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(logs.String(), "mode=state") {
		t.Fatalf("state login logs missing mode=state:\n%s", logs.String())
	}
	logged := logs.String() + "\n" + crossErr.Error()
	for name, secret := range map[string]string{
		"state":        state,
		"verifier":     verifier,
		"code":         code,
		"access_token": "mal-access-1",
		"refresh":      "mal-refresh-1",
	} {
		if secret != "" && strings.Contains(logged, secret) {
			t.Fatalf("%s leaked into logs or error message", name)
		}
	}
}

func TestOAuthRequireStateRejectedOnUnsupportedTracker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	al := trackingtest.NewAniList(t)
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := tracking.New(db, log, tracking.NewAniList(al.Config()))
	user, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}

	authURL, requireState, err := svc.Authorize(ctx, user.ID, model.TrackerAniList)
	if err != nil {
		t.Fatal(err)
	}
	if authURL == "" || requireState {
		t.Fatalf("AniList Authorize = (%q, requireState=%v), want non-empty URL with requireState=false", authURL, requireState)
	}

	cb := "http://127.0.0.1:4581/tracker/anilist#access_token=" + al.Token + "&expires_in=3600"
	if _, err := svc.LoginWithOptions(ctx, user.ID, model.TrackerAniList, cb, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "tracker does not support OAuth state") {
		t.Fatalf("AniList with RequireState=true = %v, want ErrInvalid (unsupported OAuth state)", err)
	}

	// Using RequireState from Authorize (false), AniList implicit callback login continues to work.
	if st, err := svc.LoginWithOptions(ctx, user.ID, model.TrackerAniList, cb, "", tracking.LoginOptions{RequireState: requireState}); err != nil || !st.LoggedIn {
		t.Fatalf("AniList with RequireState=false = (%+v, %v)", st, err)
	}
	if !strings.Contains(logs.String(), "mode=callback") {
		t.Fatalf("AniList callback login logs missing mode=callback:\n%s", logs.String())
	}
}

func TestOAuthCallbackErrorConsumesOwnStateAndRedacts(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, _, userA, userB, logs, _ := newOAuthTestEnv(t)

	authURL, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	state := parseQuery(t, authURL).Get("state")
	const untrustedDesc = "untrusted-secret-description-payload"

	errCB := "http://127.0.0.1:4581/tracker/myanimelist?error=access_denied&error_description=" + untrustedDesc + "&state=" + url.QueryEscape(state)

	// Cross-user error callback in strict mode must fail with a state validation
	// error (not oauth_error) and leave userA's state intact.
	if _, err := svc.LoginWithOptions(ctx, userB, model.TrackerMyAnimeList, errCB, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "state") {
		t.Fatalf("cross-user error callback = %v, want ErrInvalid state error", err)
	}
	if !strings.Contains(logs.String(), "result=invalid_state") {
		t.Fatalf("cross-user error callback logs missing result=invalid_state:\n%s", logs.String())
	}

	// Missing state on an error callback in strict mode is also rejected as a state error.
	missingStateErrCB := "http://127.0.0.1:4581/tracker/myanimelist?error=access_denied"
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, missingStateErrCB, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "state") {
		t.Fatalf("missing-state error callback = %v, want ErrInvalid state error", err)
	}

	// userA's own error callback returns ErrInvalid with access_denied and consumes state.
	ownErrCB, ownErr := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, errCB, "", tracking.LoginOptions{RequireState: true})
	if !errors.Is(ownErr, model.ErrInvalid) || !strings.Contains(ownErr.Error(), "access_denied") || ownErrCB.LoggedIn {
		t.Fatalf("own error callback = (%+v, %v), want ErrInvalid with access_denied", ownErrCB, ownErr)
	}

	// Because userA's state was consumed by the error callback, a later valid code
	// callback reusing that state must be rejected before reaching upstream.
	validCB := mal.Authorize(t, authURL)
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, validCB, "", tracking.LoginOptions{RequireState: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("reusing state after error callback = %v, want ErrInvalid", err)
	}
	if got := mal.TokenRequests(); got != 0 {
		t.Fatalf("MAL token requests after error callback = %d, want 0", got)
	}

	// Untrusted error code with whitespace/newline is not echoed verbatim (tested with a valid state).
	authURL2, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	state2 := parseQuery(t, authURL2).Get("state")
	badErrCB := "http://127.0.0.1:4581/tracker/myanimelist?error=" + url.QueryEscape("bad error\nforged") + "&state=" + url.QueryEscape(state2)
	_, badErr := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, badErrCB, "", tracking.LoginOptions{RequireState: true})
	if !errors.Is(badErr, model.ErrInvalid) || strings.Contains(badErr.Error(), "forged") {
		t.Fatalf("malformed error code = %v, want sanitized ErrInvalid", badErr)
	}

	// Neither error_description nor state may leak into logs or returned errors.
	combined := logs.String() + "\n" + ownErr.Error() + "\n" + badErr.Error()
	if strings.Contains(combined, untrustedDesc) {
		t.Fatalf("untrusted error_description leaked into logs or error")
	}
	if strings.Contains(combined, state) {
		t.Fatalf("OAuth state leaked into logs or error")
	}
}

func TestOAuthFailedCallbackNeverExchangesCode(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, bgm, userA, userB, logs, _ := newOAuthTestEnv(t)
	opts := tracking.LoginOptions{RequireState: true}
	auth, _, err := svc.Authorize(ctx, userA, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	cb := mal.Authorize(t, auth)
	denied := cb + "&error=access_denied"
	if _, err := svc.LoginWithOptions(ctx, userA, model.TrackerMyAnimeList, denied, "", opts); !errors.Is(err, model.ErrInvalid) {
		t.Error("a callback reporting denial must fail even when it contains a code")
	}
	if _, err := svc.Login(ctx, userA, model.TrackerMyAnimeList, cb, ""); !errors.Is(err, model.ErrInvalid) {
		t.Error("the denied attempt should be spent")
	}
	if got := mal.TokenRequests(); got != 0 {
		t.Errorf("token requests after denial = %d, want 0", got)
	}

	auth, _, err = svc.Authorize(ctx, userA, model.TrackerBangumi)
	if err != nil {
		t.Fatal(err)
	}
	state := parseQuery(t, auth).Get("state")
	const detail = "fictional-private-detail"
	failed := bgm.RedirectURL + "?error=" + detail + "&state=" + url.QueryEscape(state)
	for _, other := range []struct {
		user    model.UserID
		tracker model.TrackerID
	}{{userB, model.TrackerBangumi}, {userA, model.TrackerMyAnimeList}} {
		_, err := svc.LoginWithOptions(ctx, other.user, other.tracker, failed, "", opts)
		if !errors.Is(err, model.ErrInvalid) || strings.Contains(err.Error(), detail) || strings.Contains(logs.String(), detail) {
			t.Error("unrecognized tracker error must be rejected without echoing callback data")
		}
	}
	if st, err := svc.LoginWithOptions(ctx, userA, model.TrackerBangumi, bgm.Authorize(t, auth), "", opts); err != nil || !st.LoggedIn {
		t.Errorf("an unrelated failure consumed the owner's attempt: %v", err)
	}
}

func TestOAuthCallbackRequiresUnambiguousQuery(t *testing.T) {
	t.Parallel()
	ctx, svc, _, bgm, user, _, _, _ := newOAuthTestEnv(t)
	for _, suffix := range []string{"&state=duplicate", "&code=duplicate", "&error=one&error=two", "&error=%"} {
		auth, _, err := svc.Authorize(ctx, user, model.TrackerBangumi)
		if err != nil {
			t.Fatal(err)
		}
		cb := bgm.Authorize(t, auth)
		before := bgm.TokenRequests()
		if _, err := svc.Login(ctx, user, model.TrackerBangumi, cb+suffix, ""); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("malformed callback with %q should be rejected", suffix)
		}
		if got := bgm.TokenRequests() - before; got != 0 {
			t.Errorf("token requests for malformed callback = %d, want 0", got)
		}
		if st, err := svc.Login(ctx, user, model.TrackerBangumi, cb, ""); err != nil || !st.LoggedIn {
			t.Errorf("valid callback should still complete sign-in: %v", err)
		}
	}
}

// Older desktops reuse the URL in the tracker list and set their own state.
// Refreshing that list must not disturb either user's pending sign-in.
func TestOAuthLegacyTrackerURLsArePerUser(t *testing.T) {
	t.Parallel()
	ctx, svc, mal, _, alice, bob, _, _ := newOAuthTestEnv(t)
	legacyURL := func(uid model.UserID) string {
		t.Helper()
		all, err := svc.Trackers(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range all {
			if st.ID == model.TrackerMyAnimeList {
				return st.AuthURL
			}
		}
		t.Fatal("missing MyAnimeList")
		return ""
	}
	a, b := legacyURL(alice), legacyURL(bob)
	ca, cb := parseQuery(t, a).Get("code_challenge"), parseQuery(t, b).Get("code_challenge")
	if len(ca) < 43 || len(cb) < 43 || ca == cb {
		t.Fatal("legacy challenges must be distinct for each account")
	}
	if legacyURL(alice) != a || legacyURL(bob) != b {
		t.Fatal("refreshing the tracker list changed an outstanding legacy login")
	}
	for _, tc := range []struct {
		uid model.UserID
		url string
	}{{bob, b}, {alice, a}} {
		st, err := svc.Login(ctx, tc.uid, model.TrackerMyAnimeList, mal.Authorize(t, tc.url), "")
		if err != nil || !st.LoggedIn || st.AuthURL != tc.url || legacyURL(tc.uid) != tc.url {
			t.Fatalf("legacy login returned inconsistent tracker state: %v", err)
		}
	}
}
