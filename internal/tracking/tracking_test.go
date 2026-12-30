package tracking_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

type env struct {
	ctx   context.Context
	db    *store.DB
	svc   *tracking.Service
	al    *trackingtest.AniList
	bgm   *trackingtest.Bangumi
	user  model.UserID
	manga model.MangaID
	logs  *bytes.Buffer
}

// newEnv has a user with a manga of five chapters, the first three read.
func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	e := &env{ctx: ctx, db: db, al: trackingtest.NewAniList(t), bgm: trackingtest.NewBangumi(t), logs: &bytes.Buffer{}}
	log := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.svc = tracking.New(db, log, tracking.NewAniList(e.al.Config()), tracking.NewBangumi(e.bgm.Config()))
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	e.user = u.ID
	src, _ := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/m", Title: "Fictional Moon"}})
	if err != nil {
		t.Fatal(err)
	}
	e.manga = ms[0].ID
	var infos []model.ChapterInfo
	for i := 1; i <= 5; i++ {
		infos = append(infos, model.ChapterInfo{URL: "/c" + string(rune('0'+i)), Name: "Ch", Number: float64(i), SourceOrder: i})
	}
	if _, err := db.SyncChapters(ctx, e.manga, infos); err != nil {
		t.Fatal(err)
	}
	chs, _ := db.Chapters(ctx, e.manga)
	var read []model.ChapterID
	for _, c := range chs {
		if c.Number <= 3 {
			read = append(read, c.ID)
		}
	}
	yes := true
	if err := db.PatchChapterStates(ctx, e.user, read, store.StatePatch{Read: &yes,
		ReadAt: time.Date(2024, 3, 2, 12, 0, 0, 0, time.Local)}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) state(t *testing.T, id model.TrackerID) tracking.State {
	t.Helper()
	all, err := e.svc.Trackers(e.ctx, e.user)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no tracker %d", id)
	return tracking.State{}
}

