package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// BangumiConfig points the Bangumi client at its endpoints.
type BangumiConfig struct {
	// ClientID, Secret and RedirectURL of Shiki's app on Bangumi; without
	// them only pasted tokens log in. The redirect must be the one
	// registered with the app.
	ClientID    string
	Secret      string
	RedirectURL string
	APIURL      string
	OAuthURL    string // the site's OAuth base, without /authorize
	SiteURL     string // for entry links
	UA          string
	HTTP        *http.Client
}

// Bangumi's own endpoints.
func BangumiEndpoints() BangumiConfig {
	return BangumiConfig{
		APIURL:   "https://api.bgm.tv",
		OAuthURL: "https://bgm.tv/oauth",
		SiteURL:  "https://bangumi.tv",
	}
}

// Bangumi collection types, which Mihon uses as its statuses.
const (
	bgmPlanned   = 1
	bgmCompleted = 2
	bgmReading   = 3
	bgmOnHold    = 4
	bgmDropped   = 5
)

type bangumi struct{ c BangumiConfig }

func NewBangumi(c BangumiConfig) Tracker {
	if c.HTTP == nil {
		c.HTTP = HTTPClient()
	}
	return &bangumi{c}
}

func (b *bangumi) Info() Info {
	return Info{
		ID:   model.TrackerBangumi,
		Name: "Bangumi",
		Statuses: []Status{{bgmReading, "Reading"}, {bgmCompleted, "Completed"}, {bgmOnHold, "On hold"},
			{bgmDropped, "Dropped"}, {bgmPlanned, "Plan to read"}},
		Reading: bgmReading, Completed: bgmCompleted, Rereading: -1, Planned: bgmPlanned,
		Private: true,
	}
}

func (b *bangumi) configured() bool {
	return b.c.ClientID != "" && b.c.Secret != "" && b.c.RedirectURL != ""
}

func (b *bangumi) oauthConfigured() bool { return b.configured() }

func (b *bangumi) oauthUsesPKCE() bool { return false }

func (b *bangumi) oauthAuthURL(state, _ string) string {
	if !b.configured() {
		return ""
	}
	q := url.Values{
		"client_id":     {b.c.ClientID},
		"response_type": {"code"},
		"redirect_uri":  {b.c.RedirectURL},
	}
	if state != "" {
		q.Set("state", state)
	}
	return b.c.OAuthURL + "/authorize?" + q.Encode()
}

func (b *bangumi) AuthURL(_ model.UserID) string {
	return b.oauthAuthURL("", "")
}

func (b *bangumi) do(ctx context.Context, method, path, token string, body any, out any) error {
	var data []byte
	if body != nil {
		data = jsonBody(body)
	}
	return call(ctx, b.c.HTTP, "Bangumi", b.c.UA, method, b.c.APIURL+path, token, "application/json", data, out)
}

type bgmToken struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

// grant asks the OAuth endpoint for tokens. The code and refresh token are
// spent either way.
func (b *bangumi) grant(ctx context.Context, form url.Values) (bgmToken, error) {
	form.Set("client_id", b.c.ClientID)
	form.Set("client_secret", b.c.Secret)
	form.Set("redirect_uri", b.c.RedirectURL)
	var t bgmToken
	err := call(ctx, b.c.HTTP, "Bangumi", b.c.UA, http.MethodPost, b.c.OAuthURL+"/access_token", "",
		"application/x-www-form-urlencoded", []byte(form.Encode()), &t)
	if err == nil && t.AccessToken == "" {
		err = &Error{Tracker: "Bangumi", Msg: "no token in the reply"}
	}
	return t, err
}

func (b *bangumi) login(t bgmToken, now time.Time) model.TrackerLogin {
	l := model.TrackerLogin{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken}
	if t.ExpiresIn > 0 {
		l.ExpiresAt = now.Add(time.Duration(t.ExpiresIn) * time.Second)
	}
	return l
}

func (b *bangumi) oauthExchangeCode(ctx context.Context, code, _ string) (model.TrackerLogin, error) {
	t, err := b.grant(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}})
	if err != nil {
		return model.TrackerLogin{}, err
	}
	l := b.login(t, time.Now())
	return l, b.whoami(ctx, &l)
}

