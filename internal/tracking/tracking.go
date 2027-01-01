// Package tracking keeps users' manga in step with their lists on trackers
// such as AniList, Bangumi and MyAnimeList: logins, search, binding a manga to an entry
// and moving its status, progress, score and dates both ways.
//
// Shiki never pushes progress on its own when chapters are read; clients
// decide when to (Sukimi works out progress itself). Binding still brings
// the entry up to what was read, as Mihon and Suwayomi do.
package tracking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// Status is one of a tracker's list statuses.
type Status struct {
	Value int
	Name  string
}

// Info describes a tracker.
type Info struct {
	ID       model.TrackerID
	Name     string
	Statuses []Status
	// Reading, Completed and Rereading are the statuses the update rules
	// move between; Rereading is -1 where there is none.
	Reading, Completed, Rereading, Planned int
	ReadingDates                           bool // start and finish dates are kept on the tracker
	Private                                bool // entries can be hidden from others
	Delete                                 bool // entries can be removed from the tracker
}

// SearchResult is a tracker entry a manga can be bound to.
type SearchResult struct {
	RemoteID         int64
	Title            string
	CoverURL         string
	Summary          string
	PublishingStatus string
	PublishingType   string
	StartDate        string // as the tracker gives it, often YYYY-MM-DD
	URL              string
	TotalChapters    int
	Score            float64 // the tracker's average, -1 if unknown
}

// Session is the login a call acts as.
type Session struct {
	Token      string
	RemoteUser string
}

// Tracker is one tracker's API.
type Tracker interface {
	Info() Info
	// AuthURL is where a user logs in, or "" when Shiki has no app
	// registered with the tracker; a pasted token still works then.
	AuthURL(uid model.UserID) string
	// LoginCallback logs in with the URL the tracker sent the user back
	// to after AuthURL.
	LoginCallback(ctx context.Context, uid model.UserID, callbackURL string) (model.TrackerLogin, error)
	// LoginToken logs in with a token the user got from the tracker.
	LoginToken(ctx context.Context, token string) (model.TrackerLogin, error)
	// Renew trades an expiring login for a fresh one; ok is false if this
	// login cannot be renewed.
	Renew(ctx context.Context, l model.TrackerLogin) (fresh model.TrackerLogin, ok bool, err error)

	// Scores lists the scores a user can give, in order, for their score
	// format; Score and DisplayScore convert between the list and the
	// stored score.
	Scores(format string) []string
	Score(format, display string) (float64, bool)
	DisplayScore(format string, score float64) string

	// Search finds entries; token may be empty.
	Search(ctx context.Context, token, query string) ([]SearchResult, error)
	// Find returns the user's list entry for remoteID, or false if it is
	// not on their list.
	Find(ctx context.Context, s Session, remoteID int64) (model.Track, bool, error)
	// Subject returns the tracker's own data on remoteID: title, URL and
	// chapter count.
	Subject(ctx context.Context, token string, remoteID int64) (model.Track, error)
	Add(ctx context.Context, s Session, t model.Track) (model.Track, error)
	Update(ctx context.Context, s Session, t model.Track) (model.Track, error)
	// Delete removes the entry from the user's list; only called when
	// Info().Delete.
	Delete(ctx context.Context, s Session, t model.Track) error
}

var (
	// ErrNotLoggedIn: the call needs a login to the tracker.
	ErrNotLoggedIn = fmt.Errorf("%w: not logged in to the tracker", model.ErrInvalid)
	// ErrNotConfigured: Shiki has no app registered with the tracker, so
	// only a pasted token can log in.
	ErrNotConfigured = fmt.Errorf("%w: logging in through the tracker is not set up, paste a token instead", model.ErrInvalid)
)

// renewAhead renews a login that far before it expires.
const renewAhead = time.Hour

// renewTimeout bounds a renewal once it has started, detached from the
// caller's cancellation so a rotated refresh token is not lost mid-flight.
// It is slightly longer than HTTPClient()'s 30s timeout to leave room for
// saving the renewed login to SQLite.
const renewTimeout = 35 * time.Second