func TestAniListLoginBindAndUpdate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	st := e.state(t, model.TrackerAniList)
	if st.LoggedIn || !strings.Contains(st.AuthURL, "client_id=test-client") || !strings.Contains(st.AuthURL, "response_type=token") {
		t.Fatalf("before login: %+v", st)
	}
	if _, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil); !errors.Is(err, tracking.ErrNotLoggedIn) {
		t.Fatalf("bind before login: %v", err)
	}
	// The implicit grant returns the token in the fragment.
	st, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "https://anilist.co/api/v2/oauth/pin#access_token=al-token&token_type=Bearer&expires_in=31536000", "")
	if err != nil || !st.LoggedIn || st.Username != "Fictional Reader" || len(st.Scores) != 11 {
		t.Fatalf("login: %+v, %v", st, err)
	}

	// A manga Shiki does not have never reaches the tracker.
	if _, err := e.svc.Bind(e.ctx, e.user, 999999, model.TrackerAniList, 1001, nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("bind an unknown manga: %v", err)
	}
	if _, ok := e.al.Entry(1001); ok {
		t.Fatal("binding an unknown manga added an entry")
	}
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Not on the list yet: added as reading, caught up with the three
	// chapters read here, started when the first was read.
	entry, ok := e.al.Entry(1001)
	if !ok || entry.Status != "CURRENT" || entry.Progress != 3 || entry.Started != [3]int{2024, 3, 2} {
		t.Fatalf("remote entry %+v", entry)
	}
	if r.ID == 0 || r.LibraryID != entry.ID || r.LastChapterRead != 3 || r.TotalChapters != 20 || r.Title != "Fictional Moon" ||
		r.URL != "https://anilist.example/manga/1001" || r.Status != 1 {
		t.Fatalf("record %+v", r)
	}

	seven := "7"
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Score: &seven})
	if err != nil || r.Score != 70 || r.DisplayScore != "7" {
		t.Fatalf("score: %+v, %v", r, err)
	}
	if entry, _ := e.al.Entry(1001); entry.Score != 70 {
		t.Fatalf("remote score %d", entry.Score)
	}
	bad := "11"
	if _, err := e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Score: &bad}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("score off the scale: %v", err)
	}
	// Reading the last chapter completes the entry.
	twenty := 20.0
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{LastChapterRead: &twenty})
	if err != nil || r.Status != 2 || r.FinishedAt.IsZero() {
		t.Fatalf("finished: %+v, %v", r, err)
	}
	// Manual completion fills a missing date, preserves an existing date
	// when leaving completed, and allows an explicit date to override it.
	curr, completed := 1, 2
	zero := time.Time{}
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &curr, FinishedAt: &zero})
	if err != nil || !r.FinishedAt.IsZero() {
		t.Fatalf("clear finish date: %+v, %v", r, err)
	}
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &completed})
	if err != nil || r.Status != completed || r.LastChapterRead != twenty || r.FinishedAt.IsZero() {
		t.Fatalf("manual completion: %+v, %v", r, err)
	}
	finished := r.FinishedAt
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &curr})
	if err != nil || !r.FinishedAt.Equal(finished) {
		t.Fatalf("resume reading: %+v, %v", r, err)
	}
	recorded := time.Date(2025, 7, 14, 0, 0, 0, 0, time.UTC)
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &completed, FinishedAt: &recorded})
	if err != nil || !r.FinishedAt.Equal(recorded) {
		t.Fatalf("explicit finish date: %+v, %v", r, err)
	}
	if got, _ := e.al.Entry(1001); got.Completed != [3]int{2025, 7, 14} {
		t.Fatalf("remote completion date: %+v", got)
	}

	// Someone changed the entry on AniList; refreshing takes it over.
	e.al.PutEntry(trackingtest.AniListEntry{ID: entry.ID, MediaID: 1001, Status: "PAUSED", Progress: 12, Score: 40})
	r, err = e.svc.Refresh(e.ctx, e.user, r.ID)
	if err != nil || r.Status != 3 || r.LastChapterRead != 12 || r.Score != 40 || !r.FinishedAt.IsZero() {
		t.Fatalf("refresh: %+v, %v", r, err)
	}
	if got, _ := e.svc.Records(e.ctx, e.user, e.manga); len(got) != 1 || got[0].LastChapterRead != 12 {
		t.Fatalf("records %+v", got)
	}

	if err := e.svc.Unbind(e.ctx, e.user, r.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.al.Entry(1001); ok {
		t.Fatal("the remote entry outlived unbinding with delete")
	}
	if got, _ := e.svc.Records(e.ctx, e.user); len(got) != 0 {
		t.Fatalf("records after unbind %+v", got)
	}
	if strings.Contains(e.logs.String(), "al-token") {
		t.Fatal("the token reached the log")
	}
}

func TestBindTakesOverAnExistingEntry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.al.PutEntry(trackingtest.AniListEntry{MediaID: 1001, Status: "PLANNING", Progress: 1, Score: 90, Private: true})
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := e.al.Entry(1001)
	// Chapters were read here, so it is being read; the user's score and
	// privacy stay.
	if r.Status != 1 || r.LastChapterRead != 3 || r.Score != 90 || !r.Private || entry.Status != "CURRENT" || entry.Progress != 3 || entry.Score != 90 {
		t.Fatalf("record %+v, remote %+v", r, entry)
	}
	if ops := e.al.OpsSeen(); ops[len(ops)-1] != "update" {
		t.Fatalf("an existing entry was not updated in place: %v", ops)
	}
	// Binding again replaces the record rather than adding a second.
	if _, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1002, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.svc.Records(e.ctx, e.user, e.manga); len(got) != 1 || got[0].RemoteID != 1002 {
		t.Fatalf("records %+v", got)
	}
}

func TestRefusedTokenMarksTheLoginExpired(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "wrong"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("login with a bad token: %v", err)
	}
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.al.SetToken("revoked-elsewhere")
	if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); !errors.Is(err, tracking.ErrExpired) {
		t.Fatalf("refresh with a revoked token: %v", err)
	}
	if st := e.state(t, model.TrackerAniList); !st.Expired || !st.LoggedIn {
		t.Fatalf("state %+v", st)
	}
	before := len(e.al.OpsSeen())
	if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); !errors.Is(err, tracking.ErrExpired) || len(e.al.OpsSeen()) != before {
		t.Fatalf("an expired login still reached AniList: %v", err)
	}
	// Search still works, anonymously.
	if res, err := e.svc.Search(e.ctx, e.user, model.TrackerAniList, "moon"); err != nil || len(res) != 1 || res[0].RemoteID != 1001 {
		t.Fatalf("search: %+v, %v", res, err)
	}
	// Logging in again clears it; the record stayed all along.
	e.al.SetToken("al-token")
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); err != nil {
		t.Fatal(err)
	}
}

