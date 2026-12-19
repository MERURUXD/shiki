package settings

import (
	"context"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/workch"
)

// NewChapterDownloads picks which new chapters of a manga (res.New, found
// by a refresh) download for the user, as Suwayomi does. v is the manga as
// the user sees it, after the refresh.
//
// Chapters with the same number (one per scanlator) count once against
// the limit and download together. Chapters without a number are never
// re-uploads and each counts on its own, since nothing ties them to
// another chapter.
func (u User) NewChapterDownloads(cats []model.Category, v store.MangaView, res store.SyncResult) []model.ChapterID {
	if !u.AutoDownload || !v.InLibrary || len(res.New) == 0 ||
		!u.downloadScope(cats, store.DownloadWork{Categories: v.Categories}, false) {
		return nil
	}
	w := store.DownloadWork{Numbers: map[model.ChapterID]float64{}, Read: map[model.ChapterID]bool{}}
	for _, c := range v.Chapters {
		if c.MissingSince.IsZero() {
			w.Numbers[c.ID] = c.Number
			w.Read[c.ID] = v.States[c.ID].Read
		}
	}
	return u.singleSourceDownloads(w, res)
}

// Preserve the existing per-number limit and all scanlator variants for
// a standalone manga. Grouped editions need the unified sequence instead.
func (u User) singleSourceDownloads(w store.DownloadWork, res store.SyncResult) []model.ChapterID {
	fresh := map[model.ChapterID]bool{}
	for _, id := range res.New {
		fresh[id] = true
	}
	for id, read := range w.Read {
		if u.AutoDownloadSkipUnread && !fresh[id] && !read {
			return nil
		}
	}
	var out []model.ChapterID
	picked := map[float64]bool{}
	count := 0
	for _, id := range res.New {
		number, ok := w.Numbers[id]
		if !ok || number >= 0 && u.AutoDownloadIgnoreReuploads && number < res.LatestBefore {
			continue
		}
		if number < 0 || !picked[number] {
			if u.AutoDownloadLimit > 0 && count >= u.AutoDownloadLimit {
				continue
			}
			count++
			picked[number] = true
		}
		out = append(out, id)
	}
	return out
}

func (s *Service) NewChapterDownloads(ctx context.Context, manga model.MangaID, res store.SyncResult) ([]model.ChapterID, error) {
	choices, err := s.PlanNewDownloads(ctx, manga, res)
	var ids []model.ChapterID
	for _, c := range choices {
		ids = append(ids, c.Chapter)
	}
	return ids, err
}

func (u User) downloadScope(cats []model.Category, w store.DownloadWork, ahead bool) bool {
	restricted := u.AutoDownloadFavorites || u.AutoDownloadShelfID != 0 || u.DownloadDefaultCategory == model.InclusionInclude
	matched := u.AutoDownloadFavorites && w.Favorite || w.ShelfMatch
	if len(w.Categories) == 0 {
		if u.DownloadDefaultCategory == model.InclusionExclude {
			return false
		}
		matched = matched || u.DownloadDefaultCategory == model.InclusionInclude
	}
	for _, c := range cats {
		restricted = restricted || c.InDownload == model.InclusionInclude
		if !slices.Contains(w.Categories, c.ID) {
			continue
		}
		if c.InDownload == model.InclusionExclude {
			return false
		}
		matched = matched || c.InDownload == model.InclusionInclude
	}
	return ahead || !restricted || matched
}

func (s *Service) PlanNewDownloads(ctx context.Context, manga model.MangaID, res store.SyncResult) ([]store.DownloadChoice, error) {
	if len(res.New) == 0 {
		return nil, nil
	}
	users, err := s.db.DownloadFollowers(ctx, manga)
	if err != nil {
		return nil, err
	}
	seen := map[model.ChapterID]int{}
	var out []store.DownloadChoice
	for _, uid := range users {
		u, err := s.User(ctx, uid)
		if err != nil {
			return nil, err
		}
		if !u.AutoDownload {
			continue
		}
		w, err := s.db.DownloadWork(ctx, uid, manga, u.AutoDownloadShelfID)
		if err != nil {
			return nil, err
		}
		cats, err := s.db.Categories(ctx, uid)
		if err != nil {
			return nil, err
		}
		if !w.InLibrary || !u.downloadScope(cats, w, false) {
			continue
		}
		for _, c := range u.pickDownloads(w, res) {
			// A follower without a grouping may have picked the same chapter first.
			versions := append([]model.ChapterID{c.Chapter}, c.Alternatives...)
			index := len(out)
			for _, id := range versions {
				if i, ok := seen[id]; ok {
					index = i
					break
				}
			}
			if index == len(out) {
				out = append(out, store.DownloadChoice{Chapter: c.Chapter})
			}
			choice := &out[index]
			for _, id := range versions {
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = index
				if id != choice.Chapter {
					choice.Alternatives = append(choice.Alternatives, id)
				}
			}
		}
	}
	return out, nil
}

