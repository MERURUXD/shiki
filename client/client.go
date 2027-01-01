// Package client is a Go client for Shiki's HTTP API. It depends only on
// the standard library and package api, so hosts such as Sukimi Desktop can
// import it without pulling in the server.
//
// The same client works against a remote server over HTTP and against an
// embedded server in the same process (see InProcess and NewInProcess).
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
)

// Client calls one Shiki server. It is safe for concurrent use.
type Client struct {
	base string
	hc   *http.Client

	// OnSession is called with each new session (login, setup, refresh) so
	// the host can store the refresh token. Set it before first use.
	OnSession func(api.Session)

	mu             sync.Mutex
	session        api.Session
	sessionGen     uint64         // incremented when a session is installed or cleared
	refreshAt      time.Time      // zero: refresh before the next call
	refreshing     *refreshCall   // the refresh in flight, if any
	notifying      bool           // true while a goroutine is delivering OnSession
	pendingNotify  bool           // true when a newer session awaits delivery
	pendingSession pendingSession // latest session snapshot waiting for delivery

	now func() time.Time // time.Now unless a test moves the clock
}

// New returns a client for the server at baseURL, e.g. "http://127.0.0.1:4580".
// A nil hc means http.DefaultClient.
func New(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{base: strings.TrimSuffix(baseURL, "/"), hc: hc}
}

// NewInProcess returns a client that calls h directly; see InProcess.
func NewInProcess(h http.Handler) *Client {
	return New("http://shiki.in-process", &http.Client{Transport: InProcess(h)})
}

// SetSession resumes a stored session. Only the refresh token is needed;
// without a live access token the client refreshes before its first call.
func (c *Client) SetSession(s api.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session, c.refreshAt = s, time.Time{}
	c.sessionGen++
	if s.AccessToken != "" && s.ExpiresIn > 0 {
		c.refreshAt = c.refreshTime(s)
	}
}

// refreshMargin is how long before expiry an access token is replaced; short
// lifetimes use half their length instead.
const refreshMargin = 30 * time.Second