func (b *bangumi) LoginCallback(ctx context.Context, _ model.UserID, callbackURL string) (model.TrackerLogin, error) {
	if !b.configured() {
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
	return b.oauthExchangeCode(ctx, code, "")
}

// LoginToken takes a personal access token, which cannot be renewed.
func (b *bangumi) LoginToken(ctx context.Context, token string) (model.TrackerLogin, error) {
	l := model.TrackerLogin{AccessToken: token}
	return l, b.whoami(ctx, &l)
}

func (b *bangumi) whoami(ctx context.Context, l *model.TrackerLogin) error {
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Nickname string `json:"nickname"`
	}
	if err := b.do(ctx, http.MethodGet, "/v0/me", l.AccessToken, nil, &me); err != nil {
		return err
	}
	// Collections are addressed by username, which users may never set;
	// the id stands in then.
	l.RemoteUser = me.Username
	if l.RemoteUser == "" {
		l.RemoteUser = strconv.FormatInt(me.ID, 10)
	}
	l.Username = me.Nickname
	if l.Username == "" {
		l.Username = l.RemoteUser
	}
	return nil
}

func (b *bangumi) Renew(ctx context.Context, l model.TrackerLogin) (model.TrackerLogin, bool, error) {
	if l.RefreshToken == "" || !b.configured() {
		return model.TrackerLogin{}, false, nil
	}
	t, err := b.grant(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {l.RefreshToken}})
	if rejected(err) {
		return model.TrackerLogin{}, false, nil // the refresh token is no good
	}
	if err != nil {
		return model.TrackerLogin{}, false, err
	}
	return b.login(t, time.Now()), true, nil
}

// rejected tells a refused refresh token from a failure worth retrying,
// such as a 429: only invalid_grant, or a 401, says the token is no good.
func rejected(err error) bool {
	if errors.Is(err, ErrExpired) {
		return true
	}
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest {
		return false
	}
	var body struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(e.body, &body) == nil && body.Error == "invalid_grant"
}

func (b *bangumi) Scores(string) []string {
	out := make([]string, 11)
	for i := range out {
		out[i] = strconv.Itoa(i)
	}
	return out
}

func (b *bangumi) Score(_ string, display string) (float64, bool) {
	n, err := strconv.Atoi(display)
	if err != nil || n < 0 || n > 10 {
		return 0, false
	}
	return float64(n), true
}

func (b *bangumi) DisplayScore(_ string, score float64) string { return strconv.Itoa(int(score)) }

type bgmSubject struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	NameCN  string `json:"name_cn"`
	Summary string `json:"summary"`
	Date    string `json:"date"`
	Images  *struct {
		Common string `json:"common"`
	} `json:"images"`
	Eps    int `json:"eps"`
	Rating *struct {
		Score float64 `json:"score"`
	} `json:"rating"`
	Platform string `json:"platform"`
}

func (s bgmSubject) title() string {
	if strings.TrimSpace(s.NameCN) != "" {
		return s.NameCN
	}
	return s.Name
}

func (b *bangumi) subjectURL(id int64) string {
	return b.c.SiteURL + "/subject/" + strconv.FormatInt(id, 10)
}

func (b *bangumi) result(s bgmSubject) SearchResult {
	r := SearchResult{
		RemoteID:      s.ID,
		Title:         s.title(),
		Summary:       cleanText(s.Summary, 4000),
		StartDate:     s.Date,
		URL:           b.subjectURL(s.ID),
		TotalChapters: s.Eps,
		Score:         -1,
	}
	if strings.TrimSpace(s.NameCN) != "" {
		r.Summary = cleanText("作品原名："+s.Name+"\n"+s.Summary, 4000)
	}
	if s.Images != nil {
		r.CoverURL = s.Images.Common
	}
	if s.Rating != nil {
		r.Score = s.Rating.Score
	}
	return r
}

