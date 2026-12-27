package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/store"
)

const (
	// maxImage bounds one image download; long webtoon strips run to a few
	// megabytes.
	maxImage = 32 << 20
	// pageListTTL is how long a chapter's page list is reused. Some sites
	// sign image URLs for a limited time; a failed fetch refreshes the list
	// regardless.
	pageListTTL = 20 * time.Minute
	// maxPageLists bounds the lists kept, whatever their age: a download
	// run fetches many in that time.
	maxPageLists = 1000
	// fetchTimeout bounds one shared fetch, whoever asked for it.
	fetchTimeout = 2 * time.Minute
	// detachedFetches bounds how many abandoned kept fetches may keep
	// running in the background to populate the cache, matching prefetchSlots.
	detachedFetches = 4
	// prefetchAhead is how many following pages a page request warms.
	prefetchAhead = 3
)

// ImageError is a failed image download. It never carries the image URL,
// which may hold a signed token.
type ImageError struct {
	What   string // "page 3 of chapter 12", "cover of manga 7"
	Status int    // HTTP status, 0 when the request failed
	Err    error
}

func (e *ImageError) Error() string {
	switch {
	case e.Status != 0:
		return fmt.Sprintf("fetch %s: HTTP %d", e.What, e.Status)
	case e.Err != nil:
		return fmt.Sprintf("fetch %s: %v", e.What, e.Err)
	}
	return "fetch " + e.What
}

func (e *ImageError) Unwrap() error { return e.Err }

type fetched struct {
	contentType string
	data        []byte
	at          time.Time
	cached      bool // nothing fetched: the cache already holds it
}

type settingsSnap struct {
	sourceID model.SourceID
	gen      uint64
	hash     string
}

type pageList struct {
	snap  settingsSnap  // source settings generation and fingerprint when fetched
	url   string        // the chapter URL the list is for
	pages []plugin.Page // headers already merged with the source's
	at    time.Time
	seq   uint64 // order of fetching; clocks are too coarse to tell
}

