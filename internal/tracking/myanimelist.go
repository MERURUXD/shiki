package tracking

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/model"
)

// MyAnimeListConfig points the MyAnimeList client at its endpoints.
type MyAnimeListConfig struct {
	// ClientID and RedirectURL of Shiki's app on MyAnimeList. The app is a
	// public client and has no secret. The redirect must be the one
	// registered with the app.
	ClientID    string
	RedirectURL string
	APIURL      string
	OAuthURL    string // the OAuth base, without /authorize
	SiteURL     string // for entry links
	UA          string
	HTTP        *http.Client
}

// MyAnimeList's own endpoints.
func MyAnimeListEndpoints() MyAnimeListConfig {
	return MyAnimeListConfig{
		APIURL:   "https://api.myanimelist.net/v2",
		OAuthURL: "https://myanimelist.net/v1/oauth2",
		SiteURL:  "https://myanimelist.net",
	}
}

// MyAnimeList list statuses, as Mihon numbers them.
const (
	malReading   = 1
	malCompleted = 2
	malOnHold    = 3
	malDropped   = 4
	malPlanned   = 6
	malRereading = 7
)

// Rereading is no status there but a flag on a reading entry.
var malStatuses = map[int]string{
	malReading: "reading", malCompleted: "completed", malOnHold: "on_hold",
	malDropped: "dropped", malPlanned: "plan_to_read", malRereading: "reading",
}

// Queries outside these lengths, in characters, are refused with a 400.
const (
	malMinQuery = 3
	malMaxQuery = 64
)

type myAnimeList struct {
	c         MyAnimeListConfig
	legacyKey [32]byte
}

func NewMyAnimeList(c MyAnimeListConfig) Tracker {
	if c.HTTP == nil {
		c.HTTP = HTTPClient()
	}
	m := &myAnimeList{c: c}
	rand.Read(m.legacyKey[:])
	return m
}

func (m *myAnimeList) Info() Info {
	return Info{
		ID:   model.TrackerMyAnimeList,
		Name: "MyAnimeList",
		Statuses: []Status{{malReading, "Reading"}, {malCompleted, "Completed"}, {malOnHold, "On hold"},
			{malDropped, "Dropped"}, {malPlanned, "Plan to read"}, {malRereading, "Rereading"}},
		Reading: malReading, Completed: malCompleted, Rereading: malRereading, Planned: malPlanned,
		ReadingDates: true, Delete: true,
	}
}

func (m *myAnimeList) configured() bool { return m.c.ClientID != "" && m.c.RedirectURL != "" }

func (m *myAnimeList) oauthConfigured() bool { return m.configured() }

func (m *myAnimeList) oauthUsesPKCE() bool { return true }

func (m *myAnimeList) oauthAuthURL(state, verifier string) string {
	if !m.configured() {
		return ""
	}
	q := url.Values{
		"client_id":             {m.c.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {m.c.RedirectURL},
		"code_challenge":        {verifier},
		"code_challenge_method": {"plain"},
	}
	if state != "" {
		q.Set("state", state)
	}
	return m.c.OAuthURL + "/authorize?" + q.Encode()
}

// Legacy desktops cache the tracker URL and supply their own state. Derive
// a per-account challenge that stays stable for the lifetime of this process
// without keeping a map of everyone who listed trackers; legacyKey is random
// per process, so a cached legacy URL stops working after a restart or on
// another instance. Authorize uses a fresh verifier per request instead.
func (m *myAnimeList) legacyVerifier(uid model.UserID) string {
	mac := hmac.New(sha256.New, m.legacyKey[:])
	fmt.Fprintf(mac, "myanimelist/legacy/%d", uid)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *myAnimeList) AuthURL(uid model.UserID) string {
	return m.oauthAuthURL("", m.legacyVerifier(uid))
}

// do sends one API request. Without a login the client ID gives access to
// public data.
func (m *myAnimeList) do(ctx context.Context, method, path, token string, form url.Values, out any) error {
	var body []byte
	if form != nil {
		body = []byte(form.Encode())
	}
	var header http.Header
	if token == "" {
		header = http.Header{"X-Mal-Client-Id": {m.c.ClientID}}
	}
	return callWith(ctx, m.c.HTTP, "MyAnimeList", m.c.UA, method, m.c.APIURL+path, token,
		"application/x-www-form-urlencoded", header, body, out)
}

type malToken struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

func (m *myAnimeList) grant(ctx context.Context, form url.Values) (model.TrackerLogin, error) {
	form.Set("client_id", m.c.ClientID)
	var t malToken
	err := call(ctx, m.c.HTTP, "MyAnimeList", m.c.UA, http.MethodPost, m.c.OAuthURL+"/token", "",
		"application/x-www-form-urlencoded", []byte(form.Encode()), &t)
	if err == nil && t.AccessToken == "" {
		err = &Error{Tracker: "MyAnimeList", Msg: "no token in the reply"}
	}
	if err != nil {
		return model.TrackerLogin{}, err
	}
	l := model.TrackerLogin{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken}
	if t.ExpiresIn > 0 {
		l.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	}
	return l, nil
}

func (m *myAnimeList) oauthExchangeCode(ctx context.Context, code, verifier string) (model.TrackerLogin, error) {
	l, err := m.grant(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {m.c.RedirectURL}})
	if err != nil {
		return model.TrackerLogin{}, err
	}
	return l, m.whoami(ctx, &l)
}

