// Package sources installs source plugins and serves their sources:
// browsing, searching, refreshing manga and listing pages.
package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/chapternum"
	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/store"
)

type pluginRuntime interface {
	Load(context.Context, []byte) (*plugin.Plugin, error)
	PruneCache(map[string]struct{}) error
	ImageClient() *http.Client
}

type Config struct {
	DB      *store.DB
	Runtime pluginRuntime
	// Dir holds installed plugin modules.
	Dir string
	// HTTP fetches repository files. Repositories are added by an admin,
	// so these requests are not restricted like plugin requests.
	HTTP *http.Client
	// Images caches covers and pages; nil fetches them every time.
	Images *images.Cache
	// Downloads holds downloaded chapters; empty disables downloading.
	Downloads string
	// DownloadsAtOnce and UpdateSourcesAtOnce start the limits SetLimits
	// changes; zero means 3.
	DownloadsAtOnce     int
	UpdateSourcesAtOnce int
	// DownloadsMaxBytes starts the cap SetDownloadsMax changes; 0 for none.
	DownloadsMaxBytes int64
	// DownloadRetries are the waits before a failed download tries again,
	// one per retry; nil means 30 seconds, then 2 minutes.
	DownloadRetries []time.Duration
	// DiskFullRetry is the wait before a download that failed for a full
	// disk tries again; such a try is not counted against DownloadRetries.
	// Zero means 10 minutes.
	DiskFullRetry time.Duration
	// NewChapterDownloads picks which of the chapters a refresh found
	// (res.New) to download; nil downloads none.
	NewChapterDownloads func(ctx context.Context, manga model.MangaID, res store.SyncResult) ([]store.DownloadChoice, error)
	Log                 *slog.Logger
}

const (
	maxIndexSize  = 4 << 20
	maxModuleSize = 64 << 20
)

type Manager struct {
	cfg Config
	log *slog.Logger

	installMu sync.Mutex // serialises installs, updates and uninstalls
	filesMu   sync.RWMutex

	mu     sync.Mutex // guards loaded and cold
	loaded map[string]*plugin.Plugin
	cold   *coldLoad // at most one cold load across all plugin IDs

	// Images. ctx lives as long as the manager and bounds background
	// work, which wg tracks.
	ctx           context.Context
	cancel        context.CancelFunc
	bgMu          sync.Mutex
	closing       bool
	wg            sync.WaitGroup
	cache         *images.Cache
	images        *http.Client
	fetches       images.Flight[fetched]
	listFlight    images.Flight[pageList]
	listMu        sync.Mutex
	listSeq       atomic.Uint64
	lists         map[model.ChapterID]pageList
	prefHash      map[model.SourceID]string
	prefGen       map[model.SourceID]uint64
	prefetchSlots chan struct{}
	// afterCacheMiss, for tests, runs between a reader's cache lookup and
	// its fetch.
	afterCacheMiss func()

	dl            downloads
	updateSources atomic.Int64
	updatingMu    sync.Mutex
	updating      map[model.SourceID]chan struct{} // one library update per source at a time

	onChange atomic.Pointer[func([]model.MangaID)]
}

type coldLoad struct {
	id          string
	done        chan struct{}
	uninstalled bool  // guarded by Manager.mu
	err         error // published by closing done
}

// OnMangaChange sets the function told when shared manga changed: a
// refresh that changed a manga's details or chapters (its id), or an
// install that moved manga between sources (nil: any manga may have
// changed). It runs on the goroutine that made the change.
func (m *Manager) OnMangaChange(fn func([]model.MangaID)) { m.onChange.Store(&fn) }

func (m *Manager) mangaChanged(ids []model.MangaID) {
	if fn := m.onChange.Load(); fn != nil && *fn != nil {
		(*fn)(ids)
	}
}

func New(cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 2 * time.Minute}
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{cfg: cfg, log: cfg.Log, loaded: map[string]*plugin.Plugin{},
		ctx: ctx, cancel: cancel, cache: cfg.Images, images: cfg.Runtime.ImageClient(),
		lists: map[model.ChapterID]pageList{}, prefHash: map[model.SourceID]string{}, prefGen: map[model.SourceID]uint64{}, prefetchSlots: make(chan struct{}, 4), updating: map[model.SourceID]chan struct{}{},
		dl: downloads{dir: cfg.Downloads, syncDir: fsutil.SyncDir, createTemp: os.CreateTemp, settleRetry: retryAfter, wake: make(chan struct{}, 1), unremoved: map[string]int64{},
			activeGen: map[model.ChapterID]uint64{}, running: map[model.ChapterID]context.CancelFunc{}, runningSource: map[model.ChapterID]model.SourceID{}, progress: map[model.ChapterID][2]int{}}}
	m.fetches.Go, m.listFlight.Go = m.background, m.background
	m.fetches.Context, m.listFlight.Context = ctx, ctx
	m.fetches.MaxDetached, m.listFlight.MaxDetached = detachedFetches, detachedFetches
	m.fetches.DetachedTimeout, m.listFlight.DetachedTimeout = detachedFetchTimeout, detachedListTimeout
	m.SetLimits(cfg.DownloadsAtOnce, cfg.UpdateSourcesAtOnce)
	m.dl.maxBytes.Store(cfg.DownloadsMaxBytes)
	if m.dl.dir != "" {
		if err := m.startDownloads(); err != nil {
			m.Close()
			return nil, fmt.Errorf("downloads: %w", err)
		}
	}
	m.prunePluginCache(m.ctx)
	m.background(m.backfillIcons)
	return m, nil
}

