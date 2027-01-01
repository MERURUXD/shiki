// Package trackingtest has local stand-ins for the trackers' APIs, so
// tests never reach the real sites. The data in them is made up.
package trackingtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/tracking"
)

// AniListMedia is a manga on the fake AniList.
type AniListMedia struct {
	Title    string
	Chapters int
}

// AniListEntry is a list entry on the fake AniList.
type AniListEntry struct {
	ID        int64
	MediaID   int64
	Status    string
	Score     int // 100-point
	Progress  int
	Private   bool
	Started   [3]int // year, month, day; zero if unset
	Completed [3]int
}

// AniList fakes AniList's GraphQL API for one user.
type AniList struct {
	srv *httptest.Server

	mu          sync.Mutex
	Token       string // the one valid token
	UserID      int64
	Name        string
	ScoreFormat string
	Media       map[int64]AniListMedia
	List        map[int64]*AniListEntry // by media id
	nextEntry   int64
	Ops         []string
	refuseSaves bool
}

func NewAniList(t testing.TB) *AniList {
	f := &AniList{
		Token: "al-token", UserID: 7001, Name: "Fictional Reader", ScoreFormat: "POINT_10",
		Media: map[int64]AniListMedia{
			1001: {Title: "Fictional Moon", Chapters: 20},
			1002: {Title: "Fictional Sun", Chapters: 0},
		},
		List: map[int64]*AniListEntry{}, nextEntry: 500,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// Config points a client at the fake.
func (f *AniList) Config() tracking.AniListConfig {
	return tracking.AniListConfig{ClientID: "test-client", APIURL: f.srv.URL + "/graphql",
		AuthURL: f.srv.URL + "/oauth/authorize", SiteURL: "https://anilist.example", UA: "shiki-test"}
}

func (f *AniList) Entry(media int64) (AniListEntry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.List[media]
	if !ok {
		return AniListEntry{}, false
	}
	return *e, true
}

func (f *AniList) PutEntry(e AniListEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e.ID == 0 {
		f.nextEntry++
		e.ID = f.nextEntry
	}
	f.List[e.MediaID] = &e
}

func (f *AniList) DeleteEntry(media int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.List, media)
}

func (f *AniList) SetToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Token = token
}

// RefuseSaves makes list changes fail the way GraphQL reports it: a 200
// whose errors say why, with null data.
func (f *AniList) RefuseSaves(refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseSaves = refuse
}

func (f *AniList) OpsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Ops...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *AniList) media(id int64) map[string]any {
	m := f.Media[id]
	return map[string]any{"id": id, "title": map[string]any{"userPreferred": m.Title},
		"coverImage": map[string]any{"large": "https://img.anilist.example/" + strconv.FormatInt(id, 10) + ".jpg"},
		"format":     "MANGA", "status": "RELEASING", "chapters": m.Chapters, "description": "A made-up manga.",
		"startDate": map[string]any{"year": 2020, "month": 4, "day": 1}, "averageScore": 77, "siteUrl": ""}
}

func date(d [3]int) map[string]any {
	if d[0] == 0 {
		return map[string]any{"year": nil, "month": nil, "day": nil}
	}
	return map[string]any{"year": d[0], "month": d[1], "day": d[2]}
}

func readDate(v any) [3]int {
	m, _ := v.(map[string]any)
	y, _ := m["year"].(float64)
	mo, _ := m["month"].(float64)
	d, _ := m["day"].(float64)
	return [3]int{int(y), int(mo), int(d)}
}

func num(v any) int64 { f, _ := v.(float64); return int64(f) }

