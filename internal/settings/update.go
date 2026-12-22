package settings

import (
	"context"
	"fmt"
	"slices"
	"time"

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
		ids, err := s.scheduledFor(ctx, uid, time.Now())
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

// A missing prediction never suppresses an ordinary check. Probe at least
// every three days even for a long cadence. Once the window passes, increase
// the delay between probes by a day at a time, up to the same bound.
func checkAfter(p store.Prediction, last, at time.Time) time.Time {
	if last.IsZero() || last.After(at) {
		return time.Time{}
	}
	const day = 24 * time.Hour
	if !p.OverdueSince.IsZero() && !last.Before(p.OverdueSince) {
		days := min(3, 1+int(last.Sub(p.OverdueSince)/day))
		return last.Add(time.Duration(days) * day)
	}
	if at.Before(p.Start) {
		probe := last.Add(3 * day)
		if p.Start.Before(probe) {
			return p.Start
		}
		return probe
	}
	return time.Time{}
}

// Keep scheduler selection and the displayed next check on the same rules.
func (s *Service) scheduledFor(ctx context.Context, uid model.UserID, at time.Time) ([]model.MangaID, error) {
	ids, due, err := s.eligibleChecks(ctx, uid, nil, at)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id model.MangaID) bool { return due[id].After(at) }), nil
}

func (s *Service) eligibleChecks(ctx context.Context, uid model.UserID, forecasts []store.Forecast, at time.Time) ([]model.MangaID, map[model.MangaID]time.Time, error) {
	u, err := s.User(ctx, uid)
	if err != nil {
		return nil, nil, err
	}
	cats, err := s.db.Categories(ctx, uid)
	if err != nil {
		return nil, nil, err
	}
	var items []store.LibraryItem
	if forecasts != nil {
		var targetIDs []model.MangaID
		seen := make(map[model.MangaID]bool)
		for _, f := range forecasts {
			for _, p := range f.Predictions {
				if !seen[p.Manga] {
					seen[p.Manga] = true
					targetIDs = append(targetIDs, p.Manga)
				}
			}
		}
		if len(targetIDs) == 0 {
			return nil, nil, nil
		}
		items, err = s.db.LibraryItemsByIDs(ctx, uid, targetIDs)
	} else {
		items, err = s.db.LibraryItems(ctx, uid)
	}
	if err != nil {
		return nil, nil, err
	}
	ids, _ := u.UpdateTargets(items, cats, nil)
	if !u.SmartUpdates || len(ids) == 0 {
		return ids, nil, nil
	}
	if forecasts == nil {
		forecasts, err = s.db.Forecasts(ctx, uid, 0, 0, at)
		if err != nil {
			return nil, nil, err
		}
	}
	last := make(map[model.MangaID]time.Time, len(items))
	for _, it := range items {
		last[it.MangaID] = it.Manga.FetchedAt
	}
	due := make(map[model.MangaID]time.Time)
	for _, f := range forecasts {
		for _, p := range f.Predictions {
			due[p.Manga] = checkAfter(p, last[p.Manga], at)
		}
	}
	return ids, due, nil
}

// ForecastChecks returns the next eligible scheduler tick for this account.
// Another account or a manual refresh can check the shared source earlier.
func (s *Service) ForecastChecks(ctx context.Context, uid model.UserID, forecasts []store.Forecast, at time.Time) (map[model.MangaID]time.Time, error) {
	period := s.Server().LibraryUpdateInterval()
	if period <= 0 || len(forecasts) == 0 {
		return nil, nil
	}
	run, ok, err := s.db.TaskRun(ctx, "library.update")
	if err != nil {
		return nil, err
	}
	tick := at
	if ok && run.Add(period).After(at) {
		tick = run.Add(period)
	}
	ids, due, err := s.eligibleChecks(ctx, uid, forecasts, at)
	if err != nil {
		return nil, err
	}
	// A library tick cannot refresh local or uninstalled sources.
	sources, err := s.db.Sources(ctx)
	if err != nil {
		return nil, err
	}
	installed := make(map[model.SourceID]bool, len(sources))
	for _, src := range sources {
		installed[src.ID] = src.PluginID != ""
	}
	next := make(map[model.MangaID]time.Time, len(ids))
	for _, id := range ids {
		next[id] = tick
		if due[id].After(tick) {
			next[id] = tick.Add(((due[id].Sub(tick)-1)/period + 1) * period)
		}
	}
	for _, f := range forecasts {
		for _, p := range f.Predictions {
			if !installed[p.Source] {
				delete(next, p.Manga)
			}
		}
	}
	return next, nil
}