// backfillIcons records the icons of plugins installed before Shiki kept
// them. It loads each such module once; later installs record the icon.
func (m *Manager) backfillIcons() {
	recs, err := m.cfg.DB.IconUnknown(m.ctx)
	if err != nil {
		m.log.Warn("could not list plugins without a recorded icon", "err", err)
		return
	}
	for _, rec := range recs {
		p, err := m.pluginFor(m.ctx, rec.ID)
		if err == nil {
			err = m.cfg.DB.BackfillIcon(m.ctx, rec.ID, rec.SHA256, p.Manifest().Icon)
		}
		if err != nil && m.ctx.Err() == nil {
			m.log.Warn("could not record a plugin's icon", "plugin", rec.ID, "err", err)
		}
	}
}

// RepoIcon returns the icon a repository lists for a plugin, which need
// not be installed. Icons are fetched once and kept in the image cache.
func (m *Manager) RepoIcon(ctx context.Context, repoID int64, pluginID string) (*images.Image, error) {
	repo, err := m.cfg.DB.Repo(ctx, repoID)
	if err != nil {
		return nil, err
	}
	e, ok := StoredIndex(repo).Entry(pluginID)
	if !ok || e.Icon == nil {
		return nil, fmt.Errorf("%w: repository %s lists no icon for %s", model.ErrNotFound, repo.Name, pluginID)
	}
	key := "repo-icon/" + e.Icon.SHA256
	if im := m.cached(key); im != nil {
		return im, nil
	}
	u, err := resolve(repo.URL, e.Icon.URL)
	if err != nil {
		return nil, err
	}
	client, err := repoClient(m.cfg.HTTP, repo.URL)
	if err != nil {
		return nil, err
	}
	f, err := m.fetches.Do(ctx, key, m.cache != nil, func(ctx context.Context) (fetched, error) {
		ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		b, err := fetch(ctx, client, u, plugin.MaxIconSize)
		if err != nil {
			return fetched{}, err
		}
		if digest(b) != e.Icon.SHA256 {
			return fetched{}, &FetchError{URL: u, Err: errors.New("icon does not match the signed index")}
		}
		typ := plugin.IconType(b)
		if typ == "" {
			return fetched{}, &FetchError{URL: u, Err: errors.New("icon is not a PNG, JPEG or WebP")}
		}
		f := fetched{contentType: typ, data: b, at: time.Now()}
		m.store(key, f)
		return f, nil
	})
	if err != nil {
		return nil, err
	}
	return images.FromBytes(f.contentType, f.data, f.at), nil
}

// Close stops background work and unloads every plugin. The runtime and
// the image cache belong to the caller.
func (m *Manager) Close() {
	m.bgMu.Lock()
	m.closing = true
	m.bgMu.Unlock()
	m.cancel()
	m.wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.loaded {
		p.Close()
		delete(m.loaded, id)
	}
}

func (m *Manager) modulePath(id, sum string) string {
	return filepath.Join(m.cfg.Dir, plugin.ModuleFilename(id, sum))
}

// PinPluginFiles keeps all module versions available while a backup copies
// the ones named in its database snapshot. New modules can still be installed.
func (m *Manager) PinPluginFiles() func() {
	m.filesMu.RLock()
	return m.filesMu.RUnlock
}

func (m *Manager) removePluginFile(id, sum string) {
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	if err := os.Remove(m.modulePath(id, sum)); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Warn("could not remove plugin module", "plugin", id, "err", err)
	}
}

func (m *Manager) readModule(id, sum string) ([]byte, error) {
	// Windows cannot delete the module while ReadFile has it open.
	m.filesMu.RLock()
	b, err := os.ReadFile(m.modulePath(id, sum))
	m.filesMu.RUnlock()
	if err != nil {
		// Its error, which names the file, goes to the log only.
		m.log.Error("plugin module unreadable", "plugin", id, "err", err)
		return nil, fmt.Errorf("%w: plugin %s: module file unreadable; install the same version again to repair it", model.ErrUnavailable, id)
	}
	if digest(b) != sum {
		return nil, fmt.Errorf("%w: plugin %s: module file does not match the installed plugin; install the same version again to repair it", model.ErrUnavailable, id)
	}
	return b, nil
}

// moduleIntact reports whether the module file is what a backup accepts: a
// regular file with the registered bytes.
func (m *Manager) moduleIntact(id, sum string) bool {
	info, err := os.Lstat(m.modulePath(id, sum))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	_, err = m.readModule(id, sum)
	return err == nil
}

// repairModule puts back the file of an installed plugin. The caller has
// checked that wasm hashes to sum, the registered hash, so the registration
// stands, including which repository the plugin is bound to, and a copy
// already loaded stays in use.
func (m *Manager) repairModule(id, sum string, wasm []byte) error {
	// Windows cannot replace the file while a reader or a backup has it open.
	m.filesMu.Lock()
	defer m.filesMu.Unlock()
	return fsutil.WriteFileAtomic(m.modulePath(id, sum), wasm, 0o600)
}

func (m *Manager) moduleLoader(id, sum string) func() ([]byte, error) {
	return func() ([]byte, error) {
		return m.readModule(id, sum)
	}
}

func (m *Manager) prunePluginCache(ctx context.Context) {
	hashes, err := m.cfg.DB.PluginHashes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not list installed plugins for cache pruning", "err", err)
		}
		return
	}
	active := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		active[h] = struct{}{}
	}
	if err := m.cfg.Runtime.PruneCache(active); err != nil {
		m.log.Warn("could not prune plugin compilation cache", "err", err)
	}
}

// pluginFor returns the loaded plugin, loading it from its file on first
// use. A module that no longer matches its recorded hash is refused.
func (m *Manager) pluginFor(ctx context.Context, id string) (*plugin.Plugin, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if m.ctx.Err() != nil {
			return nil, plugin.ErrClosed
		}
		m.mu.Lock()
		if p := m.loaded[id]; p != nil {
			m.mu.Unlock()
			return p, nil
		}
		load := m.cold
		if load == nil {
			load = &coldLoad{id: id, done: make(chan struct{})}
			if !m.background(func() { m.runColdLoad(load) }) {
				m.mu.Unlock()
				return nil, plugin.ErrClosed
			}
			m.cold = load
		}
		m.mu.Unlock()
		select {
		case <-load.done:
			if load.id == id && load.err != nil {
				return nil, load.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.ctx.Done():
			return nil, plugin.ErrClosed
		}
	}
}