// Service runs tracker calls for users and keeps their records.
type Service struct {
	db       *store.DB
	log      *slog.Logger
	trackers []Tracker
	now      func() time.Time
	flows    *oauthFlowStore

	mu    sync.Mutex
	turns map[any]*turnLock // see turn

	loginChanged atomic.Pointer[func(model.UserID)]
}

// OnLoginChange sets what to call after a user's logins changed: a login,
// a logout, or a tracker refusing a token.
func (s *Service) OnLoginChange(fn func(model.UserID)) { s.loginChanged.Store(&fn) }

func (s *Service) notifyLogin(uid model.UserID) {
	if fn := s.loginChanged.Load(); fn != nil && *fn != nil {
		(*fn)(uid)
	}
}

// markExpired flags the login holding token as refused by the tracker.
func (s *Service) markExpired(ctx context.Context, uid model.UserID, id model.TrackerID, token string) error {
	changed, err := s.db.MarkTrackerLoginExpired(ctx, uid, id, token)
	if changed {
		s.notifyLogin(uid)
	}
	return err
}

type renewKey struct {
	user    model.UserID
	tracker model.TrackerID
}

// turnLock is one key's turn; users counts its holder and waiters, and
// the last one out removes it, so keys from requests that came to nothing
// do not pile up.
type turnLock struct {
	ch    chan struct{}
	users int
}