func (c *Client) refreshTime(s api.Session) time.Time {
	ttl := time.Duration(s.ExpiresIn) * time.Second
	return c.clock().Add(ttl - min(refreshMargin, ttl/2))
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Error is a failed call: the HTTP status and the server's error body.
type Error struct {
	Status  int
	Code    string // one of api.Code*
	Message string
	// KeyChange is set with api.CodeKeyChanged.
	KeyChange *api.KeyChange
	// RetryAfter is the parsed Retry-After header when present and valid.
	RetryAfter time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("shiki: %d %s: %s", e.Status, e.Code, e.Message) }

// IsCode reports whether err is a server error with the given api.Code*.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// token returns an access token and its session generation, refreshing first
// when it is missing or due and a refresh token is known.
func (c *Client) token(ctx context.Context) (string, uint64, error) {
	c.mu.Lock()
	s, gen, due := c.session, c.sessionGen, !c.clock().Before(c.refreshAt)
	c.mu.Unlock()
	if s.RefreshToken != "" && (s.AccessToken == "" || due) {
		if err := c.refresh(ctx, s.RefreshToken); err != nil {
			return "", 0, err
		}
		c.mu.Lock()
		s, gen = c.session, c.sessionGen
		c.mu.Unlock()
	}
	return s.AccessToken, gen, nil
}

// retryToken decides what to do after the server rejected used: retry with a
// token another caller has meanwhile obtained, or refresh. If the client's
// session generation has changed since expectedGen (e.g. due to a concurrent
// Login, SetSession, or Logout), it returns an empty token and nil error so
// the caller returns the original 401 instead of replaying across sessions. A
// nil error with an empty token means there is no refresh token (or no
// replacement access token) to retry with, so the caller should return the
// original 401 error; a non-nil error came from refreshing (such as context
// cancellation, a transient gateway/network failure, or 401 from
// /api/v1/auth/refresh) and should be returned to the caller.
func (c *Client) retryToken(ctx context.Context, used string, expectedGen uint64) (tok string, gen uint64, err error) {
	c.mu.Lock()
	s, gen := c.session, c.sessionGen
	c.mu.Unlock()
	if gen != expectedGen {
		return "", 0, nil
	}
	if s.AccessToken != used && s.AccessToken != "" {
		return s.AccessToken, gen, nil
	}
	if s.RefreshToken == "" {
		return "", 0, nil
	}
	if err := c.refresh(ctx, s.RefreshToken); err != nil {
		return "", 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionGen != expectedGen {
		return "", 0, nil
	}
	return c.session.AccessToken, c.sessionGen, nil
}

// refreshTimeout bounds a refresh, which runs apart from its callers.
const refreshTimeout = time.Minute

// refreshCall is one refresh request that concurrent callers share.
type refreshCall struct {
	used string
	gen  uint64
	done chan struct{}
	err  error
}

// refresh rotates the session unless another goroutine already did.
// Callers with the same token wait for one shared request: a second one
// would void the first one's reply, and keeping that reply would log the
// user out. If ctx is already done, refresh returns ctx.Err() without
// starting a background request; once started, the request does not take a
// caller's context, so a caller that gives up does not abort the rotation the
// others wait for, nor lose a reply the server has already acted on.
func (c *Client) refresh(ctx context.Context, used string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.session.RefreshToken != used {
		c.mu.Unlock()
		return nil
	}
	call := c.refreshing
	if call == nil || call.used != used || call.gen != c.sessionGen {
		call = &refreshCall{used: used, gen: c.sessionGen, done: make(chan struct{})}
		c.refreshing = call
		go c.runRefresh(context.WithoutCancel(ctx), call)
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) runRefresh(ctx context.Context, call *refreshCall) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	var s api.Session
	err := c.send(ctx, "POST", "/api/v1/auth/refresh", "", jsonBody(api.RefreshRequest{RefreshToken: call.used}), &s)
	c.mu.Lock()
	if c.refreshing == call {
		c.refreshing = nil
	}
	// A session set or cleared meanwhile, by SetSession, Login, or Logout, wins.
	apply := err == nil && c.sessionGen == call.gen && c.session.RefreshToken == call.used
	var gen uint64
	if apply {
		c.setSessionLocked(s)
		gen = c.sessionGen
	}
	c.mu.Unlock()
	if apply {
		c.sessionChanged(gen, s)
	}
	call.err = err
	close(call.done)
}

func (c *Client) setSessionLocked(s api.Session) {
	c.session, c.refreshAt = s, c.refreshTime(s)
}

func (c *Client) clearSessionLocked() {
	c.session, c.refreshAt = api.Session{}, time.Time{}
	c.sessionGen++
}

func (c *Client) clearSessionIfGen(gen uint64) {
	c.mu.Lock()
	if c.sessionGen == gen {
		c.clearSessionLocked()
	}
	c.mu.Unlock()
}

func (c *Client) clearSessionIfUser(gen uint64, id int64) {
	c.mu.Lock()
	if c.sessionGen == gen && c.session.User.ID != 0 && c.session.User.ID == id {
		c.clearSessionLocked()
	}
	c.mu.Unlock()
}

type pendingSession struct {
	gen     uint64
	session api.Session
}

func (c *Client) isCurrentSessionLocked(gen uint64, s api.Session) bool {
	return c.sessionGen == gen &&
		c.session.RefreshToken == s.RefreshToken &&
		c.session.AccessToken == s.AccessToken
}

// sessionChanged delivers s to OnSession without holding any lock across the
// callback. If another delivery is already running (either concurrently or via
// callback re-entry), the latest current snapshot is recorded for the active
// notifier to drain after its callback returns, preserving non-overlapping,
// monotonic delivery without deadlocking re-entrant callers.
func (c *Client) sessionChanged(gen uint64, s api.Session) {
	fn := c.OnSession
	if fn == nil {
		return
	}
	c.mu.Lock()
	if !c.isCurrentSessionLocked(gen, s) {
		c.mu.Unlock()
		return
	}
	if c.notifying {
		c.pendingNotify = true
		c.pendingSession = pendingSession{gen: gen, session: s}
		c.mu.Unlock()
		return
	}
	c.notifying = true
	c.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			c.notifying = false
			c.pendingNotify = false
			c.pendingSession = pendingSession{}
			c.mu.Unlock()
		}
	}()

	for {
		fn(s)
		c.mu.Lock()
		if !c.pendingNotify {
			c.notifying = false
			completed = true
			c.mu.Unlock()
			return
		}
		next := c.pendingSession
		c.pendingNotify = false
		c.pendingSession = pendingSession{}
		if !c.isCurrentSessionLocked(next.gen, next.session) {
			c.notifying = false
			completed = true
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		s = next.session
	}
}

type body struct {
	r                func() io.Reader // nil: no body; called again for a retry
	contentType      string
	header           http.Header
	allowNotModified bool
}

func jsonBody(v any) body {
	data, err := json.Marshal(v)
	if err != nil {
		return body{r: func() io.Reader { return errReader{err} }}
	}
	return body{r: func() io.Reader { return bytes.NewReader(data) }, contentType: "application/json"}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// call sends an authenticated request, refreshing and retrying once if the
// server says the access token has expired. If refreshing fails, the refresh
// error is returned instead of the initial 401.
func (c *Client) call(ctx context.Context, method, path string, in body, out any) error {
	_, err := c.callWithGen(ctx, method, path, in, out)
	return err
}

func (c *Client) callWithGen(ctx context.Context, method, path string, in body, out any) (uint64, error) {
	tok, gen, err := c.token(ctx)
	if err != nil {
		return 0, err
	}
	err = c.send(ctx, method, path, tok, in, out)
	if !IsCode(err, api.CodeUnauthorized) || tok == "" {
		return gen, err
	}
	retry, retryGen, refreshErr := c.retryToken(ctx, tok, gen)
	if refreshErr != nil {
		return 0, refreshErr
	}
	if retry == "" {
		return gen, err
	}
	return retryGen, c.send(ctx, method, path, retry, in, out)
}

// do sends a request and returns the response for the caller to read when
// it is a 2xx success (or 304 when in.allowNotModified is set); other
// responses are closed and returned as *Error.
func (c *Client) do(ctx context.Context, method, path, token string, in body) (*http.Response, error) {
	var r io.Reader
	if in.r != nil {
		r = in.r()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return nil, err
	}
	for k, v := range in.header {
		req.Header[k] = v
	}
	if in.contentType != "" {
		req.Header.Set("Content-Type", in.contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return resp, nil
	}
	if in.allowNotModified && resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	defer resp.Body.Close()
	var ae api.Error
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(data, &ae) != nil || ae.Code == "" {
		if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
			ae.Code, ae.Message = api.CodeInternal, redirectErrorMessage(resp)
		} else {
			ae.Code, ae.Message = fallbackErrorCode(resp.StatusCode), strings.TrimSpace(string(data))
		}
	}
	return nil, &Error{
		Status:     resp.StatusCode,
		Code:       ae.Code,
		Message:    ae.Message,
		KeyChange:  ae.KeyChange,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.clock),
	}
}

// maxRetryAfter bounds parsed Retry-After values so malformed or huge headers
// cannot overflow time.Duration.
const maxRetryAfter = 365 * 24 * time.Hour

// fallbackErrorCode maps non-JSON error statuses to api.Code* only for
// transport/gateway codes that callers will not treat as authoritative Shiki
// rejections. Authoritative statuses (400/401/403/404/409) and 503 (where
// api.CodeUnavailable means "no installed plugin") stay api.CodeInternal so
// reverse-proxy or WAF pages cannot log the user out or drop queued mutations.
func fallbackErrorCode(status int) string {
	switch status {
	case http.StatusRequestEntityTooLarge:
		return api.CodeTooLarge
	case http.StatusTooManyRequests:
		return api.CodeTooManyRequests
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return api.CodeUpstream
	default:
		return api.CodeInternal
	}
}

func parseRetryAfter(raw string, now func() time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if isASCIIDigits(raw) {
		secs, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || secs > uint64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	t, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}
	d := t.Sub(now())
	if d <= 0 {
		return 0
	}
	return min(d, maxRetryAfter)
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func redirectErrorMessage(resp *http.Response) string {
	if target := sanitizeRedirectLocation(resp.Header.Get("Location")); target != "" {
		return "unexpected redirect to " + target
	}
	if text := http.StatusText(resp.StatusCode); text != "" {
		return fmt.Sprintf("unexpected redirect (%s)", text)
	}
	return fmt.Sprintf("unexpected redirect (%d)", resp.StatusCode)
}

func sanitizeRedirectLocation(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || (u.Host == "" && u.Path == "") {
		return ""
	}
	clean := url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return clean.String()
}

func (c *Client) send(ctx context.Context, method, path, token string, in body, out any) error {
	resp, err := c.do(ctx, method, path, token, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.call(ctx, "GET", path, body{}, out)
}

// Server and account.

func (c *Client) Info(ctx context.Context) (api.ServerInfo, error) {
	var v api.ServerInfo
	return v, c.send(ctx, "GET", "/api/v1/info", "", body{}, &v)
}

// Health reports whether the server is up, without signing in.
func (c *Client) Health(ctx context.Context) error {
	var v api.Health
	return c.send(ctx, "GET", "/api/v1/health", "", body{}, &v)
}

// Setup claims a new server with the token from its data directory and
// logs in as the new admin.
func (c *Client) Setup(ctx context.Context, name, password, setupToken string) (api.Session, error) {
	return c.startSession(ctx, "/api/v1/auth/setup", api.SetupRequest{Credentials: api.Credentials{Name: name, Password: password}, SetupToken: setupToken})
}

func (c *Client) Login(ctx context.Context, name, password string) (api.Session, error) {
	return c.startSession(ctx, "/api/v1/auth/login", api.Credentials{Name: name, Password: password})
}

func (c *Client) startSession(ctx context.Context, path string, in any) (api.Session, error) {
	var s api.Session
	if err := c.send(ctx, "POST", path, "", jsonBody(in), &s); err != nil {
		return s, err
	}
	c.mu.Lock()
	c.setSessionLocked(s)
	c.sessionGen++
	gen := c.sessionGen
	c.mu.Unlock()
	c.sessionChanged(gen, s)
	return s, nil
}

// Logout ends the session on the server and forgets it. Local session state is
// cleared before sending the logout request so an in-flight refresh cannot
// reinstate a revoked token and a concurrent Login/SetSession is not wiped.
func (c *Client) Logout(ctx context.Context) error {
	c.mu.Lock()
	s, due := c.session, !c.clock().Before(c.refreshAt)
	c.clearSessionLocked()
	c.mu.Unlock()

	if s.AccessToken != "" && !due {
		err := c.send(ctx, "POST", "/api/v1/auth/logout", s.AccessToken, body{}, nil)
		if !IsCode(err, api.CodeUnauthorized) || s.RefreshToken == "" {
			return err
		}
	}
	if s.RefreshToken != "" {
		tok, err := c.refreshForLogout(ctx, s.RefreshToken)
		if err != nil {
			return err
		}
		return c.send(ctx, "POST", "/api/v1/auth/logout", tok, body{}, nil)
	}
	return c.send(ctx, "POST", "/api/v1/auth/logout", s.AccessToken, body{}, nil)
}

// refreshForLogout exchanges refreshToken for a throwaway access token using
// the caller's context, without mutating client session state or invoking
// OnSession.
func (c *Client) refreshForLogout(ctx context.Context, refreshToken string) (string, error) {
	var s api.Session
	if err := c.send(ctx, "POST", "/api/v1/auth/refresh", "", jsonBody(api.RefreshRequest{RefreshToken: refreshToken}), &s); err != nil {
		return "", err
	}
	return s.AccessToken, nil
}

func (c *Client) Me(ctx context.Context) (api.User, error) {
	var u api.User
	return u, c.get(ctx, "/api/v1/me", &u)
}

// ChangePassword ends every session of the user, this one included.
func (c *Client) ChangePassword(ctx context.Context, current, next string) error {
	gen, err := c.callWithGen(ctx, "PUT", "/api/v1/me/password", jsonBody(api.SetPasswordRequest{CurrentPassword: current, Password: next}), nil)
	if err != nil {
		return err
	}
	c.clearSessionIfGen(gen)
	return nil
}

func (c *Client) Users(ctx context.Context) ([]api.User, error) {
	var v []api.User
	return v, c.get(ctx, "/api/v1/users", &v)
}

func (c *Client) CreateUser(ctx context.Context, req api.CreateUserRequest) (api.User, error) {
	var u api.User
	return u, c.call(ctx, "POST", "/api/v1/users", jsonBody(req), &u)
}

func (c *Client) DeleteUser(ctx context.Context, id int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/users/%d", id), body{}, nil)
}

// ResetPassword sets a user's password and ends every session of that user,
// forgetting the local session if it belongs to the target user.
func (c *Client) ResetPassword(ctx context.Context, id int64, password string) error {
	gen, err := c.callWithGen(ctx, "PUT", fmt.Sprintf("/api/v1/users/%d/password", id), jsonBody(api.SetPasswordRequest{Password: password}), nil)
	if err != nil {
		return err
	}
	c.clearSessionIfUser(gen, id)
	return nil
}

// Library and categories.

func (c *Client) Library(ctx context.Context) (api.Library, error) {
	var v api.Library
	return v, c.get(ctx, "/api/v1/library", &v)
}

func (c *Client) AddToLibrary(ctx context.Context, manga int64) error {
	return c.call(ctx, "PUT", fmt.Sprintf("/api/v1/library/%d", manga), body{}, nil)
}

// RemoveFromLibrary keeps reading progress for when the manga is re-added.
func (c *Client) RemoveFromLibrary(ctx context.Context, manga int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/library/%d", manga), body{}, nil)
}

// SetMangaCategories replaces a library manga's categories; none means the
// default category.
func (c *Client) SetMangaCategories(ctx context.Context, manga int64, categories []int64) error {
	if categories == nil {
		categories = []int64{}
	}
	return c.call(ctx, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", manga), jsonBody(api.SetCategories{CategoryIDs: categories}), nil)
}

// RemoveManyFromLibrary takes the manga out of the library, keeping their
// reading state.
func (c *Client) RemoveManyFromLibrary(ctx context.Context, manga ...int64) error {
	return c.call(ctx, "POST", "/api/v1/library/delete", jsonBody(api.MangaIDs{IDs: manga}), nil)
}

// ChangeCategories adds library manga to categories and takes them out of
// others, all or nothing.
func (c *Client) ChangeCategories(ctx context.Context, ch api.ChangeCategories) error {
	return c.call(ctx, "POST", "/api/v1/library/categories", jsonBody(ch), nil)
}

func uniqueMangaIDs(manga []int64) []int64 {
	seen := make(map[int64]bool, len(manga))
	return slices.DeleteFunc(slices.Clone(manga), func(id int64) bool {
		dup := seen[id]
		seen[id] = true
		return dup
	})
}

// ChaptersOf lists the chapters of several manga with the caller's state,
// without meta, manga by manga in the order given. Over api.MaxChaptersOf
// manga take one request per that many, so the listing may span changes
// made between them.
func (c *Client) ChaptersOf(ctx context.Context, manga ...int64) ([]api.Chapter, error) {
	out := []api.Chapter{}
	for ids := range slices.Chunk(uniqueMangaIDs(manga), api.MaxChaptersOf) {
		var v []api.Chapter
		if err := c.call(ctx, "POST", "/api/v1/chapters/of", jsonBody(api.MangaIDs{IDs: ids}), &v); err != nil {
			return nil, err
		}
		out = append(out, v...)
	}
	return out, nil
}

func (c *Client) Categories(ctx context.Context) ([]api.Category, error) {
	var v []api.Category
	return v, c.get(ctx, "/api/v1/categories", &v)
}

// RestorePresets recreates missing default categories and returns all categories.
func (c *Client) RestorePresets(ctx context.Context) ([]api.Category, error) {
	var v []api.Category
	return v, c.call(ctx, "POST", "/api/v1/categories/presets/restore", body{}, &v)
}

func (c *Client) CreateCategory(ctx context.Context, name string) (api.Category, error) {
	return c.CreateCategoryWithIcon(ctx, name, "")
}

func (c *Client) CreateCategoryWithIcon(ctx context.Context, name, icon string) (api.Category, error) {
	var v api.Category
	return v, c.call(ctx, "POST", "/api/v1/categories", jsonBody(api.CategoryRequest{Name: name, Icon: icon}), &v)
}

func (c *Client) UpdateCategory(ctx context.Context, id int64, p api.CategoryPatch) (api.Category, error) {
	var v api.Category
	return v, c.call(ctx, "PATCH", fmt.Sprintf("/api/v1/categories/%d", id), jsonBody(p), &v)
}

func (c *Client) DeleteCategory(ctx context.Context, id int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/categories/%d", id), body{}, nil)
}

// ReorderCategories sets the order; ids must list every category once.
func (c *Client) ReorderCategories(ctx context.Context, ids []int64) error {
	return c.call(ctx, "PUT", "/api/v1/categories/order", jsonBody(api.CategoryOrder{IDs: ids}), nil)
}

// Manga and reading state.

func (c *Client) Manga(ctx context.Context, id int64) (api.MangaDetail, error) {
	var v api.MangaDetail
	return v, c.get(ctx, fmt.Sprintf("/api/v1/manga/%d", id), &v)
}

// MangaSummaries summarizes up to 10 000 manga for the caller, in the order
// asked; ids that name no manga are left out.
func (c *Client) MangaSummaries(ctx context.Context, ids ...int64) ([]api.MangaSummary, error) {
	var v []api.MangaSummary
	return v, c.call(ctx, "POST", "/api/v1/manga/summaries", jsonBody(api.MangaSummariesRequest{IDs: ids}), &v)
}

// ResolveManga returns the Shiki ids of manga named as on a Mihon-family
// server, in order, adding the ones Shiki lacks. At most api.MaxBatch.
func (c *Client) ResolveManga(ctx context.Context, manga ...api.MihonManga) ([]int64, error) {
	var v api.ResolvedManga
	return v.IDs, c.call(ctx, "POST", "/api/v1/manga/resolve", jsonBody(api.ResolveMangaRequest{Manga: manga}), &v)
}

// PatchChapters changes chapter states and returns the unread count of
// each manga they belong to, after the change.
func (c *Client) PatchChapters(ctx context.Context, p api.PatchChapters) ([]api.MangaUnread, error) {
	var v api.ChaptersPatched
	return v.Manga, c.call(ctx, "PATCH", "/api/v1/chapters/state", jsonBody(p), &v)
}

// History returns one page of the last read chapter of each manga; pass
// the previous page's Next as cursor, and limit 0 for the server default.
func (c *Client) History(ctx context.Context, cursor string, limit int) (api.HistoryPage, error) {
	return c.history(ctx, url.Values{"group": {"manga"}}, cursor, limit)
}

// ChapterHistory is History listing every read chapter.
func (c *Client) ChapterHistory(ctx context.Context, cursor string, limit int) (api.HistoryPage, error) {
	return c.history(ctx, url.Values{"group": {"chapter"}}, cursor, limit)
}

// WorkHistory lists every read chapter of the caller's work.
func (c *Client) WorkHistory(ctx context.Context, workID int64, cursor string, limit int) (api.HistoryPage, error) {
	return c.history(ctx, url.Values{"group": {"chapter"}, "workId": {fmt.Sprint(workID)}}, cursor, limit)
}

// DeleteHistory forgets when chapters were read and reports how many left
// history; see api.HistoryDelete.
func (c *Client) DeleteHistory(ctx context.Context, d api.HistoryDelete) (int, error) {
	var v api.HistoryDeleted
	err := c.call(ctx, "POST", "/api/v1/history/delete", jsonBody(d), &v)
	return v.Cleared, err
}

func (c *Client) history(ctx context.Context, q url.Values, cursor string, limit int) (api.HistoryPage, error) {
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	var v api.HistoryPage
	return v, c.get(ctx, "/api/v1/history?"+q.Encode(), &v)
}

// MetaQuery selects the caller's meta entries of one scope (global when
// empty). Empty fields match everything; otherwise Target matches one
// target, Manga (for chapter meta) the chapters of one manga, Prefix keys
// starting with it and Keys exactly those keys.
type MetaQuery struct {
	Scope  string
	Target *int64
	Manga  *int64
	Prefix string
	Keys   []string
}

func (c *Client) Meta(ctx context.Context, mq MetaQuery) ([]api.MetaEntry, error) {
	q := url.Values{}
	if mq.Scope != "" {
		q.Set("scope", mq.Scope)
	}
	if mq.Prefix != "" {
		q.Set("prefix", mq.Prefix)
	}
	if mq.Target != nil {
		q.Set("target", fmt.Sprint(*mq.Target))
	}
	if mq.Manga != nil {
		q.Set("manga", fmt.Sprint(*mq.Manga))
	}
	q["key"] = mq.Keys
	var v api.MetaList
	return v.Entries, c.get(ctx, "/api/v1/meta?"+q.Encode(), &v)
}

func (c *Client) SetMeta(ctx context.Context, entries ...api.MetaEntry) error {
	return c.call(ctx, "PUT", "/api/v1/meta", jsonBody(api.MetaList{Entries: entries}), nil)
}

func (c *Client) DeleteMeta(ctx context.Context, keys ...api.MetaKey) error {
	return c.call(ctx, "POST", "/api/v1/meta/delete", jsonBody(api.MetaDelete{Keys: keys}), nil)
}

// Backups and jobs. Backup bodies are buffered so a call can be retried
// after a token refresh.

func backupBody(data []byte) body {
	return body{r: func() io.Reader { return bytes.NewReader(data) }, contentType: "application/octet-stream"}
}

func (c *Client) ValidateBackup(ctx context.Context, backup []byte) (api.BackupValidation, error) {
	var v api.BackupValidation
	return v, c.call(ctx, "POST", "/api/v1/backup/validate", backupBody(backup), &v)
}

// ImportBackup starts an import job; follow it with Job or Events.
func (c *Client) ImportBackup(ctx context.Context, backup []byte) (api.Job, error) {
	var v api.Job
	return v, c.call(ctx, "POST", "/api/v1/backup/import", backupBody(backup), &v)
}

// ImportBackupAs imports a backup taken from Suwayomi as account, so that
// only that account's per-account Sukimi meta becomes the user's own (see
// api.ImportMetaAccountParam). It needs API level 2: older servers ignore
// the account.
func (c *Client) ImportBackupAs(ctx context.Context, backup []byte, account int64) (api.Job, error) {
	return c.ImportBackupWith(ctx, backup, ImportOptions{MetaAccount: &account})
}

// ImportOptions adjusts ImportBackupWith.
type ImportOptions struct {
	// MetaAccount is the account of ImportBackupAs. Nil leaves it to the
	// backup.
	MetaAccount *int64
	// PreferBackup lets the backup's values replace the user's own (see
	// api.ImportPreferParam). Servers below API level 28 always do.
	PreferBackup bool
}

// ImportBackupWith is ImportBackup with options.
func (c *Client) ImportBackupWith(ctx context.Context, backup []byte, opts ImportOptions) (api.Job, error) {
	q := url.Values{}
	if opts.MetaAccount != nil {
		q.Set(api.ImportMetaAccountParam, strconv.FormatInt(*opts.MetaAccount, 10))
	}
	if opts.PreferBackup {
		q.Set(api.ImportPreferParam, api.ImportPreferBackup)
	}
	path := "/api/v1/backup/import"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var v api.Job
	return v, c.call(ctx, "POST", path, backupBody(backup), &v)
}

// ExportBackup writes a Mihon-compatible backup to w and returns how many
// manga it had to leave out.
func (c *Client) ExportBackup(ctx context.Context, w io.Writer) (skipped int, err error) {
	resp, err := c.stream(ctx, "/api/v1/backup/export")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	skipped, err = strconv.Atoi(resp.Header.Get("X-Shiki-Skipped"))
	if err != nil {
		return 0, fmt.Errorf("client: export without a skipped count: %w", err)
	}
	_, err = io.Copy(w, resp.Body)
	return skipped, err
}

// PreviewBackupExport reports what ExportBackup would leave out before the
// export runs: the count and up to 100 titles of manga whose source has no
// Mihon id, with api.BackupExportPreview.Truncated set when more are
// skipped than listed. It needs API level 3; the count is advisory, and
// ExportBackup's skipped return is the actual number.
func (c *Client) PreviewBackupExport(ctx context.Context) (api.BackupExportPreview, error) {
	var v api.BackupExportPreview
	return v, c.get(ctx, "/api/v1/backup/export/preview", &v)
}

// stream sends an authenticated GET and returns the open response.
func (c *Client) stream(ctx context.Context, path string) (*http.Response, error) {
	return c.streamWith(ctx, path, body{})
}

func (c *Client) streamWith(ctx context.Context, path string, in body) (*http.Response, error) {
	tok, gen, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "GET", path, tok, in)
	if !IsCode(err, api.CodeUnauthorized) || tok == "" {
		return resp, err
	}
	retry, _, refreshErr := c.retryToken(ctx, tok, gen)
	if refreshErr != nil {
		return nil, refreshErr
	}
	if retry == "" {
		return nil, err
	}
	return c.do(ctx, "GET", path, retry, in)
}

// Open fetches a server path the API handed out, such as a page or cover
// image, and returns the open response for the caller to read and close.
// With etag set the server may answer 304 Not Modified with no body.
func (c *Client) Open(ctx context.Context, path, etag string) (*http.Response, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("client: %q is not a server path", path)
	}
	var in body
	if etag != "" {
		in.header = http.Header{"If-None-Match": {etag}}
		in.allowNotModified = true
	}
	return c.streamWith(ctx, path, in)
}

func (c *Client) Jobs(ctx context.Context) ([]api.Job, error) {
	var v []api.Job
	return v, c.get(ctx, "/api/v1/jobs", &v)
}

func (c *Client) Job(ctx context.Context, id string) (api.Job, error) {
	var v api.Job
	return v, c.get(ctx, "/api/v1/jobs/"+url.PathEscape(id), &v)
}

// Updates lists new chapters in the library, newest first.
func (c *Client) Updates(ctx context.Context, cursor string, limit int) (api.UpdatesPage, error) {
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	var v api.UpdatesPage
	return v, c.get(ctx, "/api/v1/updates?"+q.Encode(), &v)
}

// UpdateLibrary starts a "library.update" job refreshing the library, or
// one category of it.
func (c *Client) LibraryUpdateStatus(ctx context.Context) (api.LibraryUpdateStatus, error) {
	var v api.LibraryUpdateStatus
	return v, c.get(ctx, "/api/v1/library/update", &v)
}

func (c *Client) UpdateLibrary(ctx context.Context, req api.LibraryUpdateRequest) (api.Job, error) {
	var v api.Job
	return v, c.call(ctx, "POST", "/api/v1/library/update", jsonBody(req), &v)
}

// ServerSettings needs an admin.
func (c *Client) ServerSettings(ctx context.Context) (api.ServerSettings, error) {
	var v api.ServerSettings
	return v, c.get(ctx, "/api/v1/server/settings", &v)
}

// UpdateServerSettings changes the given server settings, all or none,
// and returns them all. It needs an admin.
func (c *Client) UpdateServerSettings(ctx context.Context, p api.ServerSettingsPatch) (api.ServerSettings, error) {
	var v api.ServerSettings
	return v, c.call(ctx, "PATCH", "/api/v1/server/settings", jsonBody(p), &v)
}

// Settings returns the caller's own settings.
func (c *Client) Settings(ctx context.Context) (api.UserSettings, error) {
	var v api.UserSettings
	return v, c.get(ctx, "/api/v1/me/settings", &v)
}

// UpdateSettings changes the given settings of the caller and returns them
// all.
func (c *Client) UpdateSettings(ctx context.Context, p api.UserSettingsPatch) (api.UserSettings, error) {
	var v api.UserSettings
	return v, c.call(ctx, "PATCH", "/api/v1/me/settings", jsonBody(p), &v)
}

// Migrate moves the caller's data on a manga to another one, typically the
// same series on another source.
func (c *Client) Migrate(ctx context.Context, manga int64, req api.MigrateRequest) (api.MigrateResult, error) {
	var v api.MigrateResult
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/manga/%d/migrate", manga), jsonBody(req), &v)
}

// RecordReading reports reading sessions and returns how many were dropped
// because their chapter no longer exists.
func (c *Client) RecordReading(ctx context.Context, sessions ...api.ReadingSession) (int, error) {
	var v api.ReadingRecorded
	err := c.call(ctx, "POST", "/api/v1/reading/sessions", jsonBody(api.ReadingSessions{Sessions: sessions}), &v)
	return v.Skipped, err
}

// ReadingQuery selects reported sessions by start time (Since inclusive,
// Until exclusive), work, manga and chapter. Filters intersect. Pass the
// previous page's Next as Cursor with the same filters. Zero fields use the
// server defaults.
type ReadingQuery struct {
	Since, Until       time.Time
	WorkID             int64
	MangaID, ChapterID int64
	Cursor             string
	Limit              int
}

func (c *Client) ReadingSessions(ctx context.Context, q ReadingQuery) (api.ReadingPage, error) {
	v := readingValues(q.Since, q.Until, q.WorkID, q.MangaID, q.ChapterID)
	if q.Cursor != "" {
		v.Set("cursor", q.Cursor)
	}
	if q.Limit != 0 {
		v.Set("limit", fmt.Sprint(q.Limit))
	}
	var out api.ReadingPage
	return out, c.get(ctx, "/api/v1/reading/sessions?"+v.Encode(), &out)
}

// ReadingSamples returns up to 20 recent sessions with known page sets
// per manga, newest first within each manga. Pass the member manga IDs
// of each work, including standalone manga. Duplicate IDs are ignored.
// Each batch of api.MaxSampleManga distinct IDs is a separate snapshot.
func (c *Client) ReadingSamples(ctx context.Context, manga ...int64) ([]api.ReadingSample, error) {
	out := []api.ReadingSample{}
	for ids := range slices.Chunk(uniqueMangaIDs(manga), api.MaxSampleManga) {
		var batch []api.ReadingSample
		if err := c.call(ctx, "POST", "/api/v1/reading/samples", jsonBody(api.MangaIDs{IDs: ids}), &batch); err != nil {
			return nil, err
		}
		out = append(out, batch...)
	}
	return out, nil
}

// StatsQuery bounds Stats; zero values leave a bound open.
// WorkID, MangaID and ChapterID intersect to scope the activity. Library
// counts cover the caller's whole library. Time, sessions and pages use the session start.
// Completions use the time of the completion. Since includes the given
// time and Until excludes it.
type StatsQuery struct {
	Since, Until time.Time
	UTCOffset    time.Duration // where the caller's days start
	Top          int           // entries ranked by reading time; 0 means the server's default
	WorkID       int64
	MangaID      int64
	ChapterID    int64
	GroupByWork  bool // return TopWorks in place of TopManga
}

func (c *Client) Stats(ctx context.Context, q StatsQuery) (api.Stats, error) {
	v := readingValues(q.Since, q.Until, q.WorkID, q.MangaID, q.ChapterID)
	if q.GroupByWork {
		v.Set("groupBy", "work")
	}
	if q.UTCOffset != 0 {
		v.Set("utcOffset", fmt.Sprint(int(q.UTCOffset/time.Minute)))
	}
	if q.Top > 0 {
		v.Set("top", fmt.Sprint(q.Top))
	}
	var out api.Stats
	return out, c.get(ctx, "/api/v1/stats?"+v.Encode(), &out)
}

func readingValues(since, until time.Time, work, manga, chapter int64) url.Values {
	v := url.Values{}
	if !since.IsZero() {
		v.Set("since", since.Format(time.RFC3339Nano))
	}
	if !until.IsZero() {
		v.Set("until", until.Format(time.RFC3339Nano))
	}
	if work != 0 {
		v.Set("workId", fmt.Sprint(work))
	}
	if manga != 0 {
		v.Set("mangaId", fmt.Sprint(manga))
	}
	if chapter != 0 {
		v.Set("chapterId", fmt.Sprint(chapter))
	}
	return v
}

// Admin: full server backups.

func (c *Client) ServerBackups(ctx context.Context) ([]api.ServerBackup, error) {
	var v []api.ServerBackup
	return v, c.get(ctx, "/api/v1/server-backups", &v)
}

// ServerBackupStatus reports whether the last server backup failed.
func (c *Client) ServerBackupStatus(ctx context.Context) (api.ServerBackupStatus, error) {
	var v api.ServerBackupStatus
	return v, c.get(ctx, "/api/v1/server-backups/status", &v)
}

func (c *Client) CreateServerBackup(ctx context.Context) (api.ServerBackup, error) {
	var v api.ServerBackup
	return v, c.call(ctx, "POST", "/api/v1/server-backups", body{}, &v)
}

// DownloadServerBackup writes a backup to w.
func (c *Client) DownloadServerBackup(ctx context.Context, name string, w io.Writer) error {
	resp, err := c.stream(ctx, "/api/v1/server-backups/"+url.PathEscape(name))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}

func (c *Client) DeleteServerBackup(ctx context.Context, name string) error {
	return c.call(ctx, "DELETE", "/api/v1/server-backups/"+url.PathEscape(name), body{}, nil)
}

// Trackers lists the trackers with the caller's login to each.
func (c *Client) Trackers(ctx context.Context) ([]api.Tracker, error) {
	var v []api.Tracker
	return v, c.get(ctx, "/api/v1/trackers", &v)
}

// AuthorizeTracker starts a per-user OAuth sign-in attempt for tracker and
// returns its authorization URL (requires ServerInfo.APILevel >= 32). For
// authorization-code trackers the URL carries a single-use server state (and
// an independent PKCE challenge where supported) and TrackerAuth.RequireState
// is true; clients should preserve that state and submit the callback URL to
// LoginTracker with RequireState set to auth.RequireState. Implicit-grant
// trackers (such as AniList, where RequireState is false) and pasted-token
// logins must leave RequireState false.
func (c *Client) AuthorizeTracker(ctx context.Context, tracker int64) (api.TrackerAuth, error) {
	var v api.TrackerAuth
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/trackers/%d/authorize", tracker), body{}, &v)
}

// LoginTracker logs the caller in to a tracker with the URL it sent them
// back to, or a token they pasted.
func (c *Client) LoginTracker(ctx context.Context, tracker int64, req api.TrackerLogin) (api.Tracker, error) {
	var v api.Tracker
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/trackers/%d/login", tracker), jsonBody(req), &v)
}

// LogoutTracker forgets the caller's login; their track records stay.
func (c *Client) LogoutTracker(ctx context.Context, tracker int64) error {
	return c.call(ctx, "POST", fmt.Sprintf("/api/v1/trackers/%d/logout", tracker), body{}, nil)
}

// SearchTracker looks entries up on a tracker; "id:<n>" finds one by id.
func (c *Client) SearchTracker(ctx context.Context, tracker int64, query string) ([]api.TrackSearchResult, error) {
	var v api.TrackSearchResults
	err := c.get(ctx, fmt.Sprintf("/api/v1/trackers/%d/search?", tracker)+url.Values{"q": {query}}.Encode(), &v)
	return v.Results, err
}

// Tracks lists the caller's track records of the given manga, or of all.
func (c *Client) Tracks(ctx context.Context, manga ...int64) ([]api.Track, error) {
	q := url.Values{}
	for _, id := range manga {
		q.Add("manga", fmt.Sprint(id))
	}
	var v api.Tracks
	err := c.get(ctx, "/api/v1/tracks?"+q.Encode(), &v)
	return v.Tracks, err
}

// BindTrack binds a manga to an entry on a tracker. When the manga belongs
// to a work, the binding is written to every member of the work and fails
// with api.CodeConflict if any member is bound to another entry on the same
// tracker (including rebinding this manga).
func (c *Client) BindTrack(ctx context.Context, manga int64, req api.TrackBind) (api.Track, error) {
	var v api.Track
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/manga/%d/tracks", manga), jsonBody(req), &v)
}

// UpdateTrack changes a track record and the tracker's entry with it. When
// the manga belongs to a work, the update is written to every member of the
// work and fails with api.CodeConflict while members hold conflicting
// entries on the same tracker.
func (c *Client) UpdateTrack(ctx context.Context, id int64, p api.TrackPatch) (api.Track, error) {
	var v api.Track
	return v, c.call(ctx, "PATCH", fmt.Sprintf("/api/v1/tracks/%d", id), jsonBody(p), &v)
}

// RefreshTrack takes the tracker's entry over the record. When the manga
// belongs to a work, the refreshed entry is written to every member of the
// work and fails with api.CodeConflict while members hold conflicting
// entries on the same tracker.
func (c *Client) RefreshTrack(ctx context.Context, id int64) (api.Track, error) {
	var v api.Track
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/tracks/%d/refresh", id), body{}, &v)
}

// WorkTracks lists a work's bindings.
func (c *Client) WorkTracks(ctx context.Context, work int64) ([]api.WorkTrack, error) {
	var v api.WorkTracks
	err := c.get(ctx, fmt.Sprintf("/api/v1/works/%d/tracks", work), &v)
	return v.Tracks, err
}

// BindWorkTrack binds every member of a work to an entry on a tracker.
func (c *Client) BindWorkTrack(ctx context.Context, work int64, req api.WorkTrackBind) (api.WorkTrack, error) {
	var v api.WorkTrack
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/works/%d/tracks", work), jsonBody(req), &v)
}

// UpdateWorkTrack changes a work's binding to entry on tracker.
func (c *Client) UpdateWorkTrack(ctx context.Context, work, tracker, entry int64, p api.TrackPatch) (api.WorkTrack, error) {
	var v api.WorkTrack
	return v, c.call(ctx, "PATCH", fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", work, tracker, entry), jsonBody(p), &v)
}

// RefreshWorkTrack takes the tracker's entry over a work's binding.
func (c *Client) RefreshWorkTrack(ctx context.Context, work, tracker, entry int64) (api.WorkTrack, error) {
	var v api.WorkTrack
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/refresh", work, tracker, entry), body{}, &v)
}

// AdvanceWorkTrack moves a work's entry forward, never back.
func (c *Client) AdvanceWorkTrack(ctx context.Context, work, tracker, entry int64, p api.TrackProgress) (api.WorkTrack, error) {
	var v api.WorkTrack
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/progress", work, tracker, entry), jsonBody(p), &v)
}

// UnbindWorkTrack forgets a work's binding to entry on tracker;
// deleteRemote also removes the entry from the caller's list on trackers
// that allow it.
func (c *Client) UnbindWorkTrack(ctx context.Context, work, tracker, entry int64, deleteRemote bool) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d?remote=%t", work, tracker, entry, deleteRemote), body{}, nil)
}

// UnbindTrack forgets a track record; deleteRemote also removes the entry
// from the caller's list on trackers that allow it. When the manga belongs
// to a work, every member's binding to the same entry on that tracker is
// removed.
func (c *Client) UnbindTrack(ctx context.Context, id int64, deleteRemote bool) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/tracks/%d?remote=%t", id, deleteRemote), body{}, nil)
}
