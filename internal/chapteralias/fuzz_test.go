package chapteralias

import (
	"strings"
	"testing"
)

func FuzzCanonical(f *testing.F) {
	f.Add(ComicUUIDPath, "/comic/fiction", "/comic/fiction/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00")
	f.Add(ComicUUIDPath, "/comic/fiction", "/comic/other/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00")
	f.Add(ComicUUIDPath, "/comic/a/b", "/comic/a/b/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00")
	f.Add("", "/comic/fiction", "/comic/fiction/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00")
	f.Fuzz(func(t *testing.T, rule, mangaURL, chapterURL string) {
		got := Canonical(rule, mangaURL, chapterURL)
		if got != chapterURL {
			// Only an old Copy20 chapter path of this manga is rewritten,
			// to the slug and the chapter's UUID.
			slug := strings.TrimPrefix(mangaURL, "/comic/")
			id, ok := strings.CutPrefix(got, slug+"/chapter/")
			if rule != ComicUUIDPath || !ok || !uuid.MatchString(id) || chapterURL != mangaURL+"/chapter/"+id {
				t.Fatalf("Canonical(%q, %q, %q) = %q", rule, mangaURL, chapterURL, got)
			}
		}
		if again := Canonical(rule, mangaURL, got); again != got {
			t.Fatalf("Canonical is not idempotent: %q then %q", got, again)
		}
	})
}
