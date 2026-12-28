// Command fiction is the plugin Shiki's tests load. It talks to a fictional
// site that tests fake with httptest; link-time variables vary its identity
// and URL forms so one source file covers installs, updates and remaps.
package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/sdk"
)

var (
	pluginID      = "fiction"
	version       = "1.0.0"
	sourceKey     = "fiction"
	lang          = "zh"
	contentRating = ""
	warning       = ""
	mihonIDs      = ""
	mangaPrefix   = "/m/"
	chapterPrefix = "/c/"
	api           = "https://api.fiction.test"
	hosts         = "api.fiction.test"
	imageReferer  = "https://fiction.test/"
	// loginKeeps is the preference Login stores the token as; empty keeps
	// nothing. Tests point it elsewhere to check what Shiki accepts.
	loginKeeps = "token"
	// loginBlank, when set, has Login keep an empty token.
	loginBlank = ""
	// initSleep, a duration, makes every instance that long to start.
	initSleep = ""
	// prefs, when non-empty, filters Preferences to the listed comma-separated
	// keys ("none" declares no preferences).
	prefs = ""
)

func init() {
	if d, err := time.ParseDuration(initSleep); err == nil {
		time.Sleep(d)
	}
	sdk.Register(sdk.Plugin{ID: pluginID, Version: version, Sources: []sdk.Source{source{}}, Icon: []byte("\x89PNG\r\n\x1a\nfiction-icon")})
}

func main() {}

type source struct{}

