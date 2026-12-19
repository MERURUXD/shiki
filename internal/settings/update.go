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
	included := inclusion(u.UpdateDefaultCategory, cats, func(c model.Category) model.Inclusion { return c.InUpdate })
	for _, it := range items {
		switch {
		case category != nil && !slices.Contains(orDefault(it.Categories), *category):
			continue
		case category == nil && !included(it.Categories):
			continue
		}
		read := it.ChapterCount - it.UnreadCount
		if it.Local || u.UpdateSkipCompleted && it.Manga.Status == model.StatusCompleted ||
			u.UpdateSkipUnread && it.UnreadCount > 0 ||
			u.UpdateSkipUnstarted && it.ChapterCount > 0 && read == 0 {
			skipped++
			continue
		}
		ids = append(ids, it.MangaID)
	}
	return ids, skipped
}

// inclusion returns whether manga in the given categories take part in
// something by the categories' inclusion for it (mode), def being the
// inclusion of the default category: if any category is included, only
// manga in an included one do, and manga in an excluded one never do.
func inclusion(def model.Inclusion, cats []model.Category, mode func(model.Category) model.Inclusion) func([]model.CategoryID) bool {
	modes := map[model.CategoryID]model.Inclusion{0: def}
	for _, c := range cats {
		modes[c.ID] = mode(c)
	}
	anyIncluded := false
	for _, m := range modes {
		anyIncluded = anyIncluded || m == model.InclusionInclude
	}
	return func(in []model.CategoryID) bool {
		has := func(m model.Inclusion) bool {
			return slices.ContainsFunc(orDefault(in), func(id model.CategoryID) bool { return modes[id] == m })
		}
		return !has(model.InclusionExclude) && (!anyIncluded || has(model.InclusionInclude))
	}
}

// orDefault puts manga in no category in the default one, 0.
func orDefault(cats []model.CategoryID) []model.CategoryID {
	if len(cats) == 0 {
		return []model.CategoryID{0}
	}
	return cats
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