// TestAniListErrorsInA200Fail: GraphQL reports a refused change in a 200;
// it must fail the call and leave the record as it was.
func TestAniListErrorsInA200Fail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	e.al.RefuseSaves(true)
	if _, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil); err == nil {
		t.Fatal("bind succeeded though AniList refused the entry")
	}
	if got, _ := e.svc.Records(e.ctx, e.user, e.manga); len(got) != 0 {
		t.Fatalf("records %+v", got)
	}

	e.al.RefuseSaves(false)
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.al.RefuseSaves(true)
	ch := 4.0
	if _, err := e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{LastChapterRead: &ch}); err == nil {
		t.Fatal("update succeeded though AniList refused it")
	}
	if got, _ := e.svc.Records(e.ctx, e.user, e.manga); len(got) != 1 || got[0].LastChapterRead != r.LastChapterRead {
		t.Fatalf("records %+v", got)
	}
	if err := e.svc.Unbind(e.ctx, e.user, r.ID, true); err == nil {
		t.Fatal("unbind succeeded though AniList kept the entry")
	}
	if _, ok := e.al.Entry(1001); !ok {
		t.Fatal("entry gone")
	}
	if st := e.state(t, model.TrackerAniList); st.Expired {
		t.Fatal("a refused change expired the login")
	}
}

func TestAniListRejectsIncompleteOperationReplies(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, reply string
		operation   func(tracking.Tracker) error
	}{
		{"update without data", `{"data":null}`, func(tr tracking.Tracker) error {
			_, err := tr.Update(t.Context(), tracking.Session{}, model.Track{LibraryID: 1, Status: 1})
			return err
		}},
		{"delete unconfirmed", `{"data":{"DeleteMediaListEntry":{"deleted":false}}}`, func(tr tracking.Tracker) error {
			return tr.Delete(t.Context(), tracking.Session{}, model.Track{LibraryID: 1})
		}},
		{"GraphQL error with status 404", `{"data":null,"errors":[{"status":404}]}`, func(tr tracking.Tracker) error {
			_, err := tr.Search(t.Context(), "", "id:1")
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tt.reply)
			}))
			defer server.Close()
			tr := tracking.NewAniList(tracking.AniListConfig{APIURL: server.URL, HTTP: server.Client()})
			if err := tt.operation(tr); err == nil {
				t.Fatal("incomplete reply accepted")
			}
		})
	}
}

func TestBangumiCodeLoginAndRenewal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	st := e.state(t, model.TrackerBangumi)
	if !strings.Contains(st.AuthURL, "redirect_uri=http%3A%2F%2F127.0.0.1%3A4581%2Ftracker%2Fbangumi") {
		t.Fatalf("auth URL %q", st.AuthURL)
	}
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=stale", ""); err == nil {
		t.Fatal("a wrong code logged in")
	}
	st, err := e.svc.Login(e.ctx, e.user, model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code", "")
	if err != nil || st.Username != "虚构读者" {
		t.Fatalf("login: %+v, %v", st, err)
	}
	l, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi)
	if l.RemoteUser != "fictional_reader" || l.RefreshToken == "" || l.ExpiresAt.IsZero() {
		t.Fatalf("stored login %+v", l)
	}

	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerBangumi, 2001, &[]bool{true}[0])
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := e.bgm.Collection(2001); !ok || c.Type != 3 || c.EpStatus != 3 || !c.Private {
		t.Fatalf("collection %+v", c)
	}
	if r.Title != "虚构之月" || r.TotalChapters != 30 || r.Status != 3 || r.StartedAt != (time.Time{}) {
		t.Fatalf("record %+v", r) // Bangumi keeps no reading dates
	}
	day := time.Now()
	if _, err := e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{StartedAt: &day}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a date on Bangumi: %v", err)
	}

	// Near expiry the login is renewed once, however many calls want it;
	// a refresh token works only once.
	l.ExpiresAt = time.Now().Add(time.Minute)
	if err := e.db.SaveTrackerLogin(e.ctx, e.user, l); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := e.svc.Refresh(e.ctx, e.user, r.ID)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := e.bgm.RefreshCount(); n != 1 {
		t.Fatalf("%d renewals", n)
	}
	fresh, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi)
	if fresh.AccessToken == l.AccessToken || fresh.RefreshToken == l.RefreshToken || fresh.RemoteUser != "fictional_reader" {
		t.Fatalf("renewed login %+v", fresh)
	}

	// Bangumi has no deleting; unbinding with delete only forgets locally.
	if err := e.svc.Unbind(e.ctx, e.user, r.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.bgm.Collection(2001); !ok {
		t.Fatal("the collection went")
	}
	if !e.bgm.UserAgents["shiki-test"] || len(e.bgm.UserAgents) != 1 {
		t.Fatalf("user agents %v", e.bgm.UserAgents)
	}
}