// turn waits until no one else holds key and takes it; a waiter can give
// up with ctx.
func (s *Service) turn(ctx context.Context, key any) (release func(), err error) {
	s.mu.Lock()
	l := s.turns[key]
	if l == nil {
		l = &turnLock{ch: make(chan struct{}, 1)}
		s.turns[key] = l
	}
	l.users++
	s.mu.Unlock()
	leave := func() {
		s.mu.Lock()
		if l.users--; l.users == 0 {
			delete(s.turns, key)
		}
		s.mu.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

func New(db *store.DB, log *slog.Logger, trackers ...Tracker) *Service {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{db: db, log: log, trackers: trackers, now: time.Now, turns: map[any]*turnLock{}}
	s.flows = newOAuthFlowStore(func() time.Time { return s.now() })
	return s
}

// HTTPClient is what tracker clients use unless given another.
func HTTPClient() *http.Client { return &http.Client{Timeout: 30 * time.Second} }

func (s *Service) tracker(id model.TrackerID) (Tracker, error) {
	for _, t := range s.trackers {
		if t.Info().ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("%w: tracker %d", model.ErrNotFound, id)
}

// State is a tracker as one user sees it.
type State struct {
	Info
	AuthURL  string
	LoggedIn bool
	Expired  bool
	Username string
	Scores   []string
}

// Trackers lists every tracker with the user's login state.
func (s *Service) Trackers(ctx context.Context, uid model.UserID) ([]State, error) {
	logins, err := s.db.TrackerLogins(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]State, 0, len(s.trackers))
	for _, t := range s.trackers {
		i := slices.IndexFunc(logins, func(l model.TrackerLogin) bool { return l.Tracker == t.Info().ID })
		var l *model.TrackerLogin
		if i >= 0 {
			l = &logins[i]
		}
		out = append(out, s.state(uid, t, l))
	}
	return out, nil
}

func (s *Service) state(uid model.UserID, t Tracker, l *model.TrackerLogin) State {
	st := State{Info: t.Info(), AuthURL: t.AuthURL(uid)}
	format := ""
	if l != nil {
		st.LoggedIn, st.Username, format = true, l.Username, l.ScoreFormat
		st.Expired = l.Expired || s.lapsed(*l)
	}
	st.Scores = t.Scores(format)
	return st
}

// lapsed reports a login past its expiry that cannot be renewed.
func (s *Service) lapsed(l model.TrackerLogin) bool {
	return l.RefreshToken == "" && !l.ExpiresAt.IsZero() && !s.now().Before(l.ExpiresAt)
}

// LoginOptions configures optional checks for Service.LoginWithOptions.
type LoginOptions struct {
	// RequireState requires an OAuth authorization-code callback URL to carry
	// a valid, unexpired, single-use server state issued by Authorize for the
	// same user and tracker.
	RequireState bool
}

// Authorize starts a per-user OAuth authorization attempt for tracker id and
// returns the authorization URL along with whether a single-use server state
// was issued (requireState). For authorization-code trackers (such as
// MyAnimeList and Bangumi), each call issues a fresh single-use server state
// bound to (uid, id) and, where supported (MyAnimeList), an independent PKCE
// code_verifier, returning requireState=true. For implicit-grant trackers
// (such as AniList), it returns the tracker's AuthURL with requireState=false.
func (s *Service) Authorize(_ context.Context, uid model.UserID, id model.TrackerID) (authURL string, requireState bool, err error) {
	start := time.Now()
	t, err := s.tracker(id)
	if err != nil {
		return "", false, err
	}
	name := t.Info().Name
	ot, ok := t.(oauthCodeTracker)
	if !ok {
		u := t.AuthURL(uid)
		if u == "" {
			s.log.Debug("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "not_configured")
			return "", false, ErrNotConfigured
		}
		s.log.Debug("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "ok")
		return u, false, nil
	}
	if !ot.oauthConfigured() {
		s.log.Debug("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "not_configured")
		return "", false, ErrNotConfigured
	}
	verifier := ""
	if ot.oauthUsesPKCE() {
		if verifier, err = newPKCEVerifier(); err != nil {
			s.log.Warn("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "error")
			return "", false, err
		}
	}
	state, err := s.flows.issue(uid, id, verifier)
	if err != nil {
		s.log.Warn("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "rejected")
		return "", false, err
	}
	s.log.Debug("tracking: authorize finished", "op", "tracker_authorize", "tracker", name, "duration", time.Since(start), "result", "ok")
	return ot.oauthAuthURL(state, verifier), true, nil
}

// Login logs the user in with either the URL the tracker sent them back
// to, or a token they pasted.
func (s *Service) Login(ctx context.Context, uid model.UserID, id model.TrackerID, callbackURL, token string) (State, error) {
	return s.LoginWithOptions(ctx, uid, id, callbackURL, token, LoginOptions{})
}

// LoginWithOptions logs the user in with either a callback URL or a pasted
// token, applying opts to callback validation.
func (s *Service) LoginWithOptions(ctx context.Context, uid model.UserID, id model.TrackerID, callbackURL, token string, opts LoginOptions) (State, error) {
	start := time.Now()
	t, err := s.tracker(id)
	if err != nil {
		return State{}, err
	}
	name := t.Info().Name
	var l model.TrackerLogin
	mode := ""
	switch {
	case (callbackURL == "") == (token == ""):
		return State{}, fmt.Errorf("%w: give either a callback URL or a token", model.ErrInvalid)
	case opts.RequireState && callbackURL == "":
		return State{}, fmt.Errorf("%w: requireState only applies to callback URL login", model.ErrInvalid)
	case callbackURL != "":
		if ot, ok := t.(oauthCodeTracker); ok {
			if !ot.oauthConfigured() {
				s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "not_configured")
				return State{}, ErrNotConfigured
			}
			// URL.Query discards malformed fields. A partial or ambiguous
			// response must not choose a login mode or spend a state.
			var q url.Values
			u, perr := url.Parse(callbackURL)
			if perr == nil {
				q, perr = url.ParseQuery(u.RawQuery)
			}
			if perr != nil || len(q["state"]) > 1 || len(q["code"]) > 1 || len(q["error"]) > 1 {
				s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "invalid_url")
				return State{}, fmt.Errorf("%w: bad callback URL", model.ErrInvalid)
			}
			if q.Has("error") {
				// A denial ends only the caller's matching attempt, even if
				// the provider also returned a code.
				if _, _, serr := s.flows.consume(q.Get("state"), uid, id, opts.RequireState); serr != nil {
					s.log.Warn("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "invalid_state")
					return State{}, serr
				}
				s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "oauth_error")
				return State{}, oauthCallbackError(q.Get("error"))
			}
			code := q.Get("code")
			if code == "" {
				s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "missing_code")
				return State{}, fmt.Errorf("%w: the callback URL carries no code", model.ErrInvalid)
			}
			verifier, matched, serr := s.flows.consume(q.Get("state"), uid, id, opts.RequireState)
			if serr != nil {
				s.log.Warn("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "invalid_state")
				return State{}, serr
			}
			if matched {
				mode = "state"
				l, err = ot.oauthExchangeCode(ctx, code, verifier)
			} else {
				// Legacy compatibility path for older clients that read AuthURL
				// from GET /api/v1/trackers and overwrite state locally.
				mode = "legacy"
				l, err = t.LoginCallback(ctx, uid, callbackURL)
			}
		} else {
			if opts.RequireState {
				s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "duration", time.Since(start), "result", "unsupported_state")
				return State{}, fmt.Errorf("%w: tracker does not support OAuth state", model.ErrInvalid)
			}
			mode = "callback"
			l, err = t.LoginCallback(ctx, uid, callbackURL)
		}
	default:
		mode = "token"
		l, err = t.LoginToken(ctx, token)
	}
	if errors.Is(err, ErrExpired) {
		err = fmt.Errorf("%w: the tracker refused the login", model.ErrInvalid)
	}
	if err != nil {
		s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "mode", mode, "duration", time.Since(start), "result", "error")
		return State{}, err
	}
	l.Tracker = id
	if err := s.db.SaveTrackerLogin(ctx, uid, l); err != nil {
		s.log.Warn("tracking: login finished", "op", "tracker_login", "tracker", name, "mode", mode, "duration", time.Since(start), "result", "save_error")
		return State{}, err
	}
	s.notifyLogin(uid)
	s.log.Debug("tracking: login finished", "op", "tracker_login", "tracker", name, "mode", mode, "duration", time.Since(start), "result", "ok")
	return s.state(uid, t, &l), nil
}

// Only the standard authorization errors are safe to include in client replies.
func oauthCallbackError(code string) error {
	switch code {
	case "invalid_request", "unauthorized_client", "access_denied", "unsupported_response_type",
		"invalid_scope", "server_error", "temporarily_unavailable":
		return fmt.Errorf("%w: tracker authorization failed (%s)", model.ErrInvalid, code)
	}
	return fmt.Errorf("%w: tracker authorization failed", model.ErrInvalid)
}

// Logout forgets the user's login. Their track records stay.
func (s *Service) Logout(ctx context.Context, uid model.UserID, id model.TrackerID) error {
	if _, err := s.tracker(id); err != nil {
		return err
	}
	if err := s.db.DeleteTrackerLogin(ctx, uid, id); err != nil {
		return err
	}
	s.notifyLogin(uid)
	return nil
}

// session returns the user's login to t, renewed first if it is about to
// expire.
func (s *Service) session(ctx context.Context, uid model.UserID, t Tracker) (model.TrackerLogin, error) {
	l, err := s.usableLogin(ctx, uid, t)
	if err != nil || !s.renewable(l) {
		return l, err
	}
	return s.renew(ctx, uid, t, l.AccessToken)
}

// renew trades the login holding the stale access token for a fresh one,
// and marks it expired if the tracker will not renew it.
func (s *Service) renew(ctx context.Context, uid model.UserID, t Tracker, stale string) (model.TrackerLogin, error) {
	id := t.Info().ID
	// A renewal spends the refresh token, so only one may run. Whoever
	// waited reads the login again: renewed by the first, or replaced by
	// a new login meanwhile.
	release, err := s.turn(ctx, renewKey{uid, id})
	if err != nil {
		return model.TrackerLogin{}, err
	}
	defer release()
	l, err := s.usableLogin(ctx, uid, t)
	if err != nil || l.AccessToken != stale && !s.renewable(l) {
		return l, err
	}
	if err := ctx.Err(); err != nil {
		return model.TrackerLogin{}, err
	}
	// Once renewal reaches the tracker, a single-use refresh token may be
	// rotated even if the caller gives up. Detach from caller cancellation
	// with a bounded timeout so the new token (or expiry) is saved.
	renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewTimeout)
	defer cancel()
	fresh, ok, err := t.Renew(renewCtx, l)
	switch {
	case errors.Is(err, ErrExpired) || err == nil && !ok:
		if err := s.markExpired(renewCtx, uid, id, l.AccessToken); err != nil {
			return l, err
		}
		return l, fmt.Errorf("%s: %w", t.Info().Name, ErrExpired)
	case err != nil:
		return l, err
	}
	stored, err := s.db.RenewTrackerLogin(renewCtx, uid, id, l.AccessToken, fresh)
	if err != nil {
		return l, err
	}
	if !stored {
		// The user logged out or in again while the renewal ran; theirs
		// is the login to use, and the renewed one is dropped.
		return s.usableLogin(ctx, uid, t)
	}
	fresh.Tracker, fresh.RemoteUser, fresh.Username, fresh.ScoreFormat = id, l.RemoteUser, l.Username, l.ScoreFormat
	if err := ctx.Err(); err != nil {
		return model.TrackerLogin{}, err
	}
	return fresh, nil
}

// usableLogin returns the user's login to t unless there is none or it
// expired.
func (s *Service) usableLogin(ctx context.Context, uid model.UserID, t Tracker) (model.TrackerLogin, error) {
	l, err := s.db.TrackerLogin(ctx, uid, t.Info().ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return l, ErrNotLoggedIn
	case err != nil:
		return l, err
	case l.Expired || s.lapsed(l):
		return l, fmt.Errorf("%s: %w", t.Info().Name, ErrExpired)
	}
	return l, nil
}

// renewable reports a login due for renewal that can be renewed.
func (s *Service) renewable(l model.TrackerLogin) bool {
	return l.RefreshToken != "" && !l.ExpiresAt.IsZero() && !s.now().Add(renewAhead).Before(l.ExpiresAt)
}

// call runs fn as the user's login to t. If the tracker refuses the access
// token, which it may revoke before its time, the login is renewed and fn
// runs once more; only a login that cannot be renewed is marked expired.
// fn must therefore be safe to run twice.
func (s *Service) call(ctx context.Context, uid model.UserID, t Tracker, fn func(Session, model.TrackerLogin) error) error {
	l, err := s.session(ctx, uid, t)
	if err != nil {
		return err
	}
	err = fn(Session{Token: l.AccessToken, RemoteUser: l.RemoteUser}, l)
	if errors.Is(err, ErrExpired) && l.RefreshToken != "" {
		if l, err = s.renew(ctx, uid, t, l.AccessToken); err != nil {
			return err
		}
		err = fn(Session{Token: l.AccessToken, RemoteUser: l.RemoteUser}, l)
	}
	if errors.Is(err, ErrExpired) {
		if merr := s.markExpired(ctx, uid, t.Info().ID, l.AccessToken); merr != nil {
			s.log.Warn("tracking: marking a login expired failed", "tracker", t.Info().Name, "err", merr)
		}
	}
	return err
}

// Search looks the query up on the tracker, as the user if logged in.
func (s *Service) Search(ctx context.Context, uid model.UserID, id model.TrackerID, query string) ([]SearchResult, error) {
	t, err := s.tracker(id)
	if err != nil {
		return nil, err
	}
	if query == "" {
		return nil, fmt.Errorf("%w: empty query", model.ErrInvalid)
	}
	var out []SearchResult
	err = s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) (err error) {
		out, err = t.Search(ctx, ss.Token, query)
		return err
	})
	if errors.Is(err, ErrNotLoggedIn) || errors.Is(err, ErrExpired) {
		out, err = t.Search(ctx, "", query)
	}
	return out, err
}