func (f *AniList) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if r.Method != http.MethodPost || r.URL.Path != "/graphql" || json.NewDecoder(r.Body).Decode(&req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []any{map[string]any{"message": "bad request"}}})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q, v := req.Query, req.Variables
	authed := r.Header.Get("Authorization") == "Bearer "+f.Token
	if r.Header.Get("Authorization") != "" && !authed {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []any{map[string]any{"message": "Invalid token", "status": 400}}})
		return
	}
	needAuth := func() bool {
		if !authed {
			writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []any{map[string]any{"message": "Unauthorized.", "status": 401}}})
		}
		return authed
	}
	data := func(d map[string]any) { writeJSON(w, http.StatusOK, map[string]any{"data": d}) }
	if f.refuseSaves && authed && strings.HasPrefix(strings.TrimSpace(q), "mutation") {
		f.Ops = append(f.Ops, "refused")
		writeJSON(w, http.StatusOK, map[string]any{"data": nil,
			"errors": []any{map[string]any{"message": "validation", "status": 400}}})
		return
	}
	switch {
	case strings.Contains(q, "Viewer"):
		f.Ops = append(f.Ops, "viewer")
		if needAuth() {
			data(map[string]any{"Viewer": map[string]any{"id": f.UserID, "name": f.Name,
				"mediaListOptions": map[string]any{"scoreFormat": f.ScoreFormat}}})
		}
	case strings.Contains(q, "media(search:"):
		f.Ops = append(f.Ops, "search")
		var out []any
		for id, m := range f.Media {
			if strings.Contains(strings.ToLower(m.Title), strings.ToLower(v["query"].(string))) {
				out = append(out, f.media(id))
			}
		}
		data(map[string]any{"Page": map[string]any{"media": out}})
	case strings.Contains(q, "Media(id:"):
		f.Ops = append(f.Ops, "media")
		id := num(v["id"])
		if _, ok := f.Media[id]; !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"data": map[string]any{"Media": nil},
				"errors": []any{map[string]any{"message": "Not Found.", "status": 404}}})
			return
		}
		data(map[string]any{"Media": f.media(id)})
	case strings.Contains(q, "mediaList("):
		f.Ops = append(f.Ops, "find")
		if !needAuth() {
			return
		}
		out := []any{}
		if e, ok := f.List[num(v["manga_id"])]; ok && num(v["id"]) == f.UserID {
			out = append(out, map[string]any{"id": e.ID, "status": e.Status, "scoreRaw": e.Score, "progress": e.Progress,
				"private": e.Private, "startedAt": date(e.Started), "completedAt": date(e.Completed), "media": f.media(e.MediaID)})
		}
		data(map[string]any{"Page": map[string]any{"mediaList": out}})
	case strings.Contains(q, "SaveMediaListEntry(mediaId:"):
		f.Ops = append(f.Ops, "add")
		if !needAuth() {
			return
		}
		f.nextEntry++
		e := &AniListEntry{ID: f.nextEntry, MediaID: num(v["mangaId"]), Status: v["status"].(string),
			Progress: int(num(v["progress"])), Score: int(num(v["score"])), Private: v["private"] == true,
			Started: readDate(v["startedAt"]), Completed: readDate(v["completedAt"])}
		f.List[e.MediaID] = e
		data(map[string]any{"SaveMediaListEntry": map[string]any{"id": e.ID}})
	case strings.Contains(q, "SaveMediaListEntry(id:"):
		f.Ops = append(f.Ops, "update")
		if !needAuth() {
			return
		}
		for _, e := range f.List {
			if e.ID == num(v["listId"]) {
				e.Status, e.Progress, e.Score, e.Private = v["status"].(string), int(num(v["progress"])), int(num(v["score"])), v["private"] == true
				e.Started, e.Completed = readDate(v["startedAt"]), readDate(v["completedAt"])
				data(map[string]any{"SaveMediaListEntry": map[string]any{"id": e.ID}})
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"errors": []any{map[string]any{"message": "Not Found.", "status": 404}}})
	case strings.Contains(q, "DeleteMediaListEntry"):
		f.Ops = append(f.Ops, "delete")
		if !needAuth() {
			return
		}
		for k, e := range f.List {
			if e.ID == num(v["listId"]) {
				delete(f.List, k)
			}
		}
		data(map[string]any{"DeleteMediaListEntry": map[string]any{"deleted": true}})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []any{map[string]any{"message": "unknown query"}}})
	}
}

// BangumiSubject is a book on the fake Bangumi.
type BangumiSubject struct {
	Name, NameCN string
	Eps          int
	Platform     string
}

// BangumiCollection is a collection entry on the fake Bangumi.
type BangumiCollection struct {
	Type, Rate, EpStatus int
	Private              bool
}

