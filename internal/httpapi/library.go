package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// maxBatch bounds the ids one request may touch, so a single call cannot
// hold the write lock for long.
const maxBatch = api.MaxBatch

type route func(pattern string, fn func(http.ResponseWriter, *http.Request) error)

func (s *server) libraryRoutes(user route) {
	user("GET /api/v1/library", s.library)
	user("PUT /api/v1/library/{manga}", s.addToLibrary)
	user("DELETE /api/v1/library/{manga}", s.removeFromLibrary)
	user("PUT /api/v1/library/{manga}/categories", s.setMangaCategories)
	user("POST /api/v1/library/delete", s.removeManyFromLibrary)
	user("POST /api/v1/library/categories", s.changeCategories)

	user("GET /api/v1/categories", s.categories)
	user("POST /api/v1/categories", s.createCategory)
	user("POST /api/v1/categories/presets/restore", s.restorePresets)
	user("PUT /api/v1/categories/order", s.reorderCategories)
	user("PATCH /api/v1/categories/{id}", s.updateCategory)
	user("DELETE /api/v1/categories/{id}", s.deleteCategory)

	user("GET /api/v1/manga/{id}", s.manga)
	user("POST /api/v1/manga/summaries", s.mangaSummaries)
	user("POST /api/v1/manga/resolve", s.resolveManga)
	user("PATCH /api/v1/chapters/state", s.patchChapters)
	user("POST /api/v1/chapters/of", s.chaptersOf)
	user("GET /api/v1/page-bookmarks", s.pageBookmarks)
	user("GET /api/v1/history", s.history)
	user("POST /api/v1/history/delete", s.deleteHistory)

	user("GET /api/v1/meta", s.listMeta)
	user("PUT /api/v1/meta", s.setMeta)
	user("POST /api/v1/meta/delete", s.deleteMeta)
}

func (s *server) library(w http.ResponseWriter, r *http.Request) error {
	uid := currentUser(r).ID
	cats, err := s.DB.Categories(r.Context(), uid)
	if err != nil {
		return err
	}
	items, err := s.DB.LibraryItems(r.Context(), uid)
	if err != nil {
		return err
	}
	out := api.Library{Categories: toAPICategories(cats), Entries: make([]api.LibraryEntry, 0, len(items))}
	for _, it := range items {
		if s.hiddenSource(r, it.MangaSummary.Manga.SourceID) {
			continue
		}
		out.Entries = append(out.Entries, api.LibraryEntry{
			MangaSummary: toAPISummary(it.MangaSummary),
			AddedAt:      it.AddedAt,
			Categories:   ids(it.Categories),
		})
	}
	return writeJSON(w, http.StatusOK, out)
}