// Record is a track record with its score as the user's scale shows it.
type Record struct {
	model.Track
	DisplayScore string
}

// Records returns the user's records of the given manga, or of all.
func (s *Service) Records(ctx context.Context, uid model.UserID, manga ...model.MangaID) ([]Record, error) {
	return s.RecordsExcludingSource(ctx, uid, 0, manga...)
}

// RecordsExcludingSource behaves like Records while excluding any manga
// belonging to excludeSource when excludeSource is non-zero.
func (s *Service) RecordsExcludingSource(ctx context.Context, uid model.UserID, excludeSource model.SourceID, manga ...model.MangaID) ([]Record, error) {
	tracks, err := s.db.TracksExcludingSource(ctx, uid, excludeSource, manga...)
	if err != nil {
		return nil, err
	}
	logins, err := s.db.TrackerLogins(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(tracks))
	for _, tr := range tracks {
		out = append(out, s.record(tr, logins))
	}
	return out, nil
}

func (s *Service) record(tr model.Track, logins []model.TrackerLogin) Record {
	r := Record{Track: tr}
	t, err := s.tracker(tr.Tracker)
	if err != nil {
		return r // a tracker Shiki no longer has; the record stays readable
	}
	format := ""
	if i := slices.IndexFunc(logins, func(l model.TrackerLogin) bool { return l.Tracker == tr.Tracker }); i >= 0 {
		format = logins[i].ScoreFormat
	}
	r.DisplayScore = t.DisplayScore(format, tr.Score)
	return r
}