// Bangumi fakes Bangumi's API and OAuth endpoints for one user.
type Bangumi struct {
	srv *httptest.Server

	mu          sync.Mutex
	ClientID    string
	Secret      string
	RedirectURL string
	Code        string // the one valid authorization code
	codes       map[string]bool
	codeSeq     int
	tokenReqs   int
	Access      map[string]bool
	Refresh     string // the one valid refresh token; each use rotates it
	ExpiresIn   int64
	Username    string
	Nickname    string
	UserID      int64
	Subjects    map[int64]BangumiSubject
	Collections map[int64]*BangumiCollection
	Refreshes   int
	issued      int
	failRefresh int    // the status the next refresh fails with, if any
	onRefresh   func() // runs while a refresh is under way
	UserAgents  map[string]bool
}

func NewBangumi(t testing.TB) *Bangumi {
	f := &Bangumi{
		ClientID: "bgm-test-client", Secret: "bgm-test-secret", RedirectURL: "http://127.0.0.1:4581/tracker/bangumi",
		Code: "bgm-code", codes: map[string]bool{}, Access: map[string]bool{}, ExpiresIn: 604800,
		Username: "fictional_reader", Nickname: "虚构读者", UserID: 9001,
		Subjects: map[int64]BangumiSubject{
			2001: {Name: "Kakuu no Tsuki", NameCN: "虚构之月", Eps: 30, Platform: "漫画"},
			2002: {Name: "Kakuu no Shousetsu", NameCN: "虚构小说", Platform: "小说"},
		},
		Collections: map[int64]*BangumiCollection{}, UserAgents: map[string]bool{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// Config points a client at the fake, with an app registered.
func (f *Bangumi) Config() tracking.BangumiConfig {
	return tracking.BangumiConfig{ClientID: f.ClientID, Secret: f.Secret, RedirectURL: f.RedirectURL,
		APIURL: f.srv.URL, OAuthURL: f.srv.URL + "/oauth", SiteURL: "https://bangumi.example", UA: "shiki-test"}
}

// Authorize is the user agreeing on the Bangumi login page at authURL. It
// returns the redirect URL with a fresh single-use code and echoes state.
func (f *Bangumi) Authorize(t testing.TB, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/oauth/authorize" || q.Get("client_id") != f.ClientID || q.Get("response_type") != "code" ||
		q.Get("redirect_uri") != f.RedirectURL {
		t.Fatalf("auth URL %q", authURL)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codeSeq++
	code := "bgm-code-" + strconv.Itoa(f.codeSeq)
	f.codes[code] = true
	redir := f.RedirectURL + "?code=" + code
	if st := q.Get("state"); st != "" {
		redir += "&state=" + url.QueryEscape(st)
	}
	return redir
}

// TokenRequests returns how many authorization_code exchange requests reached
// the fake Bangumi /oauth/access_token endpoint.
func (f *Bangumi) TokenRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenReqs
}

// SetCode makes code the one valid authorization code.
func (f *Bangumi) SetCode(code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Code = code
}

// AddToken makes token a valid access token, as a personal one would be.
func (f *Bangumi) AddToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Access[token] = true
}

// RevokeAll drops every access token.
func (f *Bangumi) RevokeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Access = map[string]bool{}
}

// RevokeRefresh makes the current refresh token no good.
func (f *Bangumi) RevokeRefresh() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Refresh = ""
}

func (f *Bangumi) Collection(id int64) (BangumiCollection, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.Collections[id]
	if !ok {
		return BangumiCollection{}, false
	}
	return *c, true
}

// FailNextRefresh makes the next refresh fail with status, as a busy
// server would, without spending the refresh token.
func (f *Bangumi) FailNextRefresh(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failRefresh = status
}

// DuringRefresh runs fn while each refresh is under way, before it is
// answered.
func (f *Bangumi) DuringRefresh(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onRefresh = fn
}

func (f *Bangumi) RefreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Refreshes
}

func (f *Bangumi) issue() map[string]any {
	f.issued++
	access, refresh := "bgm-access-"+strconv.Itoa(f.issued), "bgm-refresh-"+strconv.Itoa(f.issued)
	f.Access[access], f.Refresh = true, refresh
	return map[string]any{"access_token": access, "expires_in": f.ExpiresIn, "token_type": "Bearer",
		"refresh_token": refresh, "user_id": f.UserID}
}

func (f *Bangumi) subject(id int64) map[string]any {
	s := f.Subjects[id]
	return map[string]any{"id": id, "name": s.Name, "name_cn": s.NameCN, "summary": "A made-up book.",
		"date": "2021-05-06", "images": map[string]any{"common": "https://img.bangumi.example/" + strconv.FormatInt(id, 10) + ".jpg"},
		"eps": s.Eps, "rating": map[string]any{"score": 7.5}, "platform": s.Platform}
}

