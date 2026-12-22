package httpapi

import (
	"context"
	"maps"
	"slices"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
)

// maxChangedIDs bounds the manga one change event lists; a larger change
// asks for a full reload instead.
const maxChangedIDs = 200

func changeEvent(typ string, manga []model.MangaID) api.Event {
	c := &api.Changed{}
	if len(manga) <= maxChangedIDs {
		c.MangaIDs = ids(manga)
	}
	return api.Event{Type: typ, Changed: c}
}

// changed tells the user's streams that their data of each type changed,
// about the manga (nil: about anything). Call it once a write is
// committed, with one event per type for the whole request or job.
func (s *server) changed(uid model.UserID, manga []model.MangaID, types ...string) {
	for _, t := range types {
		s.bus.Publish(uid, changeEvent(t, manga))
	}
}

// sharedMangaChanged tells users about changes to manga in their library
// or works. nil asks all users to reload without naming any manga.
func (s *server) sharedMangaChanged(manga []model.MangaID) {
	if manga == nil {
		s.bus.Broadcast(changeEvent(api.EventLibrary, nil))
		s.bus.Broadcast(changeEvent(api.EventManga, nil))
		return
	}
	if len(manga) == 0 {
		return
	}
	byUser, err := s.DB.CatalogMangaAudience(context.Background(), manga)
	if err != nil {
		s.log.Warn("could not find recipients of manga changes", "err", err)
		s.bus.Broadcast(changeEvent(api.EventManga, nil))
		return
	}
	for uid, ids := range byUser {
		s.changed(uid, ids, api.EventManga)
	}
}

// chaptersChanged tells the user's streams that their state on the
// chapters changed and returns the chapters by manga. The write is done,
// so a failed lookup still tells: everything.
func (s *server) chaptersChanged(ctx context.Context, uid model.UserID, chapters []model.ChapterID) (map[model.MangaID][]model.ChapterID, error) {
	byManga, err := s.DB.ChapterManga(context.WithoutCancel(ctx), chapters)
	switch {
	case err != nil:
		s.log.Warn("could not find the manga of changed chapters", "err", err)
		s.changed(uid, nil, api.EventManga)
	case len(byManga) > 0:
		s.changed(uid, slices.Sorted(maps.Keys(byManga)), api.EventManga)
	}
	return byManga, err
}

// SyncApplied invalidates embedded views only after a committed merge.
func (h *Handler) SyncApplied(uid model.UserID) {
	h.s.changed(uid, nil, api.EventLibrary, api.EventManga, api.EventMeta)
}