func (s *Service) saved(ctx context.Context, uid model.UserID, manga model.MangaID, tr model.Track) (Record, error) {
	tr, err := s.db.SaveMangaTrack(ctx, uid, manga, tr)
	if err != nil {
		return Record{}, err
	}
	logins, err := s.db.TrackerLogins(ctx, uid)
	if err != nil {
		return Record{}, err
	}
	return s.record(tr, logins), nil
}

// Bind binds the user's manga to remoteID on the tracker, taking over the
// entry if it is on their list already and adding it otherwise. The entry
// is then brought up to the chapters read here. private nil keeps what
// the tracker has.
func (s *Service) Bind(ctx context.Context, uid model.UserID, manga model.MangaID, id model.TrackerID, remoteID int64, private *bool) (Record, error) {
	t, err := s.tracker(id)
	if err != nil {
		return Record{}, err
	}
	if remoteID <= 0 {
		return Record{}, fmt.Errorf("%w: bad remote id", model.ErrInvalid)
	}
	release, err := s.turn(ctx, writeKey{uid, id})
	if err != nil {
		return Record{}, err
	}
	defer release()
	// Before anything reaches the tracker.
	if _, err := s.db.Manga(ctx, manga); err != nil {
		return Record{}, err
	}
	work, err := s.db.WorkForManga(ctx, uid, manga)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return Record{}, err
	}
	if work.ID != 0 {
		_, tracks, err := s.db.WorkTracks(ctx, uid, work.ID)
		if err != nil {
			return Record{}, err
		}
		if slices.ContainsFunc(tracks, func(x model.Track) bool { return x.Tracker == id && x.RemoteID != remoteID }) {
			return Record{}, fmt.Errorf("%w: the work is bound to another entry on %s", model.ErrConflict, t.Info().Name)
		}
	}
	read, err := s.db.ReadProgress(ctx, uid, manga)
	if err != nil {
		return Record{}, err
	}
	tr, err := s.bind(ctx, uid, t, remoteID, private, read)
	if err != nil {
		return Record{}, err
	}
	tr.UserID, tr.MangaID, tr.Tracker, tr.RemoteID = uid, manga, id, remoteID
	return s.saved(ctx, uid, manga, tr)
}

