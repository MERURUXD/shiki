package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
)

// maxModuleUpload bounds an uploaded plugin module.
var maxModuleUpload int64 = 64 << 20

func (s *server) sourceRoutes(user, admin route) {
	user("GET /api/v1/sources", s.listSources)
	user("POST /api/v1/sources/{id}/browse", s.browse)
	user("POST /api/v1/manga/{id}/refresh", s.refreshManga)
	user("GET /api/v1/chapters/{id}/pages", s.pages)
	user("GET /api/v1/chapters/{id}/pages/{index}", s.pageImage)
	user("GET /api/v1/manga/{id}/cover", s.cover)
	user("GET /api/v1/plugins/{id}/icon", s.pluginIcon)

	admin("GET /api/v1/sources/{id}/settings", s.sourceSettings)
	admin("PATCH /api/v1/sources/{id}/settings", s.setSourceSettings)
	admin("POST /api/v1/sources/{id}/login", s.sourceLogin)

	admin("GET /api/v1/repos", s.listRepos)
	admin("POST /api/v1/repos", s.addRepo)
	admin("POST /api/v1/repos/{id}/refresh", s.refreshRepo)
	admin("PUT /api/v1/repos/{id}/key", s.setRepoKey)
	admin("DELETE /api/v1/repos/{id}", s.deleteRepo)
	admin("GET /api/v1/repos/{id}/plugins/{plugin}/icon", s.repoIcon)

	admin("GET /api/v1/plugins", s.listPlugins)
	admin("POST /api/v1/plugins", s.installPlugin)
	admin("POST /api/v1/plugins/upload", s.uploadPlugin)
	admin("POST /api/v1/plugins/{id}/update", s.updatePlugin)
	admin("DELETE /api/v1/plugins/{id}", s.uninstallPlugin)
}

func (s *server) manager() (*sources.Manager, error) {
	if s.Sources == nil {
		return nil, fmt.Errorf("%w: this server has no plugin support", model.ErrUnavailable)
	}
	return s.Sources, nil
}

func toAPIFields(fs []plugin.Field) []api.Field {
	var out []api.Field
	for _, f := range fs {
		af := api.Field{Key: f.Key, Type: string(f.Type), Name: f.Name, Summary: f.Summary, Default: f.Default,
			Fields: toAPIFields(f.Fields)}
		for _, o := range f.Options {
			af.Options = append(af.Options, api.Option{Value: o.Value, Name: o.Name})
		}
		out = append(out, af)
	}
	return out
}

func (s *server) listSources(w http.ResponseWriter, r *http.Request) error {
	all, err := s.DB.Sources(r.Context())
	if err != nil {
		return err
	}
	mihon, err := s.DB.MihonIDs(r.Context())
	if err != nil {
		return err
	}
	var infos map[string]plugin.SourceInfo
	if s.Sources != nil {
		if infos, err = s.Sources.Describe(r.Context()); err != nil {
			return err
		}
	}
	out := make([]api.Source, 0, len(all))
	for _, src := range all {
		as := toAPISource(src)
		if s.localSource(src.ID) {
			if currentUser(r).Role != model.RoleAdmin {
				continue
			}
			as.Kind = "local"
			as.Available = true
		}
		for _, id := range mihon[src.ID] {
			as.MihonIDs = append(as.MihonIDs, strconv.FormatInt(id, 10))
		}
		if info, ok := infos[src.Key]; ok && as.Available {
			as.HasLatest, as.Filters, as.Login = info.HasLatest, toAPIFields(info.Filters), toAPIFields(info.Login)
		}
		out = append(out, as)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) browse(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.BrowseRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	var list []model.Manga
	var more bool
	if s.localSource(model.SourceID(id)) {
		if currentUser(r).Role != model.RoleAdmin {
			return model.ErrNotFound
		}
		if (req.Listing != api.ListingPopular && req.Listing != api.ListingSearch) || len(req.Filters) != 0 {
			return badRequest("unsupported local listing")
		}
		list, more, err = s.LocalComics.Browse(r.Context(), req.Query, req.Page)
		if err != nil {
			return err
		}
	} else {
		m, err := s.manager()
		if err != nil {
			return err
		}
		list, more, err = m.Browse(r.Context(), model.SourceID(id), sources.BrowseRequest{
			Listing: sources.Listing(req.Listing), Page: req.Page, Query: req.Query, Filters: req.Filters})
		if err != nil {
			return err
		}
	}
	out := api.BrowsePage{Manga: make([]api.Manga, len(list)), HasNext: more}
	for i, mg := range list {
		out.Manga[i] = toAPIManga(mg)
	}
	return writeJSON(w, http.StatusOK, out)
}

// refreshManga fetches details and chapters from the source and answers
// with the refreshed detail view of the caller.
func (s *server) refreshManga(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if local, err := s.localMedia(r, model.MangaID(id), 0); err != nil {
		return err
	} else if local {
		return s.writeMangaDetail(w, r, model.MangaID(id))
	}
	m, err := s.manager()
	if err != nil {
		return err
	}
	if _, err := m.Refresh(r.Context(), model.MangaID(id)); err != nil {
		return err
	}
	return s.writeMangaDetail(w, r, model.MangaID(id))
}

func localMediaError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, model.ErrNotFound) {
		return err
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return err
	}
	return model.ErrUnavailable
}