func (f *Bangumi) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth/access_token" && r.ParseForm() == nil && r.PostForm.Get("grant_type") == "refresh_token" {
		f.mu.Lock()
		hook := f.onRefresh
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.UserAgents[r.UserAgent()] = true
	fail := func(status int, msg string) { writeJSON(w, status, map[string]any{"title": msg}) }
	if r.URL.Path == "/oauth/access_token" {
		// OAuth errors as RFC 6749 words them.
		fail := func(status int, code string) { writeJSON(w, status, map[string]any{"error": code}) }
		if r.Method != http.MethodPost || r.ParseForm() != nil {
			fail(http.StatusBadRequest, "bad request")
			return
		}
		if r.PostForm.Get("client_id") != f.ClientID || r.PostForm.Get("client_secret") != f.Secret ||
			r.PostForm.Get("redirect_uri") != f.RedirectURL {
			fail(http.StatusBadRequest, "invalid_client")
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			f.tokenReqs++
			code := r.PostForm.Get("code")
			switch {
			case code != "" && f.codes[code]:
				delete(f.codes, code)
			case f.Code != "" && code == f.Code:
				f.Code = "" // codes are single-use
			default:
				fail(http.StatusBadRequest, "invalid_grant")
				return
			}
		case "refresh_token":
			if f.failRefresh != 0 {
				fail(f.failRefresh, "slow_down")
				f.failRefresh = 0
				return
			}
			if f.Refresh == "" || r.PostForm.Get("refresh_token") != f.Refresh {
				fail(http.StatusBadRequest, "invalid_grant")
				return
			}
			f.Refreshes++
		default:
			fail(http.StatusBadRequest, "unsupported_grant_type")
			return
		}
		writeJSON(w, http.StatusOK, f.issue())
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	authed := f.Access[token]
	if token != "" && !authed {
		fail(http.StatusUnauthorized, "Unauthorized")
		return
	}
	needAuth := func() bool {
		if !authed {
			fail(http.StatusUnauthorized, "Unauthorized")
		}
		return authed
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/v0/me" && r.Method == http.MethodGet:
		if needAuth() {
			writeJSON(w, http.StatusOK, map[string]any{"id": f.UserID, "username": f.Username, "nickname": f.Nickname})
		}
	case r.URL.Path == "/v0/search/subjects" && r.Method == http.MethodPost:
		var body struct {
			Keyword string `json:"keyword"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := []any{}
		for id, s := range f.Subjects {
			if strings.Contains(s.NameCN, body.Keyword) || strings.Contains(s.Name, body.Keyword) {
				out = append(out, f.subject(id))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"total": len(out), "limit": 20, "offset": 0, "data": out})
	case len(parts) == 3 && parts[1] == "subjects" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(parts[2], 10, 64)
		if _, ok := f.Subjects[id]; !ok {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		writeJSON(w, http.StatusOK, f.subject(id))
	case len(parts) == 5 && parts[1] == "users" && parts[3] == "collections":
		id, _ := strconv.ParseInt(parts[4], 10, 64)
		switch r.Method {
		case http.MethodGet:
			c, ok := f.Collections[id]
			if parts[2] != f.Username || !ok {
				fail(http.StatusNotFound, "Not Found")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"rate": c.Rate, "type": c.Type, "ep_status": c.EpStatus,
				"private": c.Private, "subject": f.subject(id)})
		case http.MethodPost, http.MethodPatch:
			if !needAuth() || parts[2] != "-" {
				return
			}
			var c BangumiCollection
			var body struct {
				Type     int  `json:"type"`
				Rate     int  `json:"rate"`
				EpStatus int  `json:"ep_status"`
				Private  bool `json:"private"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				fail(http.StatusBadRequest, "bad body")
				return
			}
			if _, ok := f.Collections[id]; r.Method == http.MethodPatch && !ok {
				fail(http.StatusNotFound, "Not Found")
				return
			}
			c = BangumiCollection{Type: body.Type, Rate: body.Rate, EpStatus: body.EpStatus, Private: body.Private}
			f.Collections[id] = &c
			w.WriteHeader(http.StatusNoContent)
		default:
			fail(http.StatusMethodNotAllowed, "method")
		}
	default:
		fail(http.StatusNotFound, "Not Found")
	}
}