func (source) Info() sdk.SourceInfo {
	var ids []int64
	for s := range strings.SplitSeq(mihonIDs, ",") {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	var hostList []string
	for h := range strings.SplitSeq(hosts, ",") {
		if h != "" {
			hostList = append(hostList, h)
		}
	}
	allPrefs := []sdk.Field{
		{Key: "mirror", Type: sdk.FieldSelect, Name: "线路", Options: []sdk.Option{{Value: "a", Name: "A"}, {Value: "b", Name: "B"}}},
		{Key: "token", Type: sdk.FieldSecret, Name: "令牌"},
		{Key: "langs", Type: sdk.FieldMulti, Name: "语言", Options: []sdk.Option{{Value: "zh", Name: "中文"}, {Value: "en", Name: "英文"}},
			Default: sdk.FormatMulti("zh")},
	}
	var declaredPrefs []sdk.Field
	switch prefs {
	case "":
		declaredPrefs = allPrefs
	case "none":
	default:
		want := map[string]bool{}
		for k := range strings.SplitSeq(prefs, ",") {
			want[k] = true
		}
		for _, f := range allPrefs {
			if want[f.Key] {
				declaredPrefs = append(declaredPrefs, f)
			}
		}
	}
	var login []sdk.Field
	for _, f := range declaredPrefs {
		if f.Type == sdk.FieldSecret {
			login = []sdk.Field{{Key: "user", Type: sdk.FieldText, Name: "用户名", Default: "alice"}, {Key: "password", Type: sdk.FieldSecret, Name: "密码"}}
			break
		}
	}
	return sdk.SourceInfo{
		ContentRating: contentRating, NSFW: warning == "true",
		Key: sourceKey, Name: "虚构漫画", Lang: lang, MihonIDs: ids, Hosts: hostList, RateLimit: 50,
		ImageHeaders: map[string]string{"X-Fiction": "1", "Referer": imageReferer},
		Filters: []sdk.Field{
			{Key: "sort", Type: sdk.FieldSelect, Name: "排序", Options: []sdk.Option{{Value: "hot", Name: "热度"}, {Value: "new", Name: "更新"}}},
			{Key: "done", Type: sdk.FieldTriState, Name: "已完结"},
			{Key: "order", Type: sdk.FieldSort, Name: "顺序", Options: []sdk.Option{{Value: "num", Name: "编号"}}},
			{Type: sdk.FieldGroup, Name: "更多", Fields: []sdk.Field{
				{Type: sdk.FieldHeader, Name: "题材"},
				{Key: "tags", Type: sdk.FieldMulti, Name: "标签", Options: []sdk.Option{{Value: "a", Name: "甲"}, {Value: "b", Name: "乙"}}},
			}},
		},
		Preferences: declaredPrefs,
		Login:       login,
	}
}

// Login posts the user name and the password's MD5, the way some sites
// want it, and keeps the token the site answers with.
func (s source) Login(env *sdk.Env, form map[string]string) (map[string]string, error) {
	sum := md5.Sum([]byte(form["password"]))
	body := url.Values{"user": {form["user"]}, "passwd": {hex.EncodeToString(sum[:])}}.Encode()
	resp, err := env.Fetch(&sdk.Request{Method: "POST", URL: api + "/login",
		Header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, Body: []byte(body)})
	if err != nil {
		return nil, err
	}
	var r struct {
		Token string `json:"token"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(resp.Body, &r); err != nil {
		return nil, err
	}
	if r.Token == "" {
		return nil, fmt.Errorf("login refused: %s", r.Error)
	}
	if loginKeeps == "" {
		return nil, nil
	}
	if loginBlank != "" {
		return map[string]string{loginKeeps: ""}, nil
	}
	return map[string]string{loginKeeps: r.Token}, nil
}

type item struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Cover  string   `json:"cover"`
	Author string   `json:"author"`
	Desc   string   `json:"desc"`
	Genres []string `json:"genres"`
	Status int      `json:"status"`
	Web    string   `json:"web"`
}

type list struct {
	Items []item `json:"items"`
	More  bool   `json:"more"`
}

func (s source) header(env *sdk.Env) map[string]string {
	h := map[string]string{"Mirror": env.Pref("mirror")}
	if t := env.Pref("token"); t != "" {
		h["Authorization"] = "Bearer " + t
	}
	return h
}

func (s source) list(env *sdk.Env, u string) (sdk.MangaPage, error) {
	var l list
	if err := env.GetJSON(u, s.header(env), &l); err != nil {
		return sdk.MangaPage{}, err
	}
	out := sdk.MangaPage{HasNext: l.More}
	for _, it := range l.Items {
		out.Manga = append(out.Manga, sdk.Manga{URL: mangaPrefix + it.ID, Title: it.Title, ThumbnailURL: it.Cover})
	}
	return out, nil
}

func (s source) Popular(env *sdk.Env, page int) (sdk.MangaPage, error) {
	return s.list(env, fmt.Sprintf("%s/list?page=%d", api, page))
}

func (source) Latest(*sdk.Env, int) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, sdk.ErrUnsupported
}

var (
	sink       int
	poisoned   bool
	stateCalls int
	testMu     sync.Mutex
)

func (s source) Search(env *sdk.Env, q sdk.SearchQuery) (sdk.MangaPage, error) {
	cmd, arg, _ := strings.Cut(q.Query, ":")
	switch cmd {
	case "spin":
		for {
			sink++
		}
	case "sleep":
		time.Sleep(time.Hour)
	case "panic":
		panic("fiction panics")
	case "panic-state":
		poisoned = true
		panic("fiction panicked after mutating state")
	case "state":
		stateCalls++
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/state", Title: fmt.Sprintf("poisoned=%v calls=%d", poisoned, stateCalls)}}}, nil
	case "panic-lock":
		testMu.Lock()
		panic("fiction panicked while holding mutex")
	case "lock":
		testMu.Lock()
		testMu.Unlock()
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/lock", Title: "unlocked"}}}, nil
	case "fail":
		return sdk.MangaPage{}, errors.New("fictional business error")
	case "exit":
		fmt.Fprint(os.Stderr, arg)
		os.Exit(3)
	case "fetch":
		resp, err := env.Do(&sdk.Request{URL: arg})
		if err != nil {
			return sdk.MangaPage{}, err
		}
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/fetched", Title: strconv.Itoa(resp.Status)}}}, nil
	case "log":
		env.Logf("%s", arg)
		return sdk.MangaPage{}, nil
	case "pref":
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/pref", Title: "=" + env.Pref(arg)}}}, nil
	case "bad":
		return sdk.MangaPage{Manga: []sdk.Manga{{Title: "no url"}}}, nil
	case "rawhttp": // rawhttp:<pointer>:<length>
		ps, ns, _ := strings.Cut(arg, ":")
		p, _ := strconv.ParseUint(ps, 10, 32)
		n, _ := strconv.ParseUint(ns, 10, 32)
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/raw", Title: "=" + rawRequest(uint32(p), uint32(n))}}}, nil
	case "filters": // what the structured filters and preferences read as
		order, sorted := sdk.ParseSort(q.Filter("order"))
		title := fmt.Sprintf("done=%s order=%v/%v tags=%q langs=%q", sdk.ParseTriState(q.Filter("done")), order, sorted,
			sdk.ParseMulti(q.Filter("tags")), env.PrefMulti("langs"))
		return sdk.MangaPage{Manga: []sdk.Manga{{URL: "/filters", Title: title}}}, nil
	}
	v := url.Values{"q": {q.Query}, "page": {strconv.Itoa(q.Page)}, "sort": {q.Filters["sort"]}}
	return s.list(env, api+"/search?"+v.Encode())
}

func (s source) id(u, prefix string) (string, error) {
	id, ok := strings.CutPrefix(u, prefix)
	if !ok {
		return "", errors.New("unexpected URL " + u)
	}
	return id, nil
}

func (s source) Details(env *sdk.Env, mangaURL string) (sdk.Manga, error) {
	id, err := s.id(mangaURL, mangaPrefix)
	if err != nil {
		return sdk.Manga{}, err
	}
	var it item
	if err := env.GetJSON(api+"/manga/"+id, s.header(env), &it); err != nil {
		return sdk.Manga{}, err
	}
	return sdk.Manga{URL: mangaURL, Title: it.Title, Author: it.Author, Description: it.Desc, Genres: it.Genres,
		Status: sdk.Status(it.Status), ThumbnailURL: it.Cover, WebURL: it.Web}, nil
}

func (s source) Chapters(env *sdk.Env, mangaURL string) ([]sdk.Chapter, error) {
	id, err := s.id(mangaURL, mangaPrefix)
	if err != nil {
		return nil, err
	}
	var r struct {
		Chapters []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Group string `json:"group"`
			Time  int64  `json:"time"`
		} `json:"chapters"`
	}
	if err := env.GetJSON(api+"/manga/"+id+"/chapters", s.header(env), &r); err != nil {
		return nil, err
	}
	var out []sdk.Chapter
	for _, c := range r.Chapters {
		out = append(out, sdk.Chapter{URL: chapterPrefix + c.ID, Name: c.Name, Scanlator: c.Group, UploadedAt: time.Unix(c.Time, 0)})
	}
	return out, nil
}

func (s source) Pages(env *sdk.Env, chapterURL string) ([]sdk.Page, error) {
	id, err := s.id(chapterURL, chapterPrefix)
	if err != nil {
		return nil, err
	}
	var r struct {
		Images   []string `json:"images"`
		Comments []string `json:"comments"`
	}
	if err := env.GetJSON(api+"/chapter/"+id, s.header(env), &r); err != nil {
		return nil, err
	}
	var out []sdk.Page
	for _, u := range r.Images {
		out = append(out, sdk.Page{URL: u, Headers: map[string]string{"Referer": api + "/"}})
	}
	if len(r.Comments) > 0 {
		out = append(out, sdk.Page{Text: &sdk.TextPage{Title: "章末吐槽：", Lines: r.Comments}})
	}
	return out, nil
}