func (m *Manager) runColdLoad(load *coldLoad) {
	// Request cancellation releases the waiter. The shared load belongs to the
	// manager, whose Close waits for it before the caller closes the runtime.
	p, err := m.loadPlugin(m.ctx, load.id)
	m.mu.Lock()
	if !load.uninstalled && m.loaded[load.id] == nil && m.ctx.Err() == nil {
		load.err = err
		if p != nil {
			m.loaded[load.id] = p
			p = nil
		}
	}
	m.cold = nil
	close(load.done)
	m.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

func (m *Manager) loadPlugin(ctx context.Context, id string) (*plugin.Plugin, error) {
	rec, err := m.cfg.DB.Plugin(ctx, id)
	if err != nil {
		return nil, err
	}
	b, err := m.readModule(rec.ID, rec.SHA256)
	if err != nil {
		return nil, err
	}
	p, err := m.cfg.Runtime.Load(ctx, b)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin %s: %v", model.ErrUnavailable, id, err)
	}
	if man := p.Manifest(); man.ID != rec.ID || man.Version != rec.Version {
		p.Close()
		return nil, fmt.Errorf("%w: plugin %s: module reports %s %s", model.ErrUnavailable, id, man.ID, man.Version)
	}
	p.SetLoader(m.moduleLoader(rec.ID, rec.SHA256))
	return p, nil
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Installed reports an install or update.
type Installed struct {
	Manifest plugin.Manifest
	store.InstallResult
}

// InstallFile installs or updates a plugin from a module the admin
// uploaded. It cannot replace a plugin installed from a repository, but like
// every install it repairs a damaged module file when given the same bytes.
func (m *Manager) InstallFile(ctx context.Context, wasm []byte) (Installed, error) {
	return m.install(ctx, 0, wasm, nil)
}

// InstallFromRepo installs a plugin, or updates it to the version the
// repository's current index lists.
func (m *Manager) InstallFromRepo(ctx context.Context, repoID int64, pluginID string) (Installed, error) {
	repo, ix, err := m.RefreshRepo(ctx, repoID)
	if err != nil {
		return Installed{}, err
	}
	e, ok := ix.Entry(pluginID)
	if !ok {
		return Installed{}, fmt.Errorf("%w: repository %s has no plugin %s", model.ErrNotFound, repo.Name, pluginID)
	}
	u, err := resolve(repo.URL, e.URL)
	if err != nil {
		return Installed{}, err
	}
	client, err := repoClient(m.cfg.HTTP, repo.URL)
	if err != nil {
		return Installed{}, err
	}
	wasm, err := fetch(ctx, client, u, maxModuleSize)
	if err != nil {
		return Installed{}, err
	}
	return m.install(ctx, repo.ID, wasm, &e)
}

// UpdatePlugin updates a repository plugin to the latest listed version.
func (m *Manager) UpdatePlugin(ctx context.Context, id string) (Installed, error) {
	rec, err := m.cfg.DB.Plugin(ctx, id)
	if err != nil {
		return Installed{}, err
	}
	if rec.RepoID == 0 {
		return Installed{}, fmt.Errorf("%w: plugin %s was installed from a file; upload the new version", model.ErrInvalid, id)
	}
	return m.InstallFromRepo(ctx, rec.RepoID, id)
}

func (m *Manager) install(ctx context.Context, repoID int64, wasm []byte, want *IndexEntry) (Installed, error) {
	m.installMu.Lock()
	defer m.installMu.Unlock()
	sum := digest(wasm)
	if want != nil && sum != want.SHA256 {
		return Installed{}, fmt.Errorf("%w: downloaded module of %s does not match the signed index", model.ErrInvalid, want.ID)
	}
	p, err := m.cfg.Runtime.Load(ctx, wasm)
	if err != nil {
		return Installed{}, fmt.Errorf("%w: %v", model.ErrInvalid, err)
	}
	man := p.Manifest()
	keep := false
	defer func() {
		if !keep {
			p.Close()
			m.prunePluginCache(m.ctx)
		}
	}()
	if want != nil && (man.ID != want.ID || man.Version != want.Version) {
		return Installed{}, fmt.Errorf("%w: module is %s %s, index lists %s %s", model.ErrInvalid, man.ID, man.Version, want.ID, want.Version)
	}
	old, err := m.cfg.DB.Plugin(ctx, man.ID)
	installed := err == nil
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return Installed{}, err
	}
	// Ahead of the rules for new modules: this one is already registered,
	// perhaps from before one of them.
	if installed && old.SHA256 == sum && old.Version == man.Version && !m.moduleIntact(old.ID, sum) {
		if err := m.repairModule(old.ID, sum, wasm); err != nil {
			return Installed{}, err
		}
		m.log.Info("plugin module repaired", "plugin", old.ID, "version", old.Version)
		return Installed{Manifest: man, InstallResult: store.InstallResult{Record: old}}, nil
	}
	if err := man.ValidateLangs(); err != nil {
		return Installed{}, fmt.Errorf("%w: plugin manifest: %v", model.ErrInvalid, err)
	}
	var priorSecrets map[string]map[string]struct{}
	if installed {
		// Only ever forward, so a replayed old index cannot roll back.
		ov, _ := plugin.ParseVersion(old.Version)
		nv, _ := plugin.ParseVersion(man.Version)
		if nv.Compare(ov) <= 0 {
			return Installed{}, fmt.Errorf("%w: %s %s is not newer than installed %s", model.ErrConflict, man.ID, man.Version, old.Version)
		}
		oldMan, err := Manifest(old)
		if err != nil {
			return Installed{}, fmt.Errorf("stored manifest of %s: %w", old.ID, err)
		}
		priorSecrets = priorSecretPreferences(oldMan, man)
	}
	path := m.modulePath(man.ID, sum)
	reusesModule := old.SHA256 == sum
	if old.SHA256 != "" && !reusesModule && path == m.modulePath(old.ID, old.SHA256) {
		return Installed{}, fmt.Errorf("%w: %s has a module filename collision", model.ErrConflict, man.ID)
	}
	stored := man
	stored.Icon = nil
	// Without HTML escaping each '<' in a manifest takes one byte in the
	// database instead of six, so what is stored and parsed on every source
	// listing stays near the size the plugin's reply was held to.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(stored); err != nil {
		return Installed{}, err
	}
	rec := store.PluginRecord{ID: man.ID, RepoID: repoID, Version: man.Version, SHA256: sum,
		Manifest: bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), Icon: man.Icon}
	if err := rec.CheckManifestSize(); err != nil {
		return Installed{}, err
	}
	if err := fsutil.WriteFileAtomic(path, wasm, 0o600); err != nil {
		return Installed{}, err
	}
	var srcs []store.PluginSource
	for _, s := range man.Sources {
		prior := priorSecrets[s.Key]
		prefFields := plugin.ValueFields(s.Preferences)
		prefKeys := make([]string, 0, len(prefFields))
		for _, f := range prefFields {
			if f.Type != plugin.FieldSecret {
				if _, downgraded := prior[f.Key]; downgraded {
					continue
				}
			}
			prefKeys = append(prefKeys, f.Key)
		}
		src := store.PluginSource{
			Key:            s.Key,
			Name:           s.Name,
			Lang:           s.Lang,
			NSFW:           s.NSFW,
			ContentRating:  s.ContentRating,
			MihonIDs:       s.MihonIDs,
			PreferenceKeys: prefKeys,
		}
		for _, a := range s.MihonImportAliases {
			src.MihonImportAliases = append(src.MihonImportAliases, store.MihonImportAlias{ID: a.ID, ChapterURLRule: a.ChapterURLRule})
		}
		srcs = append(srcs, src)
	}
	var res store.InstallResult
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		res, err = m.cfg.DB.InstallPlugin(ctx, rec, srcs)
		if err == nil {
			m.applyDownloadsAffectedLocked(res.AffectedDownloads, res.SourceRemaps)
		}
	}()
	if err != nil {
		if !reusesModule {
			os.Remove(path)
		}
		return Installed{}, err
	}
	keep = true
	p.SetLoader(m.moduleLoader(man.ID, sum))
	m.mu.Lock()
	prev := m.loaded[man.ID]
	m.loaded[man.ID] = p
	m.mu.Unlock()
	m.invalidatePageLists(res.AffectedSources...)
	m.notifyDownloadsAffected(res.AffectedDownloads, res.SourceRemaps)
	if prev != nil {
		prev.Close()
	}
	if old.SHA256 != "" && old.SHA256 != sum {
		m.removePluginFile(old.ID, old.SHA256)
	}
	m.prunePluginCache(m.ctx)
	m.log.Info("plugin installed", "plugin", man.ID, "version", man.Version, "moved_manga", res.MovedManga)
	if res.MovedManga > 0 || res.MergedManga > 0 {
		m.mangaChanged(nil)
	}
	return Installed{Manifest: man, InstallResult: res}, nil
}

