package trackingtest

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/tracking"
)

// MALManga is a manga on the fake MyAnimeList. Japanese is searched too.
type MALManga struct {
	Title, Japanese string
	Chapters        int
	MediaType       string
}

// MyAnimeList fakes MyAnimeList's API and OAuth endpoints for one user.
type MyAnimeList struct {
	srv *httptest.Server

	mu        sync.Mutex
	manga     map[int64]MALManga
	list      map[int64]url.Values // entry fields by manga id
	codes     map[string]string    // issued auth code -> code_challenge
	codeSeq   int
	tokenReqs int
	access    map[string]bool
	refresh   string
	issued    int
	queries   []string
}

const (
	malClient   = "mal-test-client"
	malRedirect = "http://127.0.0.1:4581/tracker/myanimelist"
)

func NewMyAnimeList(t testing.TB) *MyAnimeList {
	f := &MyAnimeList{
		manga: map[int64]MALManga{
			3001: {Title: "Kakuu no Tsuki", Japanese: "架空の月", Chapters: 20, MediaType: "manga"},
			3002: {Title: "Kakuu no Tsuki (Novel)", Japanese: "架空の月", MediaType: "light_novel"},
		},
		list: map[int64]url.Values{}, codes: map[string]string{}, access: map[string]bool{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// Config points a client at the fake, with an app registered.
func (f *MyAnimeList) Config() tracking.MyAnimeListConfig {
	return tracking.MyAnimeListConfig{ClientID: malClient, RedirectURL: malRedirect, APIURL: f.srv.URL,
		OAuthURL: f.srv.URL + "/oauth2", SiteURL: "https://myanimelist.example", UA: "shiki-test"}
}

// Authorize is the user agreeing on the login page at authURL. It returns
// where MyAnimeList sends them.
func (f *MyAnimeList) Authorize(t testing.TB, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if n := len(q.Get("code_challenge")); u.Path != "/oauth2/authorize" || q.Get("client_id") != malClient || q.Get("response_type") != "code" ||
		q.Get("redirect_uri") != malRedirect || q.Get("code_challenge_method") != "plain" || n < 43 || n > 128 {
		t.Fatalf("auth URL %q", authURL)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codeSeq++
	code := "mal-code-" + strconv.Itoa(f.codeSeq)
	f.codes[code] = q.Get("code_challenge")
	redir := malRedirect + "?code=" + code
	if st := q.Get("state"); st != "" {
		redir += "&state=" + url.QueryEscape(st)
	}
	return redir
}

// TokenRequests returns how many authorization_code token exchange requests
// reached the fake MyAnimeList /oauth2/token endpoint.
func (f *MyAnimeList) TokenRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenReqs
}

// Entry returns the fields of the user's entry for the manga.
func (f *MyAnimeList) Entry(id int64) (url.Values, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.list[id]
	return maps.Clone(e), ok
}

func (f *MyAnimeList) PutEntry(id int64, e url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list[id] = e
}

func (f *MyAnimeList) DeleteEntry(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.list, id)
}

// RevokeAccess drops every access token; RevokeRefresh the refresh token.
func (f *MyAnimeList) RevokeAccess() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.access = map[string]bool{}
}

func (f *MyAnimeList) RevokeRefresh() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh = ""
}

// Queries are the searches that reached the fake.
func (f *MyAnimeList) Queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries...)
}

func (f *MyAnimeList) node(id int64) map[string]any {
	m := f.manga[id]
	return map[string]any{"id": id, "title": m.Title, "synopsis": "A made-up manga.", "media_type": m.MediaType,
		"main_picture": map[string]any{"medium": "https://img.myanimelist.example/" + strconv.FormatInt(id, 10) + ".jpg"},
		"status":       "currently_publishing", "start_date": "2020-04", "num_chapters": m.Chapters, "mean": 7.7}
}