// fetchImage downloads one image with the given headers and nothing of the
// caller's. Only http(s) URLs are fetched, and only image bytes accepted.
func (m *Manager) fetchImage(ctx context.Context, what, rawURL string, header map[string]string) (fetched, error) {
	fail := func(status int, err error) (fetched, error) {
		return fetched{}, &ImageError{What: what, Status: status, Err: err}
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail(0, errors.New("not an http(s) URL"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fail(0, errors.New("bad request"))
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "image/avif,image/webp,image/*,*/*;q=0.8")
	}
	resp, err := m.images.Do(req)
	if err != nil {
		// url.Error repeats the URL; keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fail(0, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fail(resp.StatusCode, nil)
	}
	data, err := readImage(resp.Body, resp.ContentLength)
	if err != nil {
		return fail(0, err)
	}
	if len(data) > maxImage {
		return fail(0, errors.New("image too large"))
	}
	ct := imageType(data, resp.Header.Get("Content-Type"))
	if ct == "" {
		return fail(0, errors.New("not an image"))
	}
	return fetched{contentType: ct, data: data, at: time.Now()}, nil
}

// readImage reads r to its end, but no more than one byte past maxImage,
// for the caller to refuse. size, when known and not over maxImage, is how
// many bytes r is expected to hold: the buffer is made for them at once
// instead of growing, and copying, as they arrive.
func readImage(r io.Reader, size int64) ([]byte, error) {
	if size < 0 || size > maxImage {
		size = 0
	}
	buf := bytes.NewBuffer(make([]byte, 0, size+bytes.MinRead))
	_, err := buf.ReadFrom(io.LimitReader(r, maxImage+1))
	return buf.Bytes(), err
}

// imageType sniffs the bytes, falling back to the declared type for
// formats the sniffer does not know (AVIF, JPEG XL). Anything that is not
// an image is refused, so Shiki never serves a site's HTML as a page.
func imageType(data []byte, declared string) string {
	if ct := http.DetectContentType(data); strings.HasPrefix(ct, "image/") {
		return ct
	}
	if t, _, err := mime.ParseMediaType(declared); err == nil && strings.HasPrefix(t, "image/") && t != "image/svg+xml" {
		if http.DetectContentType(data) == "application/octet-stream" {
			return t
		}
	}
	return ""
}

func (m *Manager) cached(key string) *images.Image {
	if m.cache == nil {
		return nil
	}
	im, err := m.cache.Get(key)
	if err != nil {
		if !errors.Is(err, images.ErrMiss) {
			m.log.Warn("image cache read failed", "err", err)
		}
		return nil
	}
	return im
}

func (m *Manager) store(key string, f fetched) {
	if m.cache == nil {
		return
	}
	if err := m.cache.PutAt(key, f.contentType, f.data, f.at); err != nil {
		m.log.Warn("image cache write failed", "err", err)
	}
}

// pageKey names a cached page by chapter id, URL, source settings fingerprint
// and index: SQLite may hand the id of a deleted chapter to a new one, and
// changing source settings (such as toggling comment pages) must not serve
// stale cached images.
func pageKey(c model.Chapter, prefHash string, index int) string {
	return fmt.Sprintf("page/%d/%s/%s/%d", c.ID, c.URL, prefHash, index)
}

func (m *Manager) loadSettingsSnap(
	ctx context.Context,
	sourceID model.SourceID,
	readSettings func(context.Context, model.SourceID) (map[string]string, error),
) (settingsSnap, error) {
	for {
		m.listMu.Lock()
		gen := m.prefGen[sourceID]
		h, ok := m.prefHash[sourceID]
		m.listMu.Unlock()
		if ok {
			return settingsSnap{sourceID: sourceID, gen: gen, hash: h}, nil
		}
		prefs, err := readSettings(ctx, sourceID)
		if err != nil {
			return settingsSnap{sourceID: sourceID, gen: gen, hash: "0"}, err
		}
		if len(prefs) == 0 {
			h = "0"
		} else {
			keys := slices.Sorted(maps.Keys(prefs))
			sum := sha256.New()
			for _, k := range keys {
				sum.Write([]byte(k))
				sum.Write([]byte{0})
				sum.Write([]byte(prefs[k]))
				sum.Write([]byte{0})
			}
			h = hex.EncodeToString(sum.Sum(nil)[:8])
		}
		m.listMu.Lock()
		if m.prefGen[sourceID] == gen {
			m.prefHash[sourceID] = h
			m.listMu.Unlock()
			return settingsSnap{sourceID: sourceID, gen: gen, hash: h}, nil
		}
		m.listMu.Unlock()
	}
}

func (m *Manager) settingsSnap(ctx context.Context, sourceID model.SourceID) settingsSnap {
	snap, _ := m.loadSettingsSnap(ctx, sourceID, m.cfg.DB.SourceSettings)
	return snap
}

// chapterPageKey returns a page's cache key and the key its fetch is shared
// under.
func (m *Manager) chapterPageKey(ctx context.Context, c model.Chapter, index int) (key, flight string) {
	snap := settingsSnap{hash: "0"}
	if mg, err := m.cfg.DB.Manga(ctx, c.MangaID); err == nil {
		snap = m.settingsSnap(ctx, mg.SourceID)
	}
	return pageKey(c, snap.hash, index), pageFlight(c, snap, index)
}

// pageFlight names the shared fetch of a page. A fetch begun before the
// source's plugin or settings changed may fail or answer for the old state,
// so later readers must not join it, even when the settings end up the same
// and the cache key with them.
func pageFlight(c model.Chapter, snap settingsSnap, index int) string {
	return fmt.Sprintf("%s@%d", pageKey(c, snap.hash, index), snap.gen)
}

// PageCount returns how many pages a chapter has, from its download or
// else from the source.
func (m *Manager) PageCount(ctx context.Context, id model.ChapterID) (int, error) {
	if d, ok, err := m.downloadOf(ctx, id); err != nil || ok {
		return d.Pages, err
	}
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return 0, err
	}
	l, err := m.pageList(ctx, c, false, true)
	return len(l.pages), err
}

// PageImage returns page index of a chapter: from its download, which
// needs neither plugin nor network, or else (also when the download cannot
// be read) from the cache or the source, warming the cache with the pages
// after it.
func (m *Manager) PageImage(ctx context.Context, id model.ChapterID, index int) (*images.Image, error) {
	if index < 0 {
		return nil, fmt.Errorf("%w: no page %d", model.ErrNotFound, index)
	}
	d, ok, err := m.downloadOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if ok {
		im, err := m.downloadedPage(d, index)
		if err == nil || errors.Is(err, model.ErrNotFound) {
			return im, err
		}
		// A file that cannot be read is left alone: it may be damaged or
		// only locked for now, and the source can still serve the page.
		// Its error, which names the file, goes to the log only.
		m.log.Warn("cannot read downloaded chapter; reading from the source", "chapter", id, "page", index, "err", err)
	}
	return m.sourcePage(ctx, id, index)
}