func conflict(e workch.Entry) bool { return e.Match == workch.Ambiguous || e.Conflict != 0 }

func downloadChoice(e workch.Entry, id model.ChapterID) store.DownloadChoice {
	c := store.DownloadChoice{Chapter: id}
	for _, ref := range e.Versions {
		if other := model.ChapterID(ref.Chapter); other != id {
			c.Alternatives = append(c.Alternatives, other)
		}
	}
	return c
}

func (u User) pickDownloads(w store.DownloadWork, res store.SyncResult) []store.DownloadChoice {
	if w.Standalone {
		var out []store.DownloadChoice
		for _, id := range u.singleSourceDownloads(w, res) {
			out = append(out, store.DownloadChoice{Chapter: id})
		}
		return out
	}
	if len(w.Unified.Sequences) != 1 {
		return nil
	}
	seq := w.Unified.Sequences[0]
	fresh := make(map[model.ChapterID]bool, len(res.New))
	for _, id := range res.New {
		fresh[id] = true
	}
	candidates := map[model.ChapterID]int{}
	for i, e := range seq.Entries {
		var read, newRow bool
		for _, ref := range e.Versions {
			id := model.ChapterID(ref.Chapter)
			read = read || w.Read[id]
			if fresh[id] {
				newRow = true
				candidates[id] = i
			}
		}
		if u.AutoDownloadSkipUnread && !read && !newRow {
			return nil
		}
	}
	var out []store.DownloadChoice
	picked := map[int]bool{}
	numbers := map[float64]bool{}
	count := 0
	for _, id := range res.New {
		i, ok := candidates[id]
		if !ok || picked[i] {
			continue
		}
		e := seq.Entries[i]
		n := w.Numbers[id]
		if conflict(e) || u.AutoDownloadIgnoreReuploads && n >= 0 && n < res.LatestBefore {
			continue
		}
		// Raw numbers can use different offsets across sources.
		if len(seq.Members) > 1 || n < 0 || !numbers[n] {
			if u.AutoDownloadLimit > 0 && count >= u.AutoDownloadLimit {
				continue
			}
			numbers[n] = true
			count++
		}
		picked[i] = true
		best := e.Versions[0]
		for _, v := range e.Versions {
			if model.MangaID(v.Manga) == w.Reading {
				best = v
				break
			}
		}
		out = append(out, downloadChoice(e, model.ChapterID(best.Chapter)))
	}
	return out
}

func (s *Service) PlanAhead(ctx context.Context, uid model.UserID, anchor model.ChapterID, ids []model.ChapterID) ([]store.DownloadChoice, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ch, err := s.db.Chapter(ctx, anchor)
	if err != nil {
		return nil, err
	}
	w, err := s.db.DownloadWork(ctx, uid, ch.MangaID, 0)
	if err != nil {
		return nil, err
	}
	u, err := s.User(ctx, uid)
	if err != nil {
		return nil, err
	}
	cats, err := s.db.Categories(ctx, uid)
	if err != nil {
		return nil, err
	}
	if !u.downloadScope(cats, w, true) {
		return nil, nil
	}
	for _, seq := range w.Unified.Sequences {
		i := seq.IndexOf(workch.Ref{Manga: int(ch.MangaID), Chapter: int(anchor)})
		if i < 0 {
			continue
		}
		if conflict(seq.Entries[i]) {
			return nil, model.ErrInvalid
		}
		var out []store.DownloadChoice
		for _, e := range seq.Entries[i+1:] {
			if conflict(e) {
				return nil, model.ErrInvalid
			}
			id := ids[len(out)]
			if slices.ContainsFunc(e.Versions, func(v workch.Ref) bool { return model.ChapterID(v.Chapter) == id }) {
				out = append(out, downloadChoice(e, id))
				if len(out) == len(ids) {
					return out, nil
				}
			}
		}
		break
	}
	return nil, model.ErrInvalid
}