// mangaSummaries summarizes manga by id, in the order asked; unknown ids are
// left out. Lists outside the library (read-later, stats) use it.
func (s *server) mangaSummaries(w http.ResponseWriter, r *http.Request) error {
	var req api.MangaSummariesRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.IDs) > maxBatch {
		return badRequest("ids must list at most %d manga", maxBatch)
	}
	sums, err := s.DB.MangaSummaries(r.Context(), currentUser(r).ID, typed[model.MangaID](req.IDs))
	if err != nil {
		return err
	}
	out := make([]api.MangaSummary, 0, len(sums))
	for _, sum := range sums {
		if !s.hiddenSource(r, sum.Manga.SourceID) {
			out = append(out, toAPISummary(sum))
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

// resolveManga maps manga named as on a Mihon-family server to Shiki ids,
// so a client can carry over data keyed by the other server's ids.
func (s *server) resolveManga(w http.ResponseWriter, r *http.Request) error {
	var req api.ResolveMangaRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.Manga) > maxBatch {
		return badRequest("manga must list at most %d manga", maxBatch)
	}
	refs := make([]store.MihonManga, len(req.Manga))
	for i, m := range req.Manga {
		if m.URL == "" {
			return badRequest("manga %d has no url", i)
		}
		refs[i] = store.MihonManga{Source: m.Source, SourceName: backup.SourceName(m.SourceName),
			URL: m.URL, Title: m.Title, ThumbnailURL: m.ThumbnailURL}
	}
	ids, err := s.DB.ResolveMihonManga(r.Context(), refs)
	if err != nil {
		return err
	}
	out := api.ResolvedManga{IDs: make([]int64, len(ids))}
	for i, id := range ids {
		out.IDs[i] = int64(id)
	}
	return writeJSON(w, http.StatusOK, out)
}

func toAPISummary(sum store.MangaSummary) api.MangaSummary {
	out := api.MangaSummary{
		Manga:            toAPIManga(sum.Manga),
		InLibrary:        sum.InLibrary,
		ChapterCount:     sum.ChapterCount,
		UnreadCount:      sum.UnreadCount,
		DownloadedCount:  sum.DownloadedCount,
		EverRead:         sum.EverRead,
		LastReadAt:       optTime(sum.LastReadAt),
		LatestFetchedAt:  optTime(sum.LatestFetchedAt),
		LatestUploadedAt: optTime(sum.LatestUploadedAt),
	}
	if c := sum.LastReadChapter; c != nil {
		out.LastReadChapter = &api.ChapterRef{ID: int64(c.ID), Name: c.Name, Number: c.Number}
	}
	if c := sum.FirstUnreadChapter; c != nil {
		out.FirstUnreadChapter = &api.UnreadChapter{ChapterRef: api.ChapterRef{ID: int64(c.ID), Name: c.Name, Number: c.Number},
			PageCount: c.PageCount, State: api.ChapterState{Bookmarked: c.Bookmarked, LastPage: c.LastPage, LastReadAt: optTime(c.LastReadAt)}}
	}
	return out
}

func (s *server) addToLibrary(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "manga")
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	if _, err := s.localMedia(r, model.MangaID(id), 0); err != nil {
		return err
	}
	if err := s.DB.AddToLibrary(r.Context(), uid, model.MangaID(id)); err != nil {
		return err
	}
	s.changed(uid, []model.MangaID{model.MangaID(id)}, api.EventLibrary)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// removeFromLibrary keeps the reading state, so re-adding restores progress.
func (s *server) removeFromLibrary(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "manga")
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalManga(r, []model.MangaID{model.MangaID(id)}); err != nil {
		return err
	}
	if err := s.DB.RemoveFromLibrary(r.Context(), uid, model.MangaID(id)); err != nil {
		return err
	}
	s.changed(uid, []model.MangaID{model.MangaID(id)}, api.EventLibrary)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) setMangaCategories(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "manga")
	if err != nil {
		return err
	}
	var req api.SetCategories
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.CategoryIDs) > maxBatch {
		return badRequest("categoryIds must list at most %d categories", maxBatch)
	}
	uid := currentUser(r).ID
	if err := s.checkLocalManga(r, []model.MangaID{model.MangaID(id)}); err != nil {
		return err
	}
	metaChanged, err := s.DB.SetMangaCategoriesWithMetaExcludingSource(r.Context(), uid, model.MangaID(id), typed[model.CategoryID](req.CategoryIDs), s.excludedSource(r))
	if err != nil {
		return err
	}
	s.changed(uid, []model.MangaID{model.MangaID(id)}, api.EventLibrary)
	if metaChanged {
		s.changed(uid, nil, api.EventMeta)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// maxChaptersOf bounds the manga one chapter listing covers; their
// chapters may number a hundred times more.
const maxChaptersOf = api.MaxChaptersOf

func (s *server) removeManyFromLibrary(w http.ResponseWriter, r *http.Request) error {
	var req api.MangaIDs
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.IDs) > maxBatch {
		return badRequest("ids must list at most %d manga", maxBatch)
	}
	if len(req.IDs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	uid, manga := currentUser(r).ID, typed[model.MangaID](req.IDs)
	if err := s.checkLocalManga(r, manga); err != nil {
		return err
	}
	if err := s.DB.RemoveFromLibrary(r.Context(), uid, manga...); err != nil {
		return err
	}
	s.changed(uid, manga, api.EventLibrary)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) changeCategories(w http.ResponseWriter, r *http.Request) error {
	var req api.ChangeCategories
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.MangaIDs) > maxBatch || len(req.Add)+len(req.Remove) > maxBatch {
		return badRequest("mangaIds must list at most %d manga, add and remove at most %d categories", maxBatch, maxBatch)
	}
	if len(req.MangaIDs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	uid, manga := currentUser(r).ID, typed[model.MangaID](req.MangaIDs)
	if err := s.checkLocalManga(r, manga); err != nil {
		return err
	}
	metaChanged, err := s.DB.ChangeMangaCategoriesWithMetaExcludingSource(r.Context(), uid, manga,
		typed[model.CategoryID](req.Add), typed[model.CategoryID](req.Remove), s.excludedSource(r))
	if err != nil {
		return err
	}
	s.changed(uid, manga, api.EventLibrary)
	if metaChanged {
		s.changed(uid, nil, api.EventMeta)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// chaptersOf lists the available chapters of several manga with the caller's state,
// for bulk actions (mark read, download unread); manga in the order
// asked, chapters in source order, without meta. Unknown manga are left
// out.
func (s *server) chaptersOf(w http.ResponseWriter, r *http.Request) error {
	var req api.MangaIDs
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.IDs) > maxChaptersOf {
		return badRequest("ids must list at most %d manga", maxChaptersOf)
	}
	chs, states, err := s.DB.ChaptersOfExcludingSource(r.Context(), currentUser(r).ID, typed[model.MangaID](req.IDs), s.excludedSource(r))
	if err != nil {
		return err
	}
	out := make([]api.Chapter, len(chs))
	for i, c := range chs {
		out[i] = toAPIChapter(c, states[c.ID])
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) categories(w http.ResponseWriter, r *http.Request) error {
	cats, err := s.DB.Categories(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPICategories(cats))
}

func (s *server) restorePresets(w http.ResponseWriter, r *http.Request) error {
	uid := currentUser(r).ID
	cats, err := s.DB.RestorePresets(r.Context(), uid)
	if err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	return writeJSON(w, http.StatusOK, toAPICategories(cats))
}

func (s *server) createCategory(w http.ResponseWriter, r *http.Request) error {
	var req api.CategoryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	c, err := s.DB.CreateCategoryWithIcon(r.Context(), uid, req.Name, req.Icon)
	if err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary)
	return writeJSON(w, http.StatusCreated, toAPICategory(c))
}

func (s *server) updateCategory(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.CategoryPatch
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	p := store.CategoryPatch{Name: req.Name, Icon: req.Icon, Flags: req.Flags,
		InUpdate: (*model.Inclusion)(req.IncludeInUpdate), InDownload: (*model.Inclusion)(req.IncludeInDownload),
		ShowInBar: req.ShowInBar, AllowOutsideLibrary: req.AllowOutsideLibrary,
		ShelfPolicy: req.ShelfPolicy, Revision: req.Revision}
	uid := currentUser(r).ID
	c, err := s.DB.UpdateCategory(r.Context(), uid, model.CategoryID(id), p)
	if err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary)
	return writeJSON(w, http.StatusOK, toAPICategory(c))
}

func (s *server) deleteCategory(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	metaChanged, err := s.DB.DeleteCategoryWithMeta(r.Context(), uid, model.CategoryID(id))
	if err != nil {
		return err
	}
	if metaChanged {
		s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	} else {
		s.changed(uid, nil, api.EventLibrary)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) reorderCategories(w http.ResponseWriter, r *http.Request) error {
	var req api.CategoryOrder
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.DB.ReorderCategories(r.Context(), uid, typed[model.CategoryID](req.IDs)); err != nil {
		return err
	}
	// Only a user without categories can send an empty order.
	if len(req.IDs) > 0 {
		s.changed(uid, nil, api.EventLibrary)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) manga(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.writeMangaDetail(w, r, model.MangaID(id))
}

func (s *server) writeMangaDetail(w http.ResponseWriter, r *http.Request, id model.MangaID) error {
	v, err := s.DB.MangaView(r.Context(), currentUser(r).ID, id)
	if err != nil {
		return err
	}
	out := api.MangaDetail{
		Manga:      toAPIManga(v.Manga),
		Source:     toAPISource(v.Source),
		InLibrary:  v.InLibrary,
		Categories: ids(v.Categories),
		Chapters:   make([]api.Chapter, len(v.Chapters)),
	}
	if s.localSource(v.Manga.SourceID) {
		if currentUser(r).Role != model.RoleAdmin {
			return model.ErrNotFound
		}
		out.Source.Kind = "local"
		out.Source.Available = true
	}
	for i, c := range v.Chapters {
		out.Chapters[i] = toAPIChapter(c, v.States[c.ID])
		out.Chapters[i].Meta = v.ChapterMeta[c.ID]
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) patchChapters(w http.ResponseWriter, r *http.Request) error {
	var req api.PatchChapters
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.ChapterIDs) > maxBatch {
		return badRequest("chapterIds must list at most %d chapters", maxBatch)
	}
	p := store.StatePatch{Read: req.Read, Bookmarked: req.Bookmarked, LastPage: req.LastPage}
	if req.ReadAt != nil {
		// Feeds page by read time and take no cursor at or before 1970.
		// JSON cannot write a time past the year 9999, which an RFC 3339
		// offset can reach.
		if req.ReadAt.UnixMilli() <= 0 || req.ReadAt.UTC().Year() > 9999 {
			return badRequest("readAt must be after 1970 and before the year 10000")
		}
		// A device whose clock runs ahead would otherwise make every other
		// device's reads look older, and their progress would be dropped
		// until the real time caught up.
		p.ReadAt = *req.ReadAt
		if now := time.Now(); p.ReadAt.After(now) {
			p.ReadAt = now
		}
	}
	uid, chapters := currentUser(r).ID, typed[model.ChapterID](req.ChapterIDs)
	if err := s.checkLocalChapters(r, chapters); err != nil {
		return err
	}
	counts, err := s.DB.PatchChapterStatesAndCount(r.Context(), uid, chapters, p)
	if err != nil {
		return err
	}
	out := api.ChaptersPatched{Manga: make([]api.MangaUnread, 0, len(counts))}
	manga := make([]model.MangaID, 0, len(counts))
	for _, count := range counts {
		out.Manga = append(out.Manga, api.MangaUnread{ID: int64(count.ID), UnreadCount: count.Unread})
		manga = append(manga, count.ID)
	}
	if req.Read != nil && *req.Read && req.ReadAt != nil {
		// Before the change events, so the reader reloads without them.
		s.deleteReadDownloads(context.WithoutCancel(r.Context()), uid, chapters)
	}
	if len(manga) > 0 {
		s.changed(uid, manga, api.EventManga)
	}
	return writeJSON(w, http.StatusOK, out)
}

const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 500
)

// pageQuery reads the limit and cursor of a feed paged newest first by
// (time, id).
func pageQuery(r *http.Request) (int, time.Time, int64, error) {
	return pageQueryFrom(r, 1)
}

func pageQueryFrom(r *http.Request, minMillis int64) (limit int, at time.Time, id int64, err error) {
	q := r.URL.Query()
	limit = defaultHistoryLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHistoryLimit {
			return 0, at, 0, badRequest("limit must be 1 to %d", maxHistoryLimit)
		}
		limit = n
	}
	v := q.Get("cursor")
	if v == "" {
		return limit, at, 0, nil
	}
	ms, idText, ok := strings.Cut(v, ".")
	t, err1 := strconv.ParseInt(ms, 10, 64)
	c, err2 := strconv.ParseInt(idText, 10, 64)
	if !ok || err1 != nil || err2 != nil || t < minMillis {
		return 0, at, 0, badRequest("bad cursor")
	}
	return limit, time.UnixMilli(t), c, nil
}

func cursor(at time.Time, id int64) string {
	if at.IsZero() {
		return ""
	}
	return fmt.Sprintf("%d.%d", at.UnixMilli(), id)
}

func (s *server) history(w http.ResponseWriter, r *http.Request) error {
	limit, at, ch, err := pageQuery(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	work, err := optionalPositiveID(q, "workId")
	if err != nil {
		return err
	}
	hq := store.HistoryQuery{
		After:         store.HistoryCursor{ReadAt: at, Chapter: model.ChapterID(ch)},
		Limit:         limit,
		Work:          model.WorkID(work),
		ExcludeSource: s.excludedSource(r),
	}
	switch q.Get("group") {
	case "", "manga":
	case "chapter":
		hq.PerChapter = true
	default:
		return badRequest("group must be manga or chapter")
	}
	entries, next, err := s.DB.History(r.Context(), currentUser(r).ID, hq)
	if err != nil {
		return err
	}
	out := api.HistoryPage{Entries: make([]api.HistoryEntry, 0, len(entries))}
	for _, e := range entries {
		if s.hiddenSource(r, e.Manga.SourceID) {
			continue
		}
		entry := api.HistoryEntry{Manga: toAPIManga(e.Manga), Chapter: toAPIChapter(e.Chapter, e.State)}
		entry.Chapter.Meta = e.Meta
		out.Entries = append(out.Entries, entry)
	}
	out.Next = cursor(next.ReadAt, int64(next.Chapter))
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) deleteHistory(w http.ResponseWriter, r *http.Request) error {
	var req api.HistoryDelete
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if !req.All && req.ChapterIDs != nil && req.MangaIDs != nil && len(req.ChapterIDs) == 0 && len(req.MangaIDs) == 0 {
		return writeJSON(w, http.StatusOK, api.HistoryDeleted{})
	}
	var c store.HistoryClear
	picked := 0
	if req.All {
		c.All = true
		picked++
	}
	if req.ChapterIDs != nil {
		c.Chapters = typed[model.ChapterID](req.ChapterIDs)
		picked++
	}
	if req.MangaIDs != nil {
		c.Manga = typed[model.MangaID](req.MangaIDs)
		picked++
	}
	if picked != 1 || len(req.ChapterIDs) > maxBatch || len(req.MangaIDs) > maxBatch {
		return badRequest("give exactly one of chapterIds and mangaIds, each at most %d, or all", maxBatch)
	}
	if err := s.checkLocalChapters(r, c.Chapters); err != nil {
		return err
	}
	if err := s.checkLocalManga(r, c.Manga); err != nil {
		return err
	}
	c.ExcludeSource = s.excludedSource(r)
	uid := currentUser(r).ID
	n, changed, err := s.DB.ClearHistoryWithActivity(r.Context(), uid, c)
	if err != nil {
		return err
	}
	switch {
	case !changed:
	case len(c.Chapters) > 0:
		// History is cleared either way; a failed lookup is logged there
		s.chaptersChanged(r.Context(), uid, c.Chapters)
	default:
		s.changed(uid, c.Manga, api.EventManga)
	}
	return writeJSON(w, http.StatusOK, api.HistoryDeleted{Cleared: n})
}

func (s *server) listMeta(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := store.MetaFilter{Scope: model.MetaScope(q.Get("scope")), Prefix: q.Get("prefix")}
	if f.Scope == "" {
		f.Scope = model.MetaGlobal
	}
	if v := q.Get("target"); v != "" {
		t, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return badRequest("bad target")
		}
		f.Target = &t
	}
	if v := q.Get("manga"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return badRequest("bad manga")
		}
		m := model.MangaID(id)
		f.Manga = &m
	}
	if q.Has("key") {
		if f.Keys = q["key"]; len(f.Keys) > maxBatch {
			return badRequest("at most %d keys per request", maxBatch)
		}
	}
	switch f.Scope {
	case model.MetaManga:
		if f.Target != nil && *f.Target > 0 {
			if err := s.checkLocalState(r, model.MangaID(*f.Target), 0); err != nil {
				return err
			}
		}
	case model.MetaChapter:
		if f.Target != nil && *f.Target > 0 {
			if err := s.checkLocalState(r, 0, model.ChapterID(*f.Target)); err != nil {
				return err
			}
		}
		if f.Manga != nil && *f.Manga > 0 {
			if err := s.checkLocalState(r, *f.Manga, 0); err != nil {
				return err
			}
		}
	}
	f.ExcludeSource = s.excludedSource(r)
	m, err := s.DB.ListMeta(r.Context(), currentUser(r).ID, f)
	if err != nil {
		return err
	}
	out := api.MetaList{Entries: make([]api.MetaEntry, 0, len(m))}
	for k, v := range m {
		out.Entries = append(out.Entries, api.MetaEntry{MetaKey: toAPIMetaKey(k), Value: v})
	}
	sortMeta(out.Entries)
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) checkLocalMetaKeys(r *http.Request, keys []model.MetaKey) error {
	if len(keys) == 0 || currentUser(r).Role == model.RoleAdmin || s.LocalComics == nil {
		return nil
	}
	var chapterIDs []model.ChapterID
	var mangaIDs []model.MangaID
	for _, key := range keys {
		switch key.Scope {
		case model.MetaChapter:
			chapterIDs = append(chapterIDs, model.ChapterID(key.TargetID))
		case model.MetaManga:
			mangaIDs = append(mangaIDs, model.MangaID(key.TargetID))
		case model.MetaGlobal:
			if id, ok := store.LegacyWorkMarkMangaID(key); ok {
				mangaIDs = append(mangaIDs, id)
			}
		}
	}
	if err := s.checkLocalChapters(r, chapterIDs); err != nil {
		return err
	}
	return s.checkLocalManga(r, mangaIDs)
}