// Uninstall removes a plugin and its module. Its sources and manga stay.
func (m *Manager) Uninstall(ctx context.Context, id string) error {
	m.installMu.Lock()
	defer m.installMu.Unlock()
	rec, err := m.cfg.DB.Plugin(ctx, id)
	if err != nil {
		return err
	}
	srcs, err := m.cfg.DB.Sources(ctx)
	if err != nil {
		return err
	}
	var affected []model.SourceID
	for _, s := range srcs {
		if s.PluginID == id {
			affected = append(affected, s.ID)
		}
	}
	if err := m.cfg.DB.UninstallPlugin(ctx, id); err != nil {
		return err
	}
	m.mu.Lock()
	p := m.loaded[id]
	delete(m.loaded, id)
	if m.cold != nil && m.cold.id == id {
		m.cold.uninstalled = true
	}
	m.mu.Unlock()
	m.invalidatePageLists(affected...)
	if p != nil {
		p.Close()
	}
	m.removePluginFile(rec.ID, rec.SHA256)
	m.prunePluginCache(m.ctx)
	return nil
}

// StoredIndex parses the last verified index of a repository. A build
// before icons stored indexes without checking their icon entries, so
// malformed ones are dropped here.
func StoredIndex(r store.Repo) Index {
	var ix Index
	if len(r.Index) > 0 {
		_ = json.Unmarshal(r.Index, &ix)
	}
	for i, e := range ix.Plugins {
		if e.Icon != nil && (e.Icon.URL == "" || !isSHA256(e.Icon.SHA256)) {
			ix.Plugins[i].Icon = nil
		}
	}
	ix.normalizeRatings()
	ix.normalizeLangs()
	return ix
}

// FetchError is a failed repository download.
type FetchError struct {
	URL string
	Err error
}

func (e *FetchError) Error() string {
	return fmt.Sprintf("fetch %s: %s", redactURL(e.URL), fetchErrReason(e.Err))
}
func (e *FetchError) Unwrap() error { return e.Err }

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func fetchErrReason(err error) string {
	if err == nil {
		return "failed"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "host lookup failed"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			return "request timed out"
		}
		return "connection failed"
	}
	return err.Error()
}

