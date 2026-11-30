package settings

import (
	"context"
	"fmt"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// UpdateTargets picks the manga of a library that a library update
// refreshes, as Mihon does. With category set it takes the manga in that
// category, 0 meaning in none; otherwise those the categories' inclusion
// lets in. Either way the skip rules apply, and skipped counts the manga
// they left out.
func (u User) UpdateTargets(items []store.LibraryItem, cats []model.Category, category *model.CategoryID) (ids []model.MangaID, skipped int) {
	mode := map[model.CategoryID]model.Inclusion{0: u.UpdateDefaultCategory}
	for _, c := range cats {
		mode[c.ID] = c.InUpdate
	}
	anyIncluded := false
	for _, m := range mode {
		anyIncluded = anyIncluded || m == model.InclusionInclude
	}
	has := func(in []model.CategoryID, m model.Inclusion) bool {
		return slices.ContainsFunc(in, func(id model.CategoryID) bool { return mode[id] == m })
	}
	for _, it := range items {
		in := it.Categories
		if len(in) == 0 {
			in = []model.CategoryID{0}
		}
		switch {
		case category != nil && !slices.Contains(in, *category):
			continue
		case category == nil && (anyIncluded && !has(in, model.InclusionInclude) || has(in, model.InclusionExclude)):
			continue
		}
		read := it.ChapterCount - it.UnreadCount
		if u.UpdateSkipCompleted && it.Manga.Status == model.StatusCompleted ||
			u.UpdateSkipUnread && it.UnreadCount > 0 ||
			u.UpdateSkipUnstarted && it.ChapterCount > 0 && read == 0 {
			skipped++
			continue
		}
		ids = append(ids, it.MangaID)
	}
	return ids, skipped
}

// LibraryUpdateTargets picks what a library update of the user's library,
// or of one category of it, refreshes; see User.UpdateTargets.
func (s *Service) LibraryUpdateTargets(ctx context.Context, uid model.UserID, category *model.CategoryID) ([]model.MangaID, int, error) {
	u, err := s.User(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	cats, err := s.db.Categories(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	if category != nil && *category != 0 && !slices.ContainsFunc(cats, func(c model.Category) bool { return c.ID == *category }) {
		return nil, 0, fmt.Errorf("%w: no category %d", model.ErrNotFound, *category)
	}
	items, err := s.db.LibraryItems(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	ids, skipped := u.UpdateTargets(items, cats, category)
	return ids, skipped, nil
}

// ScheduledUpdateTargets is what a scheduled update refreshes: every
// manga some user's update of their whole library would. Manga are shared,
// so each is refreshed once however many users follow it.
func (s *Service) ScheduledUpdateTargets(ctx context.Context) ([]model.MangaID, error) {
	users, err := s.db.UserIDs(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[model.MangaID]bool{}
	var out []model.MangaID
	for _, uid := range users {
		ids, _, err := s.LibraryUpdateTargets(ctx, uid, nil)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out, nil
}