func (b *bangumi) Search(ctx context.Context, token, query string) ([]SearchResult, error) {
	if id, ok := strings.CutPrefix(query, "id:"); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err == nil {
			s, err := b.subject(ctx, token, n)
			if isNotFound(err) {
				return []SearchResult{}, nil
			}
			if err != nil {
				return nil, err
			}
			return []SearchResult{b.result(s)}, nil
		}
	}
	var v struct {
		Data []bgmSubject `json:"data"`
	}
	// Type 1 is books; manga are the books on the 漫画 platform.
	err := b.do(ctx, http.MethodPost, "/v0/search/subjects?limit=20", token,
		map[string]any{"keyword": query, "sort": "match", "filter": map[string]any{"type": []int{1}}}, &v)
	if err != nil {
		return nil, err
	}
	out := []SearchResult{}
	for _, s := range v.Data {
		if s.Platform == "" || s.Platform == "漫画" {
			out = append(out, b.result(s))
		}
	}
	return out, nil
}

func (b *bangumi) subject(ctx context.Context, token string, id int64) (bgmSubject, error) {
	var s bgmSubject
	err := b.do(ctx, http.MethodGet, "/v0/subjects/"+strconv.FormatInt(id, 10), token, nil, &s)
	return s, err
}

func (b *bangumi) Subject(ctx context.Context, token string, remoteID int64) (model.Track, error) {
	s, err := b.subject(ctx, token, remoteID)
	if err != nil {
		return model.Track{}, err
	}
	return model.Track{Tracker: model.TrackerBangumi, RemoteID: s.ID, Title: s.title(),
		URL: b.subjectURL(s.ID), TotalChapters: s.Eps}, nil
}

func (b *bangumi) Find(ctx context.Context, s Session, remoteID int64) (model.Track, bool, error) {
	var c struct {
		Rate     int        `json:"rate"`
		Type     int        `json:"type"`
		EpStatus int        `json:"ep_status"`
		Private  bool       `json:"private"`
		Subject  bgmSubject `json:"subject"`
	}
	err := b.do(ctx, http.MethodGet, "/v0/users/"+url.PathEscape(s.RemoteUser)+"/collections/"+strconv.FormatInt(remoteID, 10),
		s.Token, nil, &c)
	if isNotFound(err) {
		return model.Track{}, false, nil // not collected by the user
	}
	if err != nil {
		return model.Track{}, false, err
	}
	if c.Type < bgmPlanned || c.Type > bgmDropped {
		c.Type = bgmReading
	}
	return model.Track{
		Tracker:         model.TrackerBangumi,
		RemoteID:        remoteID,
		Title:           c.Subject.title(),
		URL:             b.subjectURL(remoteID),
		Status:          c.Type,
		LastChapterRead: float64(c.EpStatus),
		TotalChapters:   c.Subject.Eps,
		Score:           float64(c.Rate),
		Private:         c.Private,
	}, true, nil
}

func (b *bangumi) collection(t model.Track) (map[string]any, error) {
	if t.Status < bgmPlanned || t.Status > bgmDropped {
		return nil, fmt.Errorf("%w: no Bangumi status %d", model.ErrInvalid, t.Status)
	}
	return map[string]any{"type": t.Status, "rate": min(max(int(t.Score), 0), 10),
		"ep_status": int(t.LastChapterRead), "private": t.Private}, nil
}

func (b *bangumi) Add(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	body, err := b.collection(t)
	if err != nil {
		return t, err
	}
	return t, b.do(ctx, http.MethodPost, "/v0/users/-/collections/"+strconv.FormatInt(t.RemoteID, 10), s.Token, body, nil)
}

func (b *bangumi) Update(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	body, err := b.collection(t)
	if err != nil {
		return t, err
	}
	return t, b.do(ctx, http.MethodPatch, "/v0/users/-/collections/"+strconv.FormatInt(t.RemoteID, 10), s.Token, body, nil)
}

// Bangumi's API has no way to remove a collection.
func (b *bangumi) Delete(context.Context, Session, model.Track) error {
	return fmt.Errorf("%w: Bangumi entries cannot be deleted", model.ErrInvalid)
}