func TestBangumiWithoutAnAppTakesAPastedToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cfg := e.bgm.Config()
	cfg.ClientID, cfg.Secret = "", ""
	svc := tracking.New(e.db, nil, tracking.NewBangumi(cfg))
	all, _ := svc.Trackers(e.ctx, e.user)
	if len(all) != 1 || all[0].AuthURL != "" {
		t.Fatalf("trackers %+v", all)
	}
	if _, err := svc.Login(e.ctx, e.user, model.TrackerBangumi, "http://x/?code=bgm-code", ""); !errors.Is(err, tracking.ErrNotConfigured) {
		t.Fatalf("callback without an app: %v", err)
	}
	e.bgm.AddToken("personal-token")
	st, err := svc.Login(e.ctx, e.user, model.TrackerBangumi, "", "personal-token")
	if err != nil || !st.LoggedIn {
		t.Fatalf("pasted token: %+v, %v", st, err)
	}
	res, err := svc.Search(e.ctx, e.user, model.TrackerBangumi, "虚构")
	if err != nil || len(res) != 1 || res[0].RemoteID != 2001 || !strings.HasPrefix(res[0].Summary, "作品原名：") {
		t.Fatalf("search keeps manga only: %+v, %v", res, err)
	}
	// A personal token that stops working cannot be renewed.
	e.bgm.RevokeAll()
	if _, err := svc.Bind(e.ctx, e.user, e.manga, model.TrackerBangumi, 2001, nil); !errors.Is(err, tracking.ErrExpired) {
		t.Fatalf("revoked token: %v", err)
	}
	all, _ = svc.Trackers(e.ctx, e.user)
	if !all[0].Expired {
		t.Fatalf("state %+v", all[0])
	}
}

func TestRecordsOfOtherUsersAreOutOfReach(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	bob, _ := e.db.CreateUser(e.ctx, "bob", model.RoleUser, "")
	if _, err := e.svc.Refresh(e.ctx, bob.ID, r.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("someone else's record: %v", err)
	}
	if err := e.svc.Unbind(e.ctx, bob.ID, r.ID, false); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unbinding someone else's record: %v", err)
	}
	if _, err := e.db.DeleteUser(e.ctx, e.user); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.db.Tracks(e.ctx, e.user); len(got) != 0 {
		t.Fatalf("records outlived their user: %+v", got)
	}
	if _, err := e.db.TrackerLogin(e.ctx, e.user, model.TrackerAniList); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("login outlived its user: %v", err)
	}
}

// bangumiDue logs the user in to Bangumi, binds the manga and makes the
// login due for renewal.
func bangumiDue(t *testing.T, e *env) model.TrackID {
	t.Helper()
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code", ""); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerBangumi, 2001, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi)
	l.ExpiresAt = time.Now().Add(time.Minute)
	if err := e.db.SaveTrackerLogin(e.ctx, e.user, l); err != nil {
		t.Fatal(err)
	}
	return r.ID
}

// TestBusyServerDoesNotExpireTheLogin: only a refused refresh token ends
// a login; a 429 is tried again on the next call.
func TestBusyServerDoesNotExpireTheLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := bangumiDue(t, e)
	e.bgm.FailNextRefresh(http.StatusTooManyRequests)
	var te *tracking.Error
	if _, err := e.svc.Refresh(e.ctx, e.user, id); !errors.As(err, &te) || te.Status != http.StatusTooManyRequests {
		t.Fatalf("refresh while Bangumi is busy: %v", err)
	}
	if st := e.state(t, model.TrackerBangumi); st.Expired {
		t.Fatal("a busy server expired the login")
	}
	if _, err := e.svc.Refresh(e.ctx, e.user, id); err != nil || e.bgm.RefreshCount() != 1 {
		t.Fatalf("retry: %v, %d renewals", err, e.bgm.RefreshCount())
	}
}

