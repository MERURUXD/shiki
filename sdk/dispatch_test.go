package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeSource struct{}

func (fakeSource) Info() SourceInfo {
	return SourceInfo{Key: "fake", Name: "Fake", Lang: "zh", Preferences: []Field{{Key: "mirror", Type: FieldSelect, Default: "a", Options: []Option{{Value: "a"}, {Value: "b"}}}}}
}

func (fakeSource) Popular(env *Env, page int) (MangaPage, error) {
	return MangaPage{Manga: []Manga{{URL: "/m/" + env.Pref("mirror"), Title: "T"}}, HasNext: page < 2}, nil
}
func (fakeSource) Latest(*Env, int) (MangaPage, error) { return MangaPage{}, ErrUnsupported }
func (fakeSource) Search(env *Env, q SearchQuery) (MangaPage, error) {
	if q.Query == "boom" {
		panic("boom")
	}
	return MangaPage{}, &StatusError{Status: 503, URL: "https://x.test"}
}
func (fakeSource) Details(*Env, string) (Manga, error)      { return Manga{}, errors.New("nope") }
func (fakeSource) Chapters(*Env, string) ([]Chapter, error) { return nil, nil }
func (fakeSource) Pages(*Env, string) ([]Page, error)       { return nil, nil }

func callJSON(t *testing.T, c call) map[string]any {
	t.Helper()
	in, _ := json.Marshal(c)
	out := dispatch(context.Background(), &Plugin{ID: "p", Version: "1.0.0", Sources: []Source{fakeSource{}}}, in, nil, nil)
	var r map[string]any
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("reply %s: %v", out, err)
	}
	return r
}

func errCode(r map[string]any) string {
	e, _ := r["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestDispatch(t *testing.T) {
	m := callJSON(t, call{Method: "manifest"})["result"].(map[string]any)
	if m["abi"].(float64) != ABIVersion || m["id"] != "p" || len(m["sources"].([]any)) != 1 {
		t.Fatalf("manifest = %v", m)
	}
	r := callJSON(t, call{Method: "popular", Source: "fake", Page: 1})["result"].(map[string]any)
	if got := r["manga"].([]any)[0].(map[string]any)["url"]; got != "/m/a" || r["hasNext"] != true {
		t.Fatalf("popular with default pref = %v", r)
	}
	r = callJSON(t, call{Method: "popular", Source: "fake", Page: 2, Prefs: map[string]string{"mirror": "b"}})["result"].(map[string]any)
	if got := r["manga"].([]any)[0].(map[string]any)["url"]; got != "/m/b" {
		t.Fatalf("popular with pref = %v", r)
	}
	if ch := callJSON(t, call{Method: "chapters", Source: "fake"})["result"]; ch == nil {
		t.Fatal("empty chapter list must encode as [], not be omitted")
	}
	for _, tc := range []struct {
		c    call
		code string
	}{
		{call{Method: "latest", Source: "fake"}, "unsupported"},
		{call{Method: "search", Source: "fake", Search: &SearchQuery{}}, "http"},
		{call{Method: "search", Source: "fake", Search: &SearchQuery{Query: "boom"}}, "panic"},
		{call{Method: "details", Source: "fake"}, "failed"},
		{call{Method: "popular", Source: "other"}, "failed"},
		{call{Method: "nope", Source: "fake"}, "unsupported"},
	} {
		if got := errCode(callJSON(t, tc.c)); got != tc.code {
			t.Errorf("%+v: code %q, want %q", tc.c, got, tc.code)
		}
	}
}

func TestDispatchBadInput(t *testing.T) {
	out := string(dispatch(context.Background(), nil, []byte(`{}`), nil, nil))
	if !strings.Contains(out, "no plugin registered") {
		t.Fatal(out)
	}
	out = string(dispatch(context.Background(), &Plugin{}, []byte(`{`), nil, nil))
	if !strings.Contains(out, "bad call") {
		t.Fatal(out)
	}
}