func (s *server) pages(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	local, err := s.localMedia(r, 0, model.ChapterID(id))
	if err != nil {
		return err
	}
	var n int
	if local {
		n, err = s.LocalComics.PageCount(r.Context(), model.ChapterID(id))
		if err != nil {
			return localMediaError(r.Context(), err)
		}
	} else {
		m, err := s.manager()
		if err != nil {
			return err
		}
		n, err = m.PageCount(r.Context(), model.ChapterID(id))
		if err != nil {
			return err
		}
	}
	out := make([]api.Page, n)
	for i := range out {
		out[i] = api.Page{Index: i, URL: pagePath(model.ChapterID(id), i)}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) pageImage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		return badRequest("bad page index")
	}
	local, err := s.localMedia(r, 0, model.ChapterID(id))
	if err != nil {
		return err
	}
	if local {
		im, err := s.LocalComics.PageImage(r.Context(), model.ChapterID(id), index)
		if err != nil {
			return localMediaError(r.Context(), err)
		}
		serveLocalImage(w, r, im)
		return nil
	}
	m, err := s.manager()
	if err != nil {
		return err
	}
	im, err := m.PageImage(r.Context(), model.ChapterID(id), index)
	if err != nil {
		return err
	}
	serveImage(w, r, im)
	return nil
}

func (s *server) cover(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	local, err := s.localMedia(r, model.MangaID(id), 0)
	if err != nil {
		return err
	}
	if local {
		im, err := s.LocalComics.Cover(r.Context(), model.MangaID(id))
		if err != nil {
			return localMediaError(r.Context(), err)
		}
		serveLocalImage(w, r, im)
		return nil
	}
	m, err := s.manager()
	if err != nil {
		return err
	}
	im, err := m.Cover(r.Context(), model.MangaID(id))
	if err != nil {
		return err
	}
	serveImage(w, r, im)
	return nil
}

// iconURL is where a plugin's icon is served, versioned so that clients
// can cache it until the plugin changes; "" without one.
func iconURL(rec store.PluginRecord) string {
	if !rec.HasIcon {
		return ""
	}
	return pluginIconURL(rec.ID, rec.SHA256[:12])
}

func pluginIconURL(id, version string) string {
	return "/api/v1/plugins/" + url.PathEscape(id) + "/icon?v=" + url.QueryEscape(version)
}