func (s *server) setMeta(w http.ResponseWriter, r *http.Request) error {
	var req api.MetaList
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.Entries) > maxBatch {
		return badRequest("at most %d entries per request", maxBatch)
	}
	if len(req.Entries) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	m := make(map[model.MetaKey]string, len(req.Entries))
	keys := make([]model.MetaKey, 0, len(req.Entries))
	libraryAffected := false
	for _, e := range req.Entries {
		key := fromAPIMetaKey(e.MetaKey)
		keys = append(keys, key)
		if store.MetaKeyAffectsLibrary(key, true) {
			libraryAffected = true
		}
		m[key] = e.Value
	}
	if err := s.checkLocalMetaKeys(r, keys); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.DB.SetMeta(r.Context(), uid, m); err != nil {
		return err
	}
	if libraryAffected {
		s.changed(uid, nil, api.EventMeta, api.EventLibrary)
	} else {
		s.changed(uid, nil, api.EventMeta)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) deleteMeta(w http.ResponseWriter, r *http.Request) error {
	var req api.MetaDelete
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.Keys) > maxBatch {
		return badRequest("at most %d keys per request", maxBatch)
	}
	if len(req.Keys) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	keys := make([]model.MetaKey, len(req.Keys))
	libraryAffected := false
	for i, k := range req.Keys {
		keys[i] = fromAPIMetaKey(k)
		if store.MetaKeyAffectsLibrary(keys[i], false) {
			libraryAffected = true
		}
	}
	if err := s.checkLocalMetaKeys(r, keys); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.DB.DeleteMeta(r.Context(), uid, keys...); err != nil {
		return err
	}
	if libraryAffected {
		s.changed(uid, nil, api.EventMeta, api.EventLibrary)
	} else {
		s.changed(uid, nil, api.EventMeta)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) pageBookmarks(w http.ResponseWriter, r *http.Request) error {
	limit, at, id, err := pageQueryFrom(r, 0)
	if err != nil {
		return err
	}
	if !at.IsZero() && id <= 0 {
		return badRequest("bad cursor")
	}
	work, err := optionalPositiveID(r.URL.Query(), "workId")
	if err != nil {
		return err
	}
	manga, err := optionalPositiveID(r.URL.Query(), "mangaId")
	if err != nil {
		return err
	}
	entries, next, err := s.DB.PageBookmarks(r.Context(), currentUser(r).ID, store.BookmarkQuery{
		Work: model.WorkID(work), Manga: model.MangaID(manga), Limit: limit, Before: store.BookmarkCursor{At: at, ID: id}, ExcludeSource: s.excludedSource(r),
	})
	if err != nil {
		return err
	}
	out := api.PageBookmarkPage{Entries: make([]api.PageBookmark, 0, len(entries)), Next: cursor(next.At, next.ID)}
	for _, e := range entries {
		if s.hiddenSource(r, e.Source) {
			continue
		}
		b := api.PageBookmark{WorkID: int64(e.Work), MangaID: int64(e.Manga), Title: e.Title, ChapterID: int64(e.Chapter), ChapterName: e.ChapterName, ChapterMissing: e.Missing, SourceID: int64(e.Source), SourceName: e.SourceName, SourceAvailable: e.SourceAvailable || s.localSource(e.Source), Page: e.Page}
		if e.At.UnixMilli() != 0 {
			b.CreatedAt = optTime(e.At)
		}
		out.Entries = append(out.Entries, b)
	}
	return writeJSON(w, http.StatusOK, out)
}