func (m *Manager) sourcePage(ctx context.Context, id model.ChapterID, index int) (*images.Image, error) {
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return nil, err
	}
	key, flight := m.chapterPageKey(ctx, c, index)
	for recheck := true; ; recheck = false {
		if im := m.cached(key); im != nil {
			m.prefetch(c, index)
			return im, nil
		}
		if m.afterCacheMiss != nil {
			m.afterCacheMiss()
		}
		// Kept: a reader who left still gets the page from the cache next
		// time. A call for this page, a prefetch say, may have stored it
		// and ended since the lookup above; the page is then read from the
		// cache rather than fetched again. Only once, so a cache entry
		// that cannot be read does not keep the page from the site.
		f, err := m.fetches.Do(ctx, flight, m.cache != nil, func(ctx context.Context) (fetched, error) {
			if recheck && m.cache != nil && m.cache.Has(key) {
				return fetched{cached: true}, nil
			}
			return m.fetchPage(ctx, c, index)
		})
		if err != nil {
			return nil, err
		}
		if !f.cached {
			m.prefetch(c, index)
			return images.FromBytes(f.contentType, f.data, f.at), nil
		}
	}
}

// fetchPage downloads one page. ctx is the call's context in m.fetches,
// not a request's: others may be waiting for the same page. The page is
// cached when a reader or prefetch kept the call; downloads alone do not
// fill the cache, or a long queue would evict what readers use.
func (m *Manager) fetchPage(ctx context.Context, c model.Chapter, index int) (fetched, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	start := m.listSeq.Load()
	what := fmt.Sprintf("page %d of chapter %d", index+1, c.ID)
	list, err := m.pageList(ctx, c, false, false)
	if err != nil {
		return fetched{}, err
	}
	for {
		if index >= len(list.pages) {
			return fetched{}, fmt.Errorf("%w: chapter %d has %d pages", model.ErrNotFound, c.ID, len(list.pages))
		}
		// Bind the cache key to the settings snapshot that produced list,
		// so a concurrent SetSettings cannot store one generation's page
		// under another generation's fingerprint.
		storeKey := pageKey(c, list.snap.hash, index)
		pg := list.pages[index]
		if pg.Text != nil {
			data, err := images.RenderTextPage(pg.Text.Title, pg.Text.Lines)
			if err != nil {
				return fetched{}, err
			}
			f := fetched{contentType: "image/png", data: data, at: time.Now()}
			if images.Kept(ctx) && m.settingsCurrent(list.snap.sourceID, list.snap.gen) {
				m.store(storeKey, f)
			}
			return f, nil
		}
		f, err := m.fetchImage(ctx, what, pg.URL, pg.Headers)
		if err == nil {
			if images.Kept(ctx) && m.settingsCurrent(list.snap.sourceID, list.snap.gen) {
				m.store(storeKey, f)
			}
			return f, nil
		}
		// Image URLs may have expired since the list was fetched: one
		// fetched before this call began is fetched again, once.
		if ctx.Err() != nil || list.seq > start {
			return fetched{}, err
		}
		if list, err = m.pageList(ctx, c, true, false); err != nil {
			return fetched{}, err
		}
	}
}

func (m *Manager) settingsCurrent(sourceID model.SourceID, gen uint64) bool {
	m.listMu.Lock()
	defer m.listMu.Unlock()
	return m.prefGen[sourceID] == gen
}