// pluginIcon serves the icon a plugin ships, for it and its sources.
func (s *server) pluginIcon(w http.ResponseWriter, r *http.Request) error {
	b, err := s.DB.PluginIcon(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	typ := plugin.IconType(b)
	if typ == "" {
		return fmt.Errorf("%w: unusable icon of plugin %s", model.ErrNotFound, r.PathValue("id"))
	}
	sum := sha256.Sum256(b)
	h := w.Header()
	h.Set("Content-Type", typ)
	h.Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("X-Content-Type-Options", "nosniff")
	serveContent(w, r, time.Time{}, bytes.NewReader(b))
	return nil
}

// serveImage answers with an image, honouring If-None-Match and ranges.
// The type is the sniffed one and nosniff keeps browsers to it.
func serveImage(w http.ResponseWriter, r *http.Request, im *images.Image) {
	defer im.Close()
	h := w.Header()
	h.Set("Content-Type", im.ContentType)
	h.Set("ETag", im.ETag)
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("X-Content-Type-Options", "nosniff")
	serveContent(w, r, im.ModTime, im.Body)
}

func (s *server) sourceSettings(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	set, err := m.Settings(r.Context(), model.SourceID(id))
	if err != nil {
		return err
	}
	out := make([]api.Setting, len(set))
	for i, st := range set {
		out[i] = api.Setting{Field: toAPIFields([]plugin.Field{st.Field})[0], Value: st.Value, Set: st.Set}
	}
	return writeJSON(w, http.StatusOK, out)
}

// setSourceSettings takes {key: value} where null resets a key to its
// default; unmentioned keys keep their values.
func (s *server) setSourceSettings(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var patch map[string]*string
	if err := decodeJSON(w, r, &patch); err != nil {
		return err
	}
	if err := m.SetSettings(r.Context(), model.SourceID(id), patch); err != nil {
		return err
	}
	s.bus.Broadcast(changeEvent(api.EventSources, nil))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// sourceLogin runs while the admin waits: the form holds a password, which
// must not sit in a job or event.
func (s *server) sourceLogin(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.SourceLogin
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if err := m.Login(r.Context(), model.SourceID(id), req.Values); err != nil {
		return err
	}
	s.bus.Broadcast(changeEvent(api.EventSources, nil))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) toAPIRepo(ctx context.Context, rp store.Repo) (api.Repo, error) {
	installed, err := s.installedVersions(ctx)
	if err != nil {
		return api.Repo{}, err
	}
	out := api.Repo{ID: rp.ID, URL: rp.URL, Name: rp.Name, PublicKey: sources.FormatPublicKey(rp.PublicKey),
		Fingerprint: sources.Fingerprint(rp.PublicKey), FetchedAt: optTime(rp.FetchedAt), Plugins: []api.RepoPlugin{}}
	for _, e := range sources.StoredIndex(rp).Plugins {
		p := api.RepoPlugin{ID: e.ID, Version: e.Version, Sources: []api.PluginSource{}}
		if e.Icon != nil {
			p.IconURL = "/api/v1/repos/" + strconv.FormatInt(rp.ID, 10) + "/plugins/" + url.PathEscape(e.ID) +
				"/icon?v=" + e.Icon.SHA256[:12]
		}
		if v, ok := installed[e.ID]; ok && v.RepoID == rp.ID {
			p.Installed = v.Version
		}
		for _, src := range e.Sources {
			p.Sources = append(p.Sources, api.PluginSource{Key: src.Key, Name: src.Name, Lang: src.Lang, ContentRating: src.ContentRating, NSFW: src.NSFW})
		}
		out.Plugins = append(out.Plugins, p)
	}
	return out, nil
}

// repoIcon serves the icon a repository lists for a plugin.
func (s *server) repoIcon(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	im, err := m.RepoIcon(r.Context(), id, r.PathValue("plugin"))
	if err != nil {
		return err
	}
	serveImage(w, r, im)
	return nil
}

func (s *server) installedVersions(ctx context.Context) (map[string]store.PluginRecord, error) {
	recs, err := s.DB.Plugins(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]store.PluginRecord{}
	for _, rec := range recs {
		out[rec.ID] = rec
	}
	return out, nil
}

func (s *server) listRepos(w http.ResponseWriter, r *http.Request) error {
	repos, err := s.DB.Repos(r.Context())
	if err != nil {
		return err
	}
	out := make([]api.Repo, 0, len(repos))
	for _, rp := range repos {
		ar, err := s.toAPIRepo(r.Context(), rp)
		if err != nil {
			return err
		}
		out = append(out, ar)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) addRepo(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.AddRepoRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	rp, _, err := m.AddRepo(r.Context(), req.URL, req.PublicKey)
	if err != nil {
		return err
	}
	ar, err := s.toAPIRepo(r.Context(), rp)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, ar)
}

func (s *server) refreshRepo(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	rp, _, err := m.RefreshRepo(r.Context(), id)
	if err != nil {
		return err
	}
	ar, err := s.toAPIRepo(r.Context(), rp)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, ar)
}

func (s *server) setRepoKey(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.RepoKeyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	rp, err := m.TrustRepoKey(r.Context(), id, req.PublicKey, req.Replaces)
	if err != nil {
		return err
	}
	ar, err := s.toAPIRepo(r.Context(), rp)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, ar)
}