func fetch(ctx context.Context, c *http.Client, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &FetchError{URL: u, Err: err}
	}
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && ue.Err != nil {
			err = ue.Err
		}
		return nil, &FetchError{URL: u, Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &FetchError{URL: u, Err: fmt.Errorf("HTTP %d", resp.StatusCode)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &FetchError{URL: u, Err: err}
	}
	if int64(len(b)) > limit {
		return nil, &FetchError{URL: u, Err: fmt.Errorf("larger than %d bytes", limit)}
	}
	return b, nil
}

func isHTTPOrigin(u *url.URL) bool {
	if u == nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func sameOrigin(a, b *url.URL) bool {
	if !isHTTPOrigin(a) || !isHTTPOrigin(b) {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func resolve(base, ref string) (string, error) {
	b, err := url.Parse(base)
	if err != nil || !isHTTPOrigin(b) {
		return "", fmt.Errorf("%w: repository URL must be http(s)", model.ErrInvalid)
	}
	r, err := parseRelativeRef(ref)
	if err != nil {
		return "", err
	}
	u := b.ResolveReference(r)
	if !sameOrigin(b, u) {
		return "", fmt.Errorf("%w: URL must stay on the repository origin", model.ErrInvalid)
	}
	return u.String(), nil
}

// Manifest returns the stored manifest of an installed plugin.
func Manifest(rec store.PluginRecord) (plugin.Manifest, error) {
	var man plugin.Manifest
	err := json.Unmarshal(rec.Manifest, &man)
	man.NormalizeRatings()
	man.NormalizeLangs()
	return man, err
}

// Describe returns what the installed plugin declares about each served
// source, by source key, without loading any module.
func (m *Manager) Describe(ctx context.Context) (map[string]plugin.SourceInfo, error) {
	recs, err := m.cfg.DB.Plugins(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]plugin.SourceInfo{}
	for _, rec := range recs {
		man, err := Manifest(rec)
		if err != nil {
			m.log.Warn("stored plugin manifest unreadable", "plugin", rec.ID, "err", err)
			continue
		}
		for _, s := range man.Sources {
			out[s.Key] = s
		}
	}
	return out, nil
}

// source resolves a source to the plugin serving it.
func (m *Manager) source(ctx context.Context, id model.SourceID) (model.Source, *plugin.Plugin, plugin.SourceInfo, error) {
	src, err := m.cfg.DB.Source(ctx, id)
	if err != nil {
		return src, nil, plugin.SourceInfo{}, err
	}
	if src.PluginID == "" {
		return src, nil, plugin.SourceInfo{}, fmt.Errorf("%w: no installed plugin serves %s", model.ErrUnavailable, src.Name)
	}
	p, err := m.pluginFor(ctx, src.PluginID)
	if err != nil {
		return src, nil, plugin.SourceInfo{}, err
	}
	for _, s := range p.Manifest().Sources {
		if s.Key == src.Key {
			return src, p, s, nil
		}
	}
	return src, nil, plugin.SourceInfo{}, fmt.Errorf("%w: plugin %s no longer serves %s", model.ErrUnavailable, src.PluginID, src.Key)
}

const maxSourceRetries = 3

// withSource runs call with the plugin serving a source. An install or
// uninstall closes the plugin it replaces, and calls into that one from then
// on return plugin.ErrClosed without having run; call then starts over with
// what serves the source now.
func (m *Manager) withSource(ctx context.Context, id model.SourceID, call func(model.Source, *plugin.Plugin, plugin.SourceInfo) error) error {
	return m.withSourceBy(ctx, id, nil, call)
}

// withMangaSource is like withSource for manga-scoped operations, re-resolving
// the manga's authoritative SourceID from the store before retrying so a
// sourceKey-renaming upgrade that remapped manga.source_id via MihonIDs does
// not fail with model.ErrNotFound on the deleted source ID.
func (m *Manager) withMangaSource(ctx context.Context, mangaID model.MangaID, initial model.SourceID, call func(model.Source, *plugin.Plugin, plugin.SourceInfo) error) error {
	return m.withSourceBy(ctx, initial, func(ctx context.Context) (model.SourceID, error) {
		mg, err := m.cfg.DB.Manga(ctx, mangaID)
		if err != nil {
			return 0, err
		}
		return mg.SourceID, nil
	}, call)
}

func (m *Manager) withSourceBy(ctx context.Context, id model.SourceID, resolve func(context.Context) (model.SourceID, error), call func(model.Source, *plugin.Plugin, plugin.SourceInfo) error) error {
	var closed *plugin.Plugin
	for retries := 0; ; retries++ {
		src, p, info, err := m.source(ctx, id)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) && resolve != nil && retries < maxSourceRetries {
				nextID, rerr := resolve(ctx)
				if rerr != nil {
					return rerr
				}
				if nextID != id {
					id = nextID
					continue
				}
			}
			return err
		}
		// The same plugin again was not replaced: the runtime is closing.
		if err = call(src, p, info); !errors.Is(err, plugin.ErrClosed) || p == closed || retries >= maxSourceRetries {
			return err
		}
		closed = p
		if resolve != nil {
			id, err = resolve(ctx)
			if err != nil {
				return err
			}
		}
	}
}

type Listing string

const (
	Popular Listing = "popular"
	Latest  Listing = "latest"
	Search  Listing = "search"
)

type BrowseRequest struct {
	Listing Listing
	Page    int // from 1
	Query   string
	Filters map[string]string
}

// Browse lists manga of a source and stores them, returning stored rows.
func (m *Manager) Browse(ctx context.Context, id model.SourceID, req BrowseRequest) ([]model.Manga, bool, error) {
	if req.Page < 1 {
		return nil, false, fmt.Errorf("%w: page starts at 1", model.ErrInvalid)
	}
	var page plugin.MangaPage
	err := m.withSource(ctx, id, func(src model.Source, p *plugin.Plugin, info plugin.SourceInfo) (err error) {
		page, err = m.browse(ctx, src, p, info, req)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	infos := make([]model.MangaInfo, 0, len(page.Manga))
	for _, pm := range page.Manga {
		infos = append(infos, mangaInfo(pm))
	}
	out, err := m.cfg.DB.AddBrowsedManga(ctx, id, infos)
	return out, page.HasNext, err
}

func (m *Manager) browse(ctx context.Context, src model.Source, p *plugin.Plugin, info plugin.SourceInfo, req BrowseRequest) (plugin.MangaPage, error) {
	prefs, err := m.cfg.DB.SourceSettings(ctx, src.ID)
	if err != nil {
		return plugin.MangaPage{}, err
	}
	switch req.Listing {
	case Popular:
		return p.Popular(ctx, src.Key, prefs, req.Page)
	case Latest:
		if !info.HasLatest {
			return plugin.MangaPage{}, fmt.Errorf("%w: %s has no latest listing", model.ErrInvalid, src.Name)
		}
		return p.Latest(ctx, src.Key, prefs, req.Page)
	case Search:
		if err := checkValues(info.Filters, req.Filters); err != nil {
			return plugin.MangaPage{}, err
		}
		return p.Search(ctx, src.Key, prefs, plugin.SearchQuery{Query: req.Query, Page: req.Page,
			Filters: plugin.WithDefaults(info.Filters, req.Filters)})
	}
	return plugin.MangaPage{}, fmt.Errorf("%w: unknown listing %q", model.ErrInvalid, req.Listing)
}

func mangaInfo(pm plugin.Manga) model.MangaInfo {
	return model.MangaInfo{URL: pm.URL, Title: pm.Title, Author: pm.Author, Artist: pm.Artist, Description: pm.Description,
		Genres: pm.Genres, Status: model.MangaStatus(pm.Status), ThumbnailURL: pm.ThumbnailURL, WebURL: webURL(pm.WebURL)}
}

// webURL keeps a plugin's web URL only if it is safe for a client to open
// in a browser: an absolute http or https URL with a host.
func webURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || len(s) > 2048 || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return u.String()
}

func checkValues(fields []plugin.Field, values map[string]string) error {
	for k, v := range values {
		f, ok := findField(fields, k)
		if !ok {
			return fmt.Errorf("%w: unknown filter %q", model.ErrInvalid, k)
		}
		if !f.ValidValue(v) {
			return fmt.Errorf("%w: invalid value for filter %q", model.ErrInvalid, k)
		}
	}
	return nil
}

// findField finds the field of a key that takes a value, in a group or not.
func findField(fields []plugin.Field, key string) (plugin.Field, bool) {
	for _, f := range plugin.ValueFields(fields) {
		if f.Key == key {
			return f, true
		}
	}
	return plugin.Field{}, false
}

// Refresh fetches a manga's details and chapter list from its source and
// merges them into the catalog. Refreshes of one source's manga take turns,
// whether alone or in library updates.
func (m *Manager) Refresh(ctx context.Context, id model.MangaID) (store.SyncResult, error) {
	manga, err := m.cfg.DB.Manga(ctx, id)
	if err != nil {
		return store.SyncResult{}, err
	}
	res, synced, err := m.refresh(ctx, manga)
	if !synced {
		return res, err
	}
	if err == nil {
		m.notifyDownloadsAffected(res.AffectedDownloads, nil)
		m.downloadNew(ctx, id, res)
	}
	// The details are stored even when the chapter list is refused.
	after, aerr := m.cfg.DB.Manga(ctx, id)
	if (err == nil && res.Changed()) || aerr != nil || !reflect.DeepEqual(after.MangaInfo, manga.MangaInfo) {
		m.mangaChanged([]model.MangaID{id})
	}
	return res, err
}

// refresh is Refresh's turn at the source: fetching and storing. synced
// reports whether it got as far as storing the chapter list, refused or
// not. The source lock follows the manga's authoritative SourceID across
// sourceKey-renaming upgrades: any held lock is released before acquiring a
// different source's lock, and the DB mapping is re-verified after acquiring.
func (m *Manager) refresh(ctx context.Context, manga model.Manga) (res store.SyncResult, synced bool, err error) {
	var (
		lockedID   model.SourceID
		unlock     func()
		closed     *plugin.Plugin
		sourceInfo plugin.SourceInfo
		d          plugin.Manga
		chs        []plugin.Chapter
	)
	// What follows refresh in Refresh only reads and queues; the next manga
	// of the source need not wait for it.
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	for retries := 0; ; retries++ {
		if unlock == nil || lockedID != manga.SourceID {
			if unlock != nil {
				unlock()
				unlock = nil
			}
			targetID := manga.SourceID
			u, ok := m.lockSource(ctx, targetID)
			if !ok {
				return res, false, ctx.Err()
			}
			lockedID = targetID
			unlock = u
			current, merr := m.cfg.DB.Manga(ctx, manga.ID)
			if merr != nil {
				return res, false, merr
			}
			manga = current
			if manga.SourceID != lockedID {
				if retries >= maxSourceRetries {
					return res, false, fmt.Errorf("%w: manga %d source changed during refresh", model.ErrUnavailable, manga.ID)
				}
				continue
			}
		}

		src, p, info, serr := m.source(ctx, lockedID)
		if serr != nil {
			if errors.Is(serr, model.ErrNotFound) && retries < maxSourceRetries {
				current, merr := m.cfg.DB.Manga(ctx, manga.ID)
				if merr != nil {
					return res, false, merr
				}
				if current.SourceID != lockedID {
					manga = current
					continue
				}
			}
			return res, false, serr
		}

		sourceInfo = info
		var prefs map[string]string
		if prefs, err = m.cfg.DB.SourceSettings(ctx, src.ID); err == nil {
			if d, err = p.Details(ctx, src.Key, prefs, manga.URL); err == nil {
				chs, err = p.Chapters(ctx, src.Key, prefs, manga.URL)
			}
		}
		if err == nil {
			break
		}
		// The same plugin again was not replaced: the runtime is closing.
		if !errors.Is(err, plugin.ErrClosed) || p == closed || retries >= maxSourceRetries {
			return res, false, err
		}
		closed = p
		current, merr := m.cfg.DB.Manga(ctx, manga.ID)
		if merr != nil {
			return res, false, merr
		}
		manga = current
	}
	info := mangaInfo(d)
	if err := m.cfg.DB.UpdateMangaDetails(ctx, manga.ID, info); err != nil {
		return res, false, err
	}
	title := info.Title
	if title == "" {
		title = manga.Title
	}
	names, given := make([]string, len(chs)), make([]float64, len(chs))
	for i, c := range chs {
		names[i], given[i] = c.Name, -1
		if c.Number != nil && *c.Number >= 0 {
			given[i] = *c.Number
		}
	}
	// Sources list newest first, as ParseList wants.
	numbers := chapternum.ParseList(title, names, given)
	list := make([]model.ChapterInfo, len(chs))
	for i, c := range chs {
		list[i] = model.ChapterInfo{URL: c.URL, Name: c.Name, Scanlator: c.Scanlator, Number: numbers[i], SourceOrder: i, UploadedAt: c.UploadedAt}
	}
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		if len(sourceInfo.MihonImportAliases) > 0 {
			res, err = m.cfg.DB.SyncChaptersByURL(ctx, manga.ID, list)
		} else {
			res, err = m.cfg.DB.SyncChapters(ctx, manga.ID, list)
		}
		if err == nil {
			m.applyDownloadsAffectedLocked(res.AffectedDownloads, nil)
		}
	}()
	return res, true, err
}

// downloadNew queues the new chapters NewChapterDownloads picks. A chapter
// is new only in the refresh that found it, so this goes on when the
// caller gives up, and its failures only reach the log.
func (m *Manager) downloadNew(ctx context.Context, manga model.MangaID, res store.SyncResult) {
	if m.cfg.NewChapterDownloads == nil || m.downloadsEnabled() != nil || len(res.New) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	choices, err := m.cfg.NewChapterDownloads(ctx, manga, res)
	if err == nil && len(choices) > 0 {
		var n int
		n, err = m.cfg.DB.EnqueueAutomatic(ctx, choices)
		if err == nil && n > 0 {
			m.queueChanged()
		}
	}
	if err != nil {
		m.log.Warn("queueing new chapters failed", "manga", manga, "err", err)
	}
}

// Pages asks the source for a chapter's pages. They are not stored: image
// URLs of many sites expire.
func (m *Manager) sourcePages(ctx context.Context, c model.Chapter) ([]plugin.Page, plugin.SourceInfo, model.SourceID, error) {
	manga, err := m.cfg.DB.Manga(ctx, c.MangaID)
	if err != nil {
		return nil, plugin.SourceInfo{}, 0, err
	}
	var pages []plugin.Page
	var served plugin.SourceInfo
	servedID := manga.SourceID
	err = m.withMangaSource(ctx, c.MangaID, manga.SourceID, func(src model.Source, p *plugin.Plugin, info plugin.SourceInfo) error {
		served = info
		servedID = src.ID
		prefs, err := m.cfg.DB.SourceSettings(ctx, src.ID)
		if err != nil {
			return err
		}
		pages, err = p.Pages(ctx, src.Key, prefs, c.URL)
		return err
	})
	return pages, served, servedID, err
}

// Setting is one preference of a source as an admin sees it. Secret values
// are never returned; Set tells whether one is stored.
type Setting struct {
	plugin.Field
	Value string
	Set   bool
}

// Settings returns a source's preferences with their current values.
func (m *Manager) Settings(ctx context.Context, id model.SourceID) ([]Setting, error) {
	info, err := m.declared(ctx, id)
	if err != nil {
		return nil, err
	}
	stored, err := m.cfg.DB.SourceSettings(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]Setting, 0, len(info.Preferences))
	for _, f := range info.Preferences {
		v, set := stored[f.Key]
		if !set || !f.ValidValue(v) {
			v, set = f.Default, false
		}
		if f.Type == plugin.FieldSecret {
			v = ""
		}
		out = append(out, Setting{Field: f, Value: v, Set: set})
	}
	return out, nil
}

