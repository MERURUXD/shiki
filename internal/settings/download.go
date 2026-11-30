package settings

import (
	"context"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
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
		!inclusion(u.DownloadDefaultCategory, cats, func(c model.Category) model.Inclusion { return c.InDownload })(v.Categories) {
		return nil
	}
	isNew := make(map[model.ChapterID]bool, len(res.New))
	for _, id := range res.New {
		isNew[id] = true
	}
	chapters := make(map[model.ChapterID]model.Chapter, len(v.Chapters))
	for _, c := range v.Chapters {
		chapters[c.ID] = c
		// Chapters the source no longer lists are left out, as in the
		// library's unread count; they would hold the manga back for good.
		if u.AutoDownloadSkipUnread && !isNew[c.ID] && c.MissingSince.IsZero() && !v.States[c.ID].Read {
			return nil
		}
	}
	var out []model.ChapterID
	picked := map[float64]bool{}
	numbers := 0
	for _, id := range res.New {
		c, ok := chapters[id]
		switch {
		case !ok: // gone since the refresh
			continue
		case c.Number >= 0 && picked[c.Number]:
			out = append(out, id)
			continue
		case u.AutoDownloadIgnoreReuploads && c.Number >= 0 && c.Number < res.LatestBefore:
			continue
		case u.AutoDownloadLimit > 0 && numbers == u.AutoDownloadLimit:
			continue
		}
		numbers++
		if c.Number >= 0 {
			picked[c.Number] = true
		}
		out = append(out, id)
	}
	return out
}

// NewChapterDownloads is what downloads after a refresh of the manga found
// res: the chapters any of the users with the manga in their library pick.
func (s *Service) NewChapterDownloads(ctx context.Context, manga model.MangaID, res store.SyncResult) ([]model.ChapterID, error) {
	if len(res.New) == 0 {
		return nil, nil
	}
	users, err := s.db.Followers(ctx, manga)
	if err != nil {
		return nil, err
	}
	seen := map[model.ChapterID]bool{}
	var out []model.ChapterID
	for _, uid := range users {
		u, err := s.User(ctx, uid)
		if err != nil {
			return nil, err
		}
		if !u.AutoDownload {
			continue
		}
		cats, err := s.db.Categories(ctx, uid)
		if err != nil {
			return nil, err
		}
		v, err := s.db.MangaView(ctx, uid, manga)
		if err != nil {
			return nil, err
		}
		for _, id := range u.NewChapterDownloads(cats, v, res) {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out, nil
}
