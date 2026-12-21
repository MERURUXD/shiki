package httpapi

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
)

func optTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// ids converts typed ids to wire ids; never nil, so JSON shows [].
func ids[T ~int64](in []T) []int64 {
	out := make([]int64, len(in))
	for i, v := range in {
		out[i] = int64(v)
	}
	return out
}

func typed[T ~int64](in []int64) []T {
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = T(v)
	}
	return out
}

func toAPIManga(m model.Manga) api.Manga {
	genres := m.Genres
	if genres == nil {
		genres = []string{}
	}
	return api.Manga{
		ID: int64(m.ID), SourceID: int64(m.SourceID), URL: m.URL, Title: m.Title,
		Author: m.Author, Artist: m.Artist, Description: m.Description, Genres: genres,
		Status: int(m.Status), ThumbnailURL: m.ThumbnailURL, WebURL: m.WebURL, Cover: coverPath(m), Initialized: m.Initialized,
	}
}

// coverPath versions the cover path by the source's cover URL, so clients
// may cache it for long and still see a new cover.
func coverPath(m model.Manga) string {
	if m.ThumbnailURL == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(m.ThumbnailURL))
	return fmt.Sprintf("/api/v1/manga/%d/cover?v=%x", m.ID, sum[:6])
}

func pagePath(chapter model.ChapterID, index int) string {
	return fmt.Sprintf("/api/v1/chapters/%d/pages/%d", chapter, index)
}

func toAPISource(s model.Source) api.Source {
	out := api.Source{ID: int64(s.ID), Key: s.Key, Kind: string(s.Kind), Name: s.Name, Lang: s.Lang,
		ContentRating: s.ContentRating, NSFW: s.NSFW, Plugin: s.PluginID, Available: s.PluginID != ""}
	if s.IconVersion != "" {
		out.IconURL = pluginIconURL(s.PluginID, s.IconVersion)
	}
	return out
}

func toAPIChapter(c model.Chapter, st model.ChapterState) api.Chapter {
	return api.Chapter{
		ID: int64(c.ID), MangaID: int64(c.MangaID), URL: c.URL, Name: c.Name, Scanlator: c.Scanlator,
		Number: c.Number, SourceOrder: c.SourceOrder, UploadedAt: optTime(c.UploadedAt),
		FetchedAt: c.FetchedAt.UTC(), Missing: !c.MissingSince.IsZero(), PageCount: c.PageCount, Downloaded: c.Downloaded,
		State: api.ChapterState{Read: st.Read, Bookmarked: st.Bookmarked, LastPage: st.LastPage, LastReadAt: optTime(st.LastReadAt)},
	}
}

func toAPICategory(c model.Category) api.Category {
	return api.Category{ID: int64(c.ID), Name: c.Name, Sort: c.Sort, Flags: c.Flags, Preset: c.Preset, Icon: c.Icon,
		ShowInBar: c.ShowInBar, AllowOutsideLibrary: c.AllowOutsideLibrary, Revision: c.Revision,
		ShelfPolicy: shelfPolicyMap(c.ShelfPolicy, c.AllowOutsideLibrary), IncludeInUpdate: string(c.InUpdate), IncludeInDownload: string(c.InDownload)}
}

func shelfPolicyMap(raw string, allowOutside bool) map[string]bool {
	out := map[string]bool{"quickButton": false, "pinFirst": false}
	if json.Unmarshal([]byte(raw), &out) != nil || out == nil {
		out = map[string]bool{"quickButton": false, "pinFirst": false}
	}
	// The column is the only stored copy; report it in the policy too.
	out["allowOutsideLibrary"] = allowOutside
	return out
}

func toAPICategories(cs []model.Category) []api.Category {
	out := make([]api.Category, len(cs))
	for i, c := range cs {
		out[i] = toAPICategory(c)
	}
	return out
}

func toAPIMetaKey(k model.MetaKey) api.MetaKey {
	return api.MetaKey{Scope: string(k.Scope), Target: k.TargetID, Key: k.Key}
}

func fromAPIMetaKey(k api.MetaKey) model.MetaKey {
	return model.MetaKey{Scope: model.MetaScope(k.Scope), TargetID: k.Target, Key: k.Key}
}

func sortMeta(es []api.MetaEntry) {
	slices.SortFunc(es, func(a, b api.MetaEntry) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Key, b.Key))
	})
}