// SetSettings changes preference values: a nil value resets a key to its
// default. Keys not mentioned keep their values.
func (m *Manager) SetSettings(ctx context.Context, id model.SourceID, patch map[string]*string) error {
	return m.patchSettings(ctx, id, patch, func(src model.Source, rec store.PluginRecord) error {
		info, err := declaredSource(src, rec)
		if err != nil {
			return err
		}
		for k, v := range patch {
			f, ok := findField(info.Preferences, k)
			if !ok {
				return fmt.Errorf("%w: unknown preference %q", model.ErrInvalid, k)
			}
			if v != nil && !f.ValidValue(*v) {
				return fmt.Errorf("%w: invalid value for preference %q", model.ErrInvalid, k)
			}
		}
		return nil
	})
}

func (m *Manager) patchSettings(ctx context.Context, id model.SourceID, patch map[string]*string, validate func(model.Source, store.PluginRecord) error) error {
	err := m.cfg.DB.PatchSourceSettings(ctx, id, patch, validate)
	if err == nil {
		m.invalidatePageLists(id)
	}
	return err
}

func (m *Manager) invalidatePageLists(sourceIDs ...model.SourceID) {
	if len(sourceIDs) == 0 {
		return
	}
	m.listMu.Lock()
	for _, sourceID := range sourceIDs {
		for k, l := range m.lists {
			if l.snap.sourceID == sourceID {
				delete(m.lists, k)
			}
		}
		delete(m.prefHash, sourceID)
		m.prefGen[sourceID]++
	}
	m.listMu.Unlock()
}