// pageList returns the chapter's pages, reusing a recent list unless
// fresh is set, and records the page count. The fetch is shared (see
// images.Flight for keep), so one caller giving up does not fail the
// others.
func (m *Manager) pageList(ctx context.Context, c model.Chapter, fresh, keep bool) (pageList, error) {
	mg, err := m.cfg.DB.Manga(ctx, c.MangaID)
	if err != nil {
		return pageList{}, err
	}
	snap := m.settingsSnap(ctx, mg.SourceID)
	m.listMu.Lock()
	l, ok := m.lists[c.ID]
	m.listMu.Unlock()
	if !fresh && ok && l.url == c.URL && l.snap == snap && time.Since(l.at) < pageListTTL {
		return l, nil
	}
	flightKey := fmt.Sprintf("%d/%s/%d", c.ID, c.URL, snap.gen)
	return m.listFlight.Do(ctx, flightKey, keep, func(ctx context.Context) (pageList, error) {
		ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		pages, info, sourceID, err := m.sourcePages(ctx, c)
		if err != nil {
			return pageList{}, err
		}
		if len(pages) == 0 {
			return pageList{}, fmt.Errorf("%w: the source lists no pages for chapter %d", model.ErrUnavailable, c.ID)
		}
		for i := range pages {
			if pages[i].Text != nil {
				continue
			}
			h := maps.Clone(info.ImageHeaders)
			if h == nil {
				h = map[string]string{}
			}
			maps.Copy(h, pages[i].Headers)
			pages[i].Headers = h
		}
		listSnap := snap
		if sourceID != snap.sourceID {
			listSnap = m.settingsSnap(ctx, sourceID)
		}
		l := pageList{snap: listSnap, url: c.URL, pages: pages, at: time.Now(), seq: m.listSeq.Add(1)}
		m.listMu.Lock()
		stale := m.prefGen[listSnap.sourceID] != listSnap.gen
		if !stale {
			var oldest model.ChapterID
			for k, old := range m.lists {
				if time.Since(old.at) >= pageListTTL {
					delete(m.lists, k)
				} else if oldest == 0 || old.at.Before(m.lists[oldest].at) {
					oldest = k
				}
			}
			if _, ok := m.lists[c.ID]; !ok && len(m.lists) >= maxPageLists {
				delete(m.lists, oldest)
			}
			m.lists[c.ID] = l
		}
		m.listMu.Unlock()
		if !stale {
			if err := m.cfg.DB.SetChapterPageCount(ctx, c.ID, len(pages)); err != nil {
				m.log.Warn("recording page count failed", "chapter", c.ID, "err", err)
			}
		}
		return l, nil
	})
}

// background runs fn on its own goroutine unless the manager is closing.
// Close waits for it.
func (m *Manager) background(fn func()) bool {
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.closing {
		return false
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fn()
	}()
	return true
}

// prefetch warms the cache with the pages after index, in the background
// and only while few prefetches run; it never delays the reader.
func (m *Manager) prefetch(c model.Chapter, index int) {
	if m.cache == nil {
		return
	}
	m.listMu.Lock()
	l, ok := m.lists[c.ID]
	m.listMu.Unlock()
	if !ok || l.url != c.URL {
		return
	}
	for j := index + 1; j <= index+prefetchAhead && j < len(l.pages); j++ {
		key, flight := pageKey(c, l.snap.hash, j), pageFlight(c, l.snap, j)
		if m.cache.Has(key) {
			continue
		}
		select {
		case m.prefetchSlots <- struct{}{}:
		default:
			return
		}
		started := m.background(func() {
			defer func() { <-m.prefetchSlots }()
			_, err := m.fetches.Do(m.ctx, flight, true, func(ctx context.Context) (fetched, error) {
				if m.cache.Has(key) { // stored by a reader's call that ended since
					return fetched{cached: true}, nil
				}
				return m.fetchPage(ctx, c, j)
			})
			if err != nil && m.ctx.Err() == nil {
				m.log.Debug("prefetch failed", "chapter", c.ID, "page", j, "err", err)
			}
		})
		if !started {
			<-m.prefetchSlots
			return
		}
	}
}

func (m *Manager) coverSourcePlugin(ctx context.Context, sourceID model.SourceID) (model.Source, store.PluginRecord, error) {
	if fn := m.sourcePlugin.Load(); fn != nil && *fn != nil {
		return (*fn)(ctx, sourceID)
	}
	return m.cfg.DB.SourcePlugin(ctx, sourceID)
}

func (m *Manager) coverSourceSettings(ctx context.Context, sourceID model.SourceID) (map[string]string, error) {
	if fn := m.sourceSettings.Load(); fn != nil && *fn != nil {
		return (*fn)(ctx, sourceID)
	}
	return m.cfg.DB.SourceSettings(ctx, sourceID)
}