func (s *server) deleteRepo(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if err := s.DB.DeleteRepo(r.Context(), id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) toAPIPlugin(rec store.PluginRecord, repos map[int64]store.Repo) api.Plugin {
	out := api.Plugin{ID: rec.ID, Version: rec.Version, RepoID: rec.RepoID, InstalledAt: rec.InstalledAt,
		UpdatedAt: rec.UpdatedAt, Sources: []api.PluginSource{}, IconURL: iconURL(rec)}
	if man, err := sources.Manifest(rec); err == nil {
		for _, src := range man.Sources {
			ps := api.PluginSource{Key: src.Key, Name: src.Name, Lang: src.Lang, ContentRating: src.ContentRating, NSFW: src.NSFW, Hosts: src.Hosts}
			for _, id := range src.MihonIDs {
				ps.MihonIDs = append(ps.MihonIDs, strconv.FormatInt(id, 10))
			}
			out.Sources = append(out.Sources, ps)
		}
	}
	if rp, ok := repos[rec.RepoID]; ok {
		if e, ok := sources.StoredIndex(rp).Entry(rec.ID); ok {
			cur, err1 := plugin.ParseVersion(rec.Version)
			next, err2 := plugin.ParseVersion(e.Version)
			if err1 == nil && err2 == nil && next.Compare(cur) > 0 {
				out.Latest = e.Version
			}
		}
	}
	return out
}

func (s *server) listPlugins(w http.ResponseWriter, r *http.Request) error {
	recs, err := s.DB.Plugins(r.Context())
	if err != nil {
		return err
	}
	repoList, err := s.DB.Repos(r.Context())
	if err != nil {
		return err
	}
	repos := map[int64]store.Repo{}
	for _, rp := range repoList {
		repos[rp.ID] = rp
	}
	out := make([]api.Plugin, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.toAPIPlugin(rec, repos))
	}
	slices.SortFunc(out, func(a, b api.Plugin) int { return cmp.Compare(a.ID, b.ID) })
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) writeInstalled(w http.ResponseWriter, r *http.Request, status int, inst sources.Installed) error {
	rec := inst.Record
	repos := map[int64]store.Repo{}
	if rec.RepoID != 0 {
		if rp, err := s.DB.Repo(r.Context(), rec.RepoID); err == nil {
			repos[rp.ID] = rp
		}
	}
	s.bus.Broadcast(changeEvent(api.EventSources, nil))
	return writeJSON(w, status, api.InstallResult{Plugin: s.toAPIPlugin(rec, repos), MovedManga: inst.MovedManga,
		MergedManga: inst.MergedManga, Released: inst.Released})
}

func (s *server) installPlugin(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.InstallRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	inst, err := m.InstallFromRepo(r.Context(), req.RepoID, req.ID)
	if err != nil {
		return err
	}
	return s.writeInstalled(w, r, http.StatusCreated, inst)
}

// uploadPlugin installs the module in the request body.
func (s *server) uploadPlugin(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	wasm, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxModuleUpload))
	if err != nil {
		return err
	}
	inst, err := m.InstallFile(r.Context(), wasm)
	if err != nil {
		return err
	}
	return s.writeInstalled(w, r, http.StatusCreated, inst)
}

func (s *server) updatePlugin(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	inst, err := m.UpdatePlugin(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return s.writeInstalled(w, r, http.StatusOK, inst)
}

func (s *server) uninstallPlugin(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	if err := m.Uninstall(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	s.bus.Broadcast(changeEvent(api.EventSources, nil))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// upstreamError maps failures of sites, plugins and repositories.
func upstreamError(err error) (status int, msg string, ok bool) {
	var pe *plugin.Error
	var fe *sources.FetchError
	var ie *sources.ImageError
	var te *tracking.Error
	switch {
	case errors.Is(err, plugin.ErrTimeout):
		if errors.As(err, &pe) {
			return http.StatusGatewayTimeout, pe.Error(), true
		}
		return http.StatusGatewayTimeout, "upstream request timed out", true
	case errors.As(err, &pe):
		return http.StatusBadGateway, pe.Error(), true
	case errors.As(err, &fe):
		return http.StatusBadGateway, fe.Error(), true
	case errors.As(err, &ie):
		return http.StatusBadGateway, ie.Error(), true
	case errors.As(err, &te):
		return http.StatusBadGateway, te.Error(), true
	case errors.Is(err, tracking.ErrExpired):
		// Not a 401: that would read as the caller's own session failing.
		return http.StatusBadGateway, err.Error(), true
	}
	return 0, "", false
}

func serveLocalImage(w http.ResponseWriter, r *http.Request, im *images.Image) {
	defer im.Close()
	w.Header().Set("Content-Type", im.ContentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	serveContent(w, r, im.ModTime, im.Body)
}