// bind takes over or adds the user's entry for remoteID and brings it up
// to read.
func (s *Service) bind(ctx context.Context, uid model.UserID, t Tracker, remoteID int64, private *bool, read store.ReadProgress) (model.Track, error) {
	info := t.Info()
	var tr model.Track
	err := s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) error {
		remote, found, err := t.Find(ctx, ss, remoteID)
		if err != nil {
			return err
		}
		if found {
			tr = remote
			if tr.Status != info.Completed && tr.Status != info.Rereading && read.Any {
				tr.Status = info.Reading
			}
		} else {
			if tr, err = t.Subject(ctx, ss.Token, remoteID); err != nil {
				return err
			}
			tr.Status, tr.Score = info.Planned, 0
			if read.Any {
				tr.Status = info.Reading
			}
		}
		if private != nil && info.Private {
			tr.Private = *private
		}
		// Catch the entry up with what was read here.
		to := read.Highest
		if tr.TotalChapters > 0 && to > float64(tr.TotalChapters) {
			to = float64(tr.TotalChapters)
		}
		if to > tr.LastChapterRead {
			tr = s.progress(info, tr, to)
		}
		if info.ReadingDates && tr.StartedAt.IsZero() && !read.First.IsZero() {
			tr.StartedAt = Day(read.First)
		}
		if found {
			tr, err = t.Update(ctx, ss, tr)
		} else {
			tr, err = t.Add(ctx, ss, tr)
		}
		return err
	})
	return tr, err
}

