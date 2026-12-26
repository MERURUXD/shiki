package httpapi

import (
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func toAPIShelf(s store.Shelf) api.Shelf {
	req := api.SaveShelf{Name: s.Name, Icon: s.Icon, Revision: s.Revision, Position: s.Position, Match: s.Match, Policy: s.Policy, Rules: make([]api.ShelfRule, len(s.Rules))}
	for i, r := range s.Rules {
		req.Rules[i] = api.ShelfRule{Field: r.Field, Op: r.Op, Number: r.Number, Text: r.Text}
	}
	return api.Shelf{SaveShelf: req, ID: s.ID, System: s.System, BackgroundBlock: s.BackgroundBlock()}
}

func (s *server) shelves(w http.ResponseWriter, r *http.Request) error {
	entries, err := s.DB.Shelves(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	out := make([]api.ShelfResult, len(entries))
	for i, e := range entries {
		out[i] = api.ShelfResult{Shelf: toAPIShelf(e.Shelf), Matched: ids(e.Matched), Unknown: ids(e.Unknown),
			Included: ids(e.Included), Excluded: ids(e.Excluded)}
	}
	return writeJSON(w, http.StatusOK, out)
}

func shelfRules(in []api.ShelfRule) []store.ShelfRule {
	rules := make([]store.ShelfRule, len(in))
	for i, r := range in {
		rules[i] = store.ShelfRule(r)
	}
	return rules
}

func (s *server) previewShelf(w http.ResponseWriter, r *http.Request) error {
	var req api.PreviewShelf
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	result, err := s.DB.PreviewShelf(r.Context(), currentUser(r).ID, req.ID, req.Match, shelfRules(req.Rules))
	if err != nil {
		return err
	}
	out := api.ShelfPreview{Matched: ids(result.Matched), Unknown: ids(result.Unknown),
		Included: ids(result.Included), Excluded: ids(result.Excluded), Rules: make([]api.ShelfRulePreview, len(result.Rules))}
	for i, rule := range result.Rules {
		out.Rules[i] = api.ShelfRulePreview(rule)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) saveShelf(w http.ResponseWriter, r *http.Request) error {
	var req api.SaveShelf
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	def := store.Shelf{Name: req.Name, Icon: req.Icon, Revision: req.Revision, Position: req.Position, Match: req.Match, Policy: req.Policy}
	if r.Method == http.MethodPut {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		def.ID = id
		if req.Revision <= 0 {
			return badRequest("revision must be positive")
		}
	} else if req.Revision != 0 {
		return badRequest("omit revision when creating a shelf")
	}
	def.Rules = shelfRules(req.Rules)
	uid := currentUser(r).ID
	saved, err := s.DB.SaveShelf(r.Context(), uid, def)
	if err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary)
	return writeJSON(w, http.StatusOK, toAPIShelf(saved))
}

func (s *server) setShelfOverrides(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.ShelfOverrides
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	mode := req.Mode
	switch mode {
	case store.ShelfInclude, store.ShelfExclude:
	case "clear":
		mode = ""
	default:
		return badRequest("mode must be include, exclude or clear")
	}
	if len(req.MangaIDs) > maxBatch {
		return badRequest("mangaIds must list at most %d manga", maxBatch)
	}
	if len(req.MangaIDs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	manga := make([]model.MangaID, len(req.MangaIDs))
	for i, m := range req.MangaIDs {
		if m <= 0 {
			return badRequest("manga IDs must be positive")
		}
		manga[i] = model.MangaID(m)
	}
	if err := s.checkLocalManga(r, manga); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.DB.SetShelfOverrides(r.Context(), uid, id, manga, mode); err != nil {
		return err
	}
	// Edits on the NSFW shelf change work marks, which clients read from meta.
	s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) deleteShelf(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	rev, err := optionalPositiveID(r.URL.Query(), "revision")
	if err != nil || rev == 0 {
		return badRequest("revision must be positive")
	}
	uid := currentUser(r).ID
	if err := s.DB.DeleteShelf(r.Context(), uid, id, rev); err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