// coverSnap returns the source's current generation, a persistent fingerprint
// of the plugin and settings serving it, and whether the identity is safe to
// use with the persistent disk cover cache. Because the fingerprint depends
// only on persisted plugin and settings state (never on the in-memory prefGen),
// cached covers survive process restarts while remaining isolated across plugin
// upgrades, uninstalls, and settings changes even if a stale fetch commits to
// disk after invalidation. Unexpected DB lookup failures return cacheable=false
// so transient errors never collide with the real no-plugin identity ("0").
func (m *Manager) coverSnap(ctx context.Context, sourceID model.SourceID) (settingsSnap, bool, error) {
	for {
		m.listMu.Lock()
		gen := m.prefGen[sourceID]
		h, ok := m.coverHash[sourceID]
		m.listMu.Unlock()
		if ok {
			return settingsSnap{sourceID: sourceID, gen: gen, hash: h}, true, nil
		}
		pref, err := m.loadSettingsSnap(ctx, sourceID, m.coverSourceSettings)
		if err != nil {
			if ctx.Err() != nil {
				return settingsSnap{}, false, ctx.Err()
			}
			m.log.Warn("cover settings lookup failed; bypassing cover cache", "source", sourceID, "err", err)
			return settingsSnap{sourceID: sourceID, gen: pref.gen}, false, nil
		}
		if pref.gen != gen {
			continue
		}
		var pluginPart string
		src, rec, err := m.coverSourcePlugin(ctx, sourceID)
		switch {
		case err == nil:
			pluginPart = rec.ID + "\x00" + src.Key + "\x00" + rec.SHA256
		case errors.Is(err, model.ErrUnavailable), errors.Is(err, model.ErrNotFound):
			// No plugin serves this source (e.g. imported manga or uninstalled plugin).
		default:
			if ctx.Err() != nil {
				return settingsSnap{}, false, ctx.Err()
			}
			m.log.Warn("cover identity lookup failed; bypassing cover cache", "source", sourceID, "err", err)
			return settingsSnap{sourceID: sourceID, gen: gen}, false, nil
		}
		if pluginPart == "" && pref.hash == "0" {
			h = "0"
		} else {
			sum := sha256.New()
			sum.Write([]byte(pluginPart))
			sum.Write([]byte{0})
			sum.Write([]byte(pref.hash))
			h = hex.EncodeToString(sum.Sum(nil)[:8])
		}
		m.listMu.Lock()
		if m.prefGen[sourceID] == gen {
			if got, prefOK := m.prefHash[sourceID]; !prefOK || got != pref.hash {
				m.listMu.Unlock()
				continue
			}
			m.coverHash[sourceID] = h
			m.listMu.Unlock()
			return settingsSnap{sourceID: sourceID, gen: gen, hash: h}, true, nil
		}
		m.listMu.Unlock()
	}
}

func coverKey(id model.MangaID, identity, thumbnail string) string {
	return fmt.Sprintf("cover/%d/%s/%s", id, identity, thumbnail)
}

// coverFlight names the shared fetch of a cover. A fetch begun before the
// source's plugin or settings changed may answer for the old state, so later
// readers must not join it, even when the persistent cover identity ends up
// the same.
func coverFlight(key string, gen uint64) string {
	return fmt.Sprintf("%s@%d", key, gen)
}

// Cover returns a manga's cover. Covers of sources without a plugin are
// still fetched, without source headers: imported manga keep theirs.
func (m *Manager) Cover(ctx context.Context, id model.MangaID) (*images.Image, error) {
	mg, err := m.cfg.DB.Manga(ctx, id)
	if err != nil {
		return nil, err
	}
	if mg.ThumbnailURL == "" {
		return nil, fmt.Errorf("%w: manga %d has no cover", model.ErrNotFound, id)
	}
	snap, cacheable, err := m.coverSnap(ctx, mg.SourceID)
	if err != nil {
		return nil, err
	}
	var key, flight string
	if cacheable {
		key = coverKey(id, snap.hash, mg.ThumbnailURL)
		if im := m.cached(key); im != nil {
			return im, nil
		}
		flight = coverFlight(key, snap.gen)
	} else {
		flight = fmt.Sprintf("cover-uncached/%d/%s@%d", id, mg.ThumbnailURL, snap.gen)
	}
	f, err := m.fetches.Do(ctx, flight, cacheable && m.cache != nil, func(ctx context.Context) (fetched, error) {
		ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		var header map[string]string
		if _, _, info, err := m.source(ctx, mg.SourceID); err == nil {
			header = info.ImageHeaders
		}
		f, err := m.fetchImage(ctx, fmt.Sprintf("cover of manga %d", id), mg.ThumbnailURL, header)
		if err == nil && cacheable && m.settingsCurrent(mg.SourceID, snap.gen) {
			if fn := m.beforeCoverStore.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
			m.store(key, f)
		}
		return f, err
	})
	if err != nil {
		return nil, err
	}
	return images.FromBytes(f.contentType, f.data, f.at), nil
}