// progress moves the record to chapter, as Suwayomi does: a first chapter
// read starts reading, the last one completes the entry.
func (s *Service) progress(info Info, tr model.Track, chapter float64) model.Track {
	if tr.LastChapterRead == 0 && chapter > 0 && tr.Status != info.Rereading {
		tr.Status = info.Reading
	}
	tr.LastChapterRead = chapter
	if tr.TotalChapters > 0 && int(chapter) == tr.TotalChapters {
		s.complete(info, &tr)
	}
	return tr
}

func (s *Service) complete(info Info, tr *model.Track) {
	tr.Status = info.Completed
	if info.ReadingDates && tr.FinishedAt.IsZero() {
		tr.FinishedAt = Day(s.now())
	}
}

// Day is the calendar day of t on the server's clock, as a track holds
// dates. The reader's own day may differ; the server does not know it.
func Day(t time.Time) time.Time {
	y, m, d := t.In(time.Local).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Patch changes a track record; nil fields stay.
type Patch struct {
	Status          *int
	LastChapterRead *float64
	Score           *string    // one of the tracker's Scores
	StartedAt       *time.Time // a day, see Day; a zero time clears it
	FinishedAt      *time.Time
	Private         *bool
}

// Update changes the record and the tracker's entry with it.
func (s *Service) Update(ctx context.Context, uid model.UserID, id model.TrackID, p Patch) (Record, error) {
	tr, _, err := s.loadRecord(ctx, uid, id)
	if err != nil {
		return Record{}, err
	}
	release, err := s.turn(ctx, writeKey{uid, tr.Tracker})
	if err != nil {
		return Record{}, err
	}
	defer release()
	tr, t, err := s.loadRecord(ctx, uid, id)
	if err != nil {
		return Record{}, err
	}
	work, err := s.db.WorkForManga(ctx, uid, tr.MangaID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return Record{}, err
	}
	if work.ID != 0 {
		wtr, wt, err := s.workBinding(ctx, uid, work.ID, tr.Tracker, tr.RemoteID)
		if err != nil {
			return Record{}, err
		}
		if wtr, err = s.update(ctx, uid, wt, wtr, p, true); err != nil {
			return Record{}, err
		}
		return s.saved(ctx, uid, tr.MangaID, wtr)
	}
	if tr, err = s.update(ctx, uid, t, tr, p, false); err != nil {
		return Record{}, err
	}
	return s.saved(ctx, uid, tr.MangaID, tr)
}

// update applies p to the binding tr and sends the whole entry. With fresh
// it starts from the tracker's entry rather than tr: the tracker takes
// every field, so a stale record would send old values back.
func (s *Service) update(ctx context.Context, uid model.UserID, t Tracker, base model.Track, p Patch, fresh bool) (model.Track, error) {
	info := t.Info()
	var tr model.Track
	err := s.call(ctx, uid, t, func(ss Session, l model.TrackerLogin) error {
		tr = base
		if fresh {
			var err error
			if tr, err = s.fetch(ctx, ss, t, base); err != nil {
				return err
			}
		}
		if p.Status != nil {
			if !slices.ContainsFunc(info.Statuses, func(st Status) bool { return st.Value == *p.Status }) {
				return fmt.Errorf("%w: no status %d on %s", model.ErrInvalid, *p.Status, info.Name)
			}
			tr.Status = *p.Status
			if tr.Status == info.Completed {
				s.complete(info, &tr)
				if tr.TotalChapters > 0 {
					tr.LastChapterRead = float64(tr.TotalChapters)
				}
			}
		}
		if p.LastChapterRead != nil {
			if *p.LastChapterRead < 0 {
				return fmt.Errorf("%w: negative chapter", model.ErrInvalid)
			}
			tr = s.progress(info, tr, *p.LastChapterRead)
		}
		if p.Score != nil {
			score, ok := t.Score(l.ScoreFormat, *p.Score)
			if !ok {
				return fmt.Errorf("%w: score %q is not one of %s's", model.ErrInvalid, *p.Score, info.Name)
			}
			tr.Score = score
		}
		if (p.StartedAt != nil || p.FinishedAt != nil) && !info.ReadingDates {
			return fmt.Errorf("%w: %s keeps no reading dates", model.ErrInvalid, info.Name)
		}
		if p.StartedAt != nil {
			tr.StartedAt = p.StartedAt.UTC().Truncate(24 * time.Hour)
		}
		if p.FinishedAt != nil {
			tr.FinishedAt = p.FinishedAt.UTC().Truncate(24 * time.Hour)
		}
		if p.Private != nil {
			if !info.Private {
				return fmt.Errorf("%w: %s has no private entries", model.ErrInvalid, info.Name)
			}
			tr.Private = *p.Private
		}
		var err error
		tr, err = t.Update(ctx, ss, tr)
		return err
	})
	return tr, err
}

// Refresh takes the tracker's entry over the record.
func (s *Service) Refresh(ctx context.Context, uid model.UserID, id model.TrackID) (Record, error) {
	tr, _, err := s.loadRecord(ctx, uid, id)
	if err != nil {
		return Record{}, err
	}
	release, err := s.turn(ctx, writeKey{uid, tr.Tracker})
	if err != nil {
		return Record{}, err
	}
	defer release()
	tr, t, err := s.loadRecord(ctx, uid, id)
	if err != nil {
		return Record{}, err
	}
	work, err := s.db.WorkForManga(ctx, uid, tr.MangaID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return Record{}, err
	}
	if work.ID != 0 {
		wtr, wt, err := s.workBinding(ctx, uid, work.ID, tr.Tracker, tr.RemoteID)
		if err != nil {
			return Record{}, err
		}
		err = s.call(ctx, uid, wt, func(ss Session, _ model.TrackerLogin) (err error) {
			wtr, err = s.fetch(ctx, ss, wt, wtr)
			return err
		})
		if err != nil {
			return Record{}, err
		}
		return s.saved(ctx, uid, tr.MangaID, wtr)
	}
	err = s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) (err error) {
		tr, err = s.fetch(ctx, ss, t, tr)
		return err
	})
	if err != nil {
		return Record{}, err
	}
	return s.saved(ctx, uid, tr.MangaID, tr)
}

