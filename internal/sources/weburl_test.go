package sources

import "testing"

func TestWebURL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://fiction.test/comic/1": "https://fiction.test/comic/1",
		"http://fiction.test/a?b=1":    "http://fiction.test/a?b=1",
		"/comic/1":                     "",
		"javascript:alert(1)":          "",
		"file:///etc/passwd":           "",
		"https://user:pw@fiction.test": "",
		"https:///nohost":              "",
		"":                             "",
	} {
		if got := webURL(in); got != want {
			t.Errorf("webURL(%q) = %q, want %q", in, got, want)
		}
	}
}
