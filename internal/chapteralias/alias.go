package chapteralias

import (
	"regexp"
	"strings"
)

// ComicUUIDPath is the layout used by old Copy20 backups. Only a path
// anchored to this exact manga and ending in a UUID is an alias.
const ComicUUIDPath = "comic-uuid-path"

var comic = regexp.MustCompile("^[a-zA-Z0-9_-]+$")
var uuid = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

func Canonical(rule, mangaURL, chapterURL string) string {
	if rule != ComicUUIDPath {
		return chapterURL
	}
	slug, ok := strings.CutPrefix(mangaURL, "/comic/")
	if !ok || !comic.MatchString(slug) {
		return chapterURL
	}
	if id, ok := strings.CutPrefix(chapterURL, mangaURL+"/chapter/"); ok && uuid.MatchString(id) {
		return slug + "/chapter/" + id
	}
	return chapterURL
}