// fetch returns the tracker's entry for tr's binding.
func (s *Service) fetch(ctx context.Context, ss Session, t Tracker, tr model.Track) (model.Track, error) {
	remote, found, err := t.Find(ctx, ss, tr.RemoteID)
	if err != nil {
		return tr, err
	}
	if !found {
		return tr, fmt.Errorf("%w: the entry is no longer on the user's %s list", model.ErrNotFound, t.Info().Name)
	}
	remote.ID, remote.UserID, remote.MangaID, remote.Tracker, remote.RemoteID = tr.ID, tr.UserID, tr.MangaID, tr.Tracker, tr.RemoteID
	if remote.URL == "" {
		remote.URL = tr.URL
	}
	return remote, nil
}

// Unbind forgets the record, and with deleteRemote also removes the entry
// from the user's list on trackers that allow it.
func (s *Service) Unbind(ctx context.Context, uid model.UserID, id model.TrackID, deleteRemote bool) error {
	tr, err := s.db.Track(ctx, uid, id)
	if err != nil {
		return err
	}
	release, err := s.turn(ctx, writeKey{uid, tr.Tracker})
	if err != nil {
		return err
	}
	defer release()
	tr, err = s.db.Track(ctx, uid, id)
	if err != nil {
		return err
	}
	if deleteRemote {
		t, err := s.tracker(tr.Tracker)
		if err != nil {
			return fmt.Errorf("%w: tracker %d is not supported", model.ErrUnavailable, tr.Tracker)
		}
		if t.Info().Delete {
			if err := s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) error { return t.Delete(ctx, ss, tr) }); err != nil {
				return err
			}
		}
	}
	return s.db.DeleteMangaTrack(ctx, uid, tr.MangaID, tr.Tracker, tr.RemoteID)
}

func (s *Service) loadRecord(ctx context.Context, uid model.UserID, id model.TrackID) (model.Track, Tracker, error) {
	tr, err := s.db.Track(ctx, uid, id)
	if err != nil {
		return tr, nil, err
	}
	t, err := s.tracker(tr.Tracker)
	if err != nil {
		return tr, nil, fmt.Errorf("%w: tracker %d is not supported", model.ErrUnavailable, tr.Tracker)
	}
	return tr, t, nil
}