func (m *myAnimeList) LoginCallback(ctx context.Context, uid model.UserID, callbackURL string) (model.TrackerLogin, error) {
	if !m.configured() {
		return model.TrackerLogin{}, ErrNotConfigured
	}
	u, err := url.Parse(callbackURL)
	if err != nil {
		return model.TrackerLogin{}, fmt.Errorf("%w: bad callback URL", model.ErrInvalid)
	}
	code := u.Query().Get("code")
	if code == "" {
		return model.TrackerLogin{}, fmt.Errorf("%w: the callback URL carries no code", model.ErrInvalid)
	}
	return m.oauthExchangeCode(ctx, code, m.legacyVerifier(uid))
}

// LoginToken takes an access token, which cannot be renewed.
func (m *myAnimeList) LoginToken(ctx context.Context, token string) (model.TrackerLogin, error) {
	l := model.TrackerLogin{AccessToken: token}
	return l, m.whoami(ctx, &l)
}

func (m *myAnimeList) whoami(ctx context.Context, l *model.TrackerLogin) error {
	var me struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := m.do(ctx, http.MethodGet, "/users/@me", l.AccessToken, nil, &me); err != nil {
		return err
	}
	if me.ID == 0 {
		return &Error{Tracker: "MyAnimeList", Msg: "no user behind the token"}
	}
	l.RemoteUser, l.Username = strconv.FormatInt(me.ID, 10), me.Name
	return nil
}

func (m *myAnimeList) Renew(ctx context.Context, l model.TrackerLogin) (model.TrackerLogin, bool, error) {
	if l.RefreshToken == "" || !m.configured() {
		return model.TrackerLogin{}, false, nil
	}
	fresh, err := m.grant(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {l.RefreshToken}})
	if rejected(err) {
		return model.TrackerLogin{}, false, nil // the refresh token is no good
	}
	return fresh, err == nil, err
}

func (m *myAnimeList) Scores(string) []string {
	out := make([]string, 11)
	for i := range out {
		out[i] = strconv.Itoa(i)
	}
	return out
}

func (m *myAnimeList) Score(_ string, display string) (float64, bool) {
	n, err := strconv.Atoi(display)
	if err != nil || n < 0 || n > 10 {
		return 0, false
	}
	return float64(n), true
}

func (m *myAnimeList) DisplayScore(_ string, score float64) string { return strconv.Itoa(int(score)) }

const malFields = "id,title,main_picture,synopsis,media_type,status,start_date,num_chapters,mean"

type malManga struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	MainPicture *struct {
		Large  string `json:"large"`
		Medium string `json:"medium"`
	} `json:"main_picture"`
	Synopsis     string        `json:"synopsis"`
	MediaType    string        `json:"media_type"`
	Status       string        `json:"status"`
	StartDate    string        `json:"start_date"`
	NumChapters  int           `json:"num_chapters"`
	Mean         *float64      `json:"mean"`
	MyListStatus *malListEntry `json:"my_list_status"`
}

type malListEntry struct {
	Status          string  `json:"status"`
	IsRereading     bool    `json:"is_rereading"`
	NumChaptersRead int     `json:"num_chapters_read"`
	Score           float64 `json:"score"`
	StartDate       string  `json:"start_date"`
	FinishDate      string  `json:"finish_date"`
}

// novel reports an entry that is no comic; MyAnimeList lists both as manga.
func (g malManga) novel() bool { return strings.Contains(g.MediaType, "novel") }

func (m *myAnimeList) mangaURL(id int64) string {
	return m.c.SiteURL + "/manga/" + strconv.FormatInt(id, 10)
}

func (m *myAnimeList) result(g malManga) SearchResult {
	r := SearchResult{
		RemoteID:         g.ID,
		Title:            g.Title,
		Summary:          cleanText(g.Synopsis, 4000),
		PublishingStatus: strings.ReplaceAll(g.Status, "_", " "),
		PublishingType:   strings.ReplaceAll(g.MediaType, "_", " "),
		StartDate:        g.StartDate,
		URL:              m.mangaURL(g.ID),
		TotalChapters:    g.NumChapters,
		Score:            -1,
	}
	if g.MainPicture != nil {
		if r.CoverURL = g.MainPicture.Large; r.CoverURL == "" {
			r.CoverURL = g.MainPicture.Medium
		}
	}
	if g.Mean != nil {
		r.Score = *g.Mean
	}
	return r
}