func entryJSON(e url.Values) map[string]any {
	n := func(k string) int { v, _ := strconv.Atoi(e.Get(k)); return v }
	out := map[string]any{"status": e.Get("status"), "is_rereading": e.Get("is_rereading") == "true",
		"score": n("score"), "num_chapters_read": n("num_chapters_read")}
	for _, k := range []string{"start_date", "finish_date"} {
		if e.Get(k) != "" {
			out[k] = e.Get(k)
		}
	}
	return out
}

func (f *MyAnimeList) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) { writeJSON(w, status, map[string]any{"error": code, "message": ""}) }
	if r.Method != http.MethodGet && r.ParseForm() != nil {
		fail(http.StatusBadRequest, "bad_request")
		return
	}
	if r.URL.Path == "/oauth2/token" {
		// The statuses and codes are the site's own answers.
		if r.PostForm.Get("client_id") != malClient {
			fail(http.StatusUnauthorized, "invalid_client")
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			f.tokenReqs++
			code := r.PostForm.Get("code")
			wantVerifier, ok := f.codes[code]
			if !ok || r.PostForm.Get("code_verifier") != wantVerifier ||
				r.PostForm.Get("redirect_uri") != malRedirect {
				fail(http.StatusBadRequest, "invalid_request")
				return
			}
			delete(f.codes, code)
		case "refresh_token":
			if f.refresh == "" || r.PostForm.Get("refresh_token") != f.refresh {
				fail(http.StatusUnauthorized, "invalid_request")
				return
			}
		}
		f.issued++
		access := "mal-access-" + strconv.Itoa(f.issued)
		f.access[access], f.refresh = true, "mal-refresh-"+strconv.Itoa(f.issued)
		writeJSON(w, http.StatusOK, map[string]any{"token_type": "Bearer", "expires_in": 2415600,
			"access_token": access, "refresh_token": f.refresh})
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	authed := f.access[token]
	switch {
	case token != "" && !authed:
		fail(http.StatusUnauthorized, "invalid_token")
		return
	case token == "" && r.Header.Get("X-MAL-CLIENT-ID") != malClient:
		fail(http.StatusForbidden, "forbidden")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	id := int64(0)
	if len(parts) > 1 {
		id, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	_, known := f.manga[id]
	switch {
	case r.URL.Path == "/users/@me" && authed:
		writeJSON(w, http.StatusOK, map[string]any{"id": 8001, "name": "fictional_reader"})
	case r.URL.Path == "/manga":
		q := r.URL.Query().Get("q")
		f.queries = append(f.queries, q)
		if n := utf8.RuneCountInString(q); n < 3 || n > 64 {
			fail(http.StatusBadRequest, "bad_request")
			return
		}
		data := []any{}
		for id, m := range f.manga {
			if strings.Contains(m.Title, q) || strings.Contains(m.Japanese, q) {
				data = append(data, map[string]any{"node": f.node(id)})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data, "paging": map[string]any{}})
	case !known:
		fail(http.StatusNotFound, "not_found")
	case len(parts) == 2 && r.Method == http.MethodGet:
		n := f.node(id)
		if e, ok := f.list[id]; ok && authed && strings.Contains(r.URL.Query().Get("fields"), "my_list_status") {
			n["my_list_status"] = entryJSON(e)
		}
		writeJSON(w, http.StatusOK, n)
	case !authed:
		fail(http.StatusUnauthorized, "invalid_token")
	case len(parts) == 3 && r.Method == http.MethodPut:
		e := f.list[id]
		if e == nil {
			e = url.Values{}
		}
		maps.Copy(e, r.PostForm) // fields left out stay
		f.list[id] = e
		writeJSON(w, http.StatusOK, entryJSON(e))
	case len(parts) == 3 && r.Method == http.MethodDelete:
		if _, ok := f.list[id]; !ok {
			fail(http.StatusNotFound, "not_found")
			return
		}
		delete(f.list, id)
		writeJSON(w, http.StatusOK, []any{})
	default:
		fail(http.StatusNotFound, "not_found")
	}
}