// TestRevokedAccessTokenIsRenewed: a refused access token ends the login
// only once the refresh token is refused too.
func TestRevokedAccessTokenIsRenewed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := bangumiDue(t, e)
	if _, err := e.svc.Refresh(e.ctx, e.user, id); err != nil { // renews ahead of expiry
		t.Fatal(err)
	}
	e.bgm.RevokeAll()
	if _, err := e.svc.Refresh(e.ctx, e.user, id); err != nil {
		t.Fatalf("refresh with a revoked access token: %v", err)
	}
	if st := e.state(t, model.TrackerBangumi); st.Expired || e.bgm.RefreshCount() != 2 {
		t.Fatalf("state %+v after %d renewals", st, e.bgm.RefreshCount())
	}

	e.bgm.RevokeAll()
	e.bgm.RevokeRefresh()
	if _, err := e.svc.Refresh(e.ctx, e.user, id); !errors.Is(err, tracking.ErrExpired) {
		t.Fatalf("refresh with both tokens revoked: %v", err)
	}
	if st := e.state(t, model.TrackerBangumi); !st.Expired {
		t.Fatalf("state %+v", st)
	}
}

// TestLoginChangedDuringRenewalWins: logging out or in again while a
// renewal is under way is not undone by it.
func TestLoginChangedDuringRenewalWins(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := bangumiDue(t, e)
	e.bgm.DuringRefresh(func() {
		if err := e.svc.Logout(e.ctx, e.user, model.TrackerBangumi); err != nil {
			t.Error(err)
		}
	})
	if _, err := e.svc.Refresh(e.ctx, e.user, id); !errors.Is(err, tracking.ErrNotLoggedIn) {
		t.Fatalf("refresh across a logout: %v", err)
	}
	if _, err := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("the renewal brought the login back: %v", err)
	}

	e.bgm.DuringRefresh(nil)
	e.bgm.SetCode("bgm-code-2")
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerBangumi, "http://127.0.0.1:4581/tracker/bangumi?code=bgm-code-2", ""); err != nil {
		t.Fatal(err)
	}
	l, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi)
	l.ExpiresAt = time.Now().Add(time.Minute)
	e.db.SaveTrackerLogin(e.ctx, e.user, l)
	e.bgm.AddToken("pasted-token")
	e.bgm.DuringRefresh(func() {
		if _, err := e.svc.Login(e.ctx, e.user, model.TrackerBangumi, "", "pasted-token"); err != nil {
			t.Error(err)
		}
	})
	if _, err := e.svc.Refresh(e.ctx, e.user, id); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerBangumi); l.AccessToken != "pasted-token" || l.RefreshToken != "" {
		t.Fatalf("the renewal replaced the pasted login: %+v", l)
	}
}

func TestUnbindUnknownTracker(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const unknownTracker = model.TrackerID(99)
	tr, err := e.db.SaveTrack(e.ctx, model.Track{
		UserID:   e.user,
		MangaID:  e.manga,
		Tracker:  unknownTracker,
		RemoteID: 9001,
		Title:    "Legacy Entry",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := e.svc.Unbind(e.ctx, e.user, tr.ID, true); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("Unbind(deleteRemote=true) = %v, want ErrUnavailable", err)
	}
	if got, err := e.db.Tracks(e.ctx, e.user, e.manga); err != nil || len(got) != 1 || got[0].ID != tr.ID {
		t.Fatalf("local record after failed remote unbind = %+v, %v", got, err)
	}

	if err := e.svc.Unbind(e.ctx, e.user, tr.ID, false); err != nil {
		t.Fatalf("Unbind(deleteRemote=false) = %v, want nil", err)
	}
	if got, err := e.db.Tracks(e.ctx, e.user, e.manga); err != nil || len(got) != 0 {
		t.Fatalf("local records after local unbind = %+v, %v", got, err)
	}
}