func (m *myAnimeList) Search(ctx context.Context, token, query string) ([]SearchResult, error) {
	if id, ok := strings.CutPrefix(query, "id:"); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err == nil {
			g, err := m.manga(ctx, token, n, malFields)
			if isNotFound(err) {
				return []SearchResult{}, nil
			}
			if err != nil {
				return nil, err
			}
			return []SearchResult{m.result(g)}, nil
		}
	}
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) < malMinQuery {
		return []SearchResult{}, nil
	}
	if r := []rune(query); len(r) > malMaxQuery {
		query = string(r[:malMaxQuery])
	}
	var v struct {
		Data []struct {
			Node malManga `json:"node"`
		} `json:"data"`
	}
	// Without nsfw, MyAnimeList leaves out entries it marks as such.
	err := m.do(ctx, http.MethodGet, "/manga?"+url.Values{"q": {query}, "limit": {"50"}, "nsfw": {"true"},
		"fields": {malFields}}.Encode(), token, nil, &v)
	if err != nil {
		return nil, err
	}
	out := []SearchResult{}
	for _, d := range v.Data {
		if !d.Node.novel() {
			out = append(out, m.result(d.Node))
		}
	}
	return out, nil
}

func (m *myAnimeList) manga(ctx context.Context, token string, id int64, fields string) (malManga, error) {
	var g malManga
	err := m.do(ctx, http.MethodGet, "/manga/"+strconv.FormatInt(id, 10)+"?"+url.Values{"fields": {fields}}.Encode(), token, nil, &g)
	if err == nil && g.ID != id {
		err = &Error{Tracker: "MyAnimeList", Msg: "unexpected reply"}
	}
	return g, err
}

func (m *myAnimeList) track(g malManga) model.Track {
	return model.Track{Tracker: model.TrackerMyAnimeList, RemoteID: g.ID, Title: g.Title,
		URL: m.mangaURL(g.ID), TotalChapters: g.NumChapters}
}

func (m *myAnimeList) Subject(ctx context.Context, token string, remoteID int64) (model.Track, error) {
	g, err := m.manga(ctx, token, remoteID, malFields)
	if err != nil {
		return model.Track{}, err
	}
	return m.track(g), nil
}

func (m *myAnimeList) Find(ctx context.Context, s Session, remoteID int64) (model.Track, bool, error) {
	g, err := m.manga(ctx, s.Token, remoteID, malFields+",my_list_status{start_date,finish_date}")
	if err != nil || g.MyListStatus == nil {
		return model.Track{}, false, err
	}
	t := m.track(g)
	return t, true, g.MyListStatus.into(&t)
}

// into takes the entry over t. Dates missing a month or day are unknown and
// leave t's.
func (e malListEntry) into(t *model.Track) error {
	status := 0
	for k, name := range malStatuses {
		if name == e.Status && k != malRereading {
			status = k
		}
	}
	if status == 0 {
		return &Error{Tracker: "MyAnimeList", Msg: "unexpected reply"}
	}
	if e.IsRereading {
		status = malRereading
	}
	t.Status, t.LastChapterRead, t.Score = status, float64(e.NumChaptersRead), e.Score
	if d, err := time.Parse(time.DateOnly, e.StartDate); err == nil {
		t.StartedAt = d
	}
	if d, err := time.Parse(time.DateOnly, e.FinishDate); err == nil {
		t.FinishedAt = d
	}
	return nil
}

// Add and Update are one request: it adds the entry if it is not listed.
func (m *myAnimeList) Add(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	return m.Update(ctx, s, t)
}

// Update takes the reply as the record. The API documents no way to clear a
// date, so an unset one is left out and one kept there comes back.
func (m *myAnimeList) Update(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	status, ok := malStatuses[t.Status]
	if !ok {
		return t, fmt.Errorf("%w: no MyAnimeList status %d", model.ErrInvalid, t.Status)
	}
	form := url.Values{
		"status":            {status},
		"is_rereading":      {strconv.FormatBool(t.Status == malRereading)},
		"score":             {strconv.Itoa(min(max(int(t.Score), 0), 10))},
		"num_chapters_read": {strconv.Itoa(int(t.LastChapterRead))},
	}
	if !t.StartedAt.IsZero() {
		form.Set("start_date", t.StartedAt.Format(time.DateOnly))
	}
	if !t.FinishedAt.IsZero() {
		form.Set("finish_date", t.FinishedAt.Format(time.DateOnly))
	}
	var saved malListEntry
	if err := m.do(ctx, http.MethodPut, m.entryPath(t.RemoteID), s.Token, form, &saved); err != nil {
		return t, err
	}
	return t, saved.into(&t)
}

// Delete counts an entry already gone as deleted.
func (m *myAnimeList) Delete(ctx context.Context, s Session, t model.Track) error {
	err := m.do(ctx, http.MethodDelete, m.entryPath(t.RemoteID), s.Token, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (m *myAnimeList) entryPath(id int64) string {
	return "/manga/" + strconv.FormatInt(id, 10) + "/my_list_status"
}