// Login logs a source in to its site with the values of its login form and
// stores the secret preferences the plugin gets for them, such as a token.
// The form itself is handed to the plugin and forgotten.
func (m *Manager) Login(ctx context.Context, id model.SourceID, form map[string]string) error {
	var keep map[string]string
	err := m.withSource(ctx, id, func(src model.Source, p *plugin.Plugin, info plugin.SourceInfo) (err error) {
		keep, err = m.login(ctx, src, p, info, form)
		return err
	})
	if err != nil {
		return err
	}
	patch := make(map[string]*string, len(keep))
	for k, v := range keep {
		patch[k] = &v
	}
	return m.patchSettings(ctx, id, patch, func(src model.Source, rec store.PluginRecord) error {
		info, err := declaredSource(src, rec)
		if err != nil {
			return err
		}
		if len(info.Login) == 0 {
			return fmt.Errorf("%w: %s has no login", model.ErrInvalid, src.Name)
		}
		for k, v := range patch {
			f, ok := findField(info.Preferences, k)
			if !ok {
				return fmt.Errorf("%w: unknown preference %q", model.ErrInvalid, k)
			}
			if v == nil || f.Type != plugin.FieldSecret {
				return fmt.Errorf("%w: login preference %q is not a secret preference", model.ErrInvalid, k)
			}
			if !f.ValidValue(*v) {
				return fmt.Errorf("%w: invalid value for preference %q", model.ErrInvalid, k)
			}
		}
		return nil
	})
}

func (m *Manager) login(ctx context.Context, src model.Source, p *plugin.Plugin, info plugin.SourceInfo, form map[string]string) (map[string]string, error) {
	if len(info.Login) == 0 {
		return nil, fmt.Errorf("%w: %s has no login", model.ErrInvalid, src.Name)
	}
	values := make(map[string]string, len(info.Login))
	for _, f := range info.Login {
		values[f.Key] = f.Default
	}
	for k, v := range form {
		f, ok := findField(info.Login, k)
		if !ok {
			return nil, fmt.Errorf("%w: unknown login field %q", model.ErrInvalid, k)
		}
		if !f.ValidValue(v) {
			return nil, fmt.Errorf("%w: invalid value for login field %q", model.ErrInvalid, k)
		}
		values[k] = v
	}
	prefs, err := m.cfg.DB.SourceSettings(ctx, src.ID)
	if err != nil {
		return nil, err
	}
	return p.Login(ctx, src.Key, prefs, values)
}

// declared returns what the serving plugin's stored manifest says about a
// source.
func (m *Manager) declared(ctx context.Context, id model.SourceID) (plugin.SourceInfo, error) {
	src, rec, err := m.cfg.DB.SourcePlugin(ctx, id)
	if err != nil {
		return plugin.SourceInfo{}, err
	}
	return declaredSource(src, rec)
}

func declaredSource(src model.Source, rec store.PluginRecord) (plugin.SourceInfo, error) {
	man, err := Manifest(rec)
	if err != nil {
		return plugin.SourceInfo{}, err
	}
	for _, s := range man.Sources {
		if s.Key == src.Key {
			return s, nil
		}
	}
	return plugin.SourceInfo{}, fmt.Errorf("%w: plugin %s no longer serves %s", model.ErrUnavailable, src.PluginID, src.Key)
}

// priorSecretPreferences returns, for each source key in newMan, the
// previously FieldSecret preference keys of every oldMan source whose stored
// source_setting rows end up on that new source after DB.InstallPlugin: the
// same-key source (when retained) plus any dropped old source that
// claimMihonID remaps into it.
func priorSecretPreferences(oldMan, newMan plugin.Manifest) map[string]map[string]struct{} {
	claimed := make(map[int64]string)
	newKeys := make(map[string]bool, len(newMan.Sources))
	for _, s := range newMan.Sources {
		newKeys[s.Key] = true
		for _, id := range s.MihonIDs {
			claimed[id] = s.Key
		}
		for _, a := range s.MihonImportAliases {
			claimed[a.ID] = s.Key
		}
	}
	byTarget := make(map[string]map[string]struct{}, len(newMan.Sources))
	addSecrets := func(targetKey string, secrets map[string]struct{}) {
		dst := byTarget[targetKey]
		if dst == nil {
			dst = make(map[string]struct{}, len(secrets))
			byTarget[targetKey] = dst
		}
		for k := range secrets {
			dst[k] = struct{}{}
		}
	}
	for _, s := range oldMan.Sources {
		secrets := secretPreferenceKeys(s.Preferences)
		if len(secrets) == 0 {
			continue
		}
		if newKeys[s.Key] {
			addSecrets(s.Key, secrets)
			continue
		}
		// Mirror DB.InstallPlugin: claimed Mihon IDs (including import
		// aliases) are processed in ascending int64 order, so a dropped old
		// source is remapped at most once, into the source claiming its
		// smallest claimed ID; later claims on its other IDs only repoint
		// source_alias without moving source_setting rows.
		var (
			found  bool
			minID  int64
			target string
		)
		consider := func(id int64) {
			dst, ok := claimed[id]
			if !ok {
				return
			}
			if !found || id < minID {
				found = true
				minID = id
				target = dst
			}
		}
		for _, id := range s.MihonIDs {
			consider(id)
		}
		for _, a := range s.MihonImportAliases {
			consider(a.ID)
		}
		if found {
			addSecrets(target, secrets)
		}
	}
	return byTarget
}

func secretPreferenceKeys(fields []plugin.Field) map[string]struct{} {
	var out map[string]struct{}
	for _, f := range plugin.ValueFields(fields) {
		if f.Type == plugin.FieldSecret {
			if out == nil {
				out = map[string]struct{}{}
			}
			out[f.Key] = struct{}{}
		}
	}
	return out
}
