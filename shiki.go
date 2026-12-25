// Package shiki is the embeddable entry point of the Shiki manga server.
//
// The standalone binary (cmd/shiki) and an embedding host such as Sukimi
// Desktop both construct the same Server; clients use the same HTTP API. SyncYomi is
// controlled directly by the embedding host.
package shiki

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/datadir"
	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/schedule"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
)

// Version is set at build time with -ldflags "-X github.com/MERURUXD/shiki.Version=…".
var Version = "dev"

// Errors New returns when the data directory cannot be used, for a host
// to tell its user what to do; match them with errors.Is and errors.As.
// Other failures, such as permissions or a full disk, come as they are.
var (
	// ErrDataDirInUse means another server, in this process or another one,
	// has the data directory open.
	ErrDataDirInUse = datadir.ErrInUse
	// ErrDataTooNew means a newer Shiki wrote the database. This build
	// leaves it alone rather than run on data it does not understand.
	ErrDataTooNew = store.ErrSchemaTooNew
	// ErrNotShikiData means the database file belongs to another program.
	// It is left untouched.
	ErrNotShikiData = store.ErrNotShiki
)

// InterruptedRestoreError means the data directory is missing after a
// restore stopped halfway. Aside holds the data from before the restore;
// the error message says how to recover.
type InterruptedRestoreError = snapshot.InterruptedRestoreError

// Options configures a Server. Everything else, such as backup and update
// schedules, is a server setting an admin changes through the API.
type Options struct {
	// DataDir holds the database, image cache and downloads. It is created
	// if missing, unless an offline restore stopped after moving it aside:
	// New then fails, naming where the previous data went. The parent directory must allow Shiki to open the lock
	// file .<name>.shiki.lock, which stays in place during offline restore.
	// If the parent is read-only, provision the lock file with read/write
	// access for Shiki. Use the same canonical path across processes.
	// Mount aliases and overlapping data directories have separate locks.
	DataDir string

	// Embedded serves every request as the implicit local user, without
	// login. The handler must then be reachable only in process (see
	// package client); never serve it on a network listener.
	Embedded bool

	// LocalRoots lists the exact directories administrators may register on a standalone server.
	LocalRoots []string

	Log *slog.Logger
}

// Server owns all state of one Shiki instance.
type Server struct {
	syncHost syncYomiHost
	dataLock *datadir.Lock
	db       *store.DB
	log      *slog.Logger
	settings *settings.Service
	plugins  *plugin.Runtime
	sources  *sources.Manager
	backups  *snapshot.Manager
	updates  *schedule.Loop
	api      *httpapi.Handler
	// outbound carries the server's own requests: repositories, trackers.
	outbound *netproxy.Switching

	// Requests in flight through Handler, for Shutdown; see enter.
	gate     sync.Mutex
	draining bool
	inFlight sync.WaitGroup
}

// SetupTokenFile is the file in DataDir holding the one-time token that
// first-run setup requires. It exists only while no account does: setup
// removes it, and so does the next start if that failed.
const SetupTokenFile = "setup-token"

// New opens the data directory and creates a Server. Call Close when done.
func New(ctx context.Context, opts Options) (*Server, error) {
	if opts.DataDir == "" {
		return nil, errors.New("shiki: DataDir is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	lock, err := datadir.Acquire(opts.DataDir)
	if err != nil {
		return nil, err
	}
	opts.DataDir = lock.Path()
	s := &Server{dataLock: lock, log: log}
	fail := func(err error) (*Server, error) {
		return nil, errors.Join(err, s.Close())
	}
	if err := snapshot.CheckInterrupted(opts.DataDir); err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return fail(err)
	}
	exportCacheDir := filepath.Join(opts.DataDir, "cache", "exports")
	if err := os.MkdirAll(exportCacheDir, 0o700); err != nil {
		return fail(err)
	}
	cleanStaleExports(exportCacheDir, log)
	db, err := store.Open(ctx, filepath.Join(opts.DataDir, "shiki.db"))
	if err != nil {
		return fail(err)
	}
	s.db = db
	if s.settings, err = settings.Open(ctx, db, log); err != nil {
		return fail(err)
	}
	set := s.settings.Server()
	proxy := &netproxy.Proxy{}
	proxy.Set(set.ProxyURL())
	s.outbound = proxy.Transport()
	s.plugins, err = plugin.NewRuntime(ctx, plugin.Config{CacheDir: filepath.Join(opts.DataDir, "cache", "wazero"), Log: log, Proxy: proxy})
	if err != nil {
		return fail(err)
	}
	s.plugins.AllowFakeIP(set.PluginFakeIP)
	cache, err := images.Open(filepath.Join(opts.DataDir, "cache", "images"), set.ImageCacheBytes())
	if err != nil {
		return fail(err)
	}
	pluginDir := filepath.Join(opts.DataDir, "plugins")
	s.sources, err = sources.New(sources.Config{DB: db, Runtime: s.plugins, Dir: pluginDir, Images: cache, HTTP: &http.Client{Transport: s.outbound, Timeout: 2 * time.Minute},
		Downloads: filepath.Join(opts.DataDir, "downloads"), DownloadsAtOnce: set.DownloadsAtOnce, DownloadsMaxBytes: set.DownloadsMaxBytes(),
		UpdateSourcesAtOnce: set.UpdateSourcesAtOnce, NewChapterDownloads: s.settings.PlanNewDownloads, Log: log})
	if err != nil {
		return fail(err)
	}
	s.backups, err = snapshot.New(snapshot.Config{Source: snapshot.Source{DB: db, PluginDir: pluginDir, Version: Version, PinPluginFiles: s.sources.PinPluginFiles},
		Dir: filepath.Join(opts.DataDir, "backups"), Every: set.BackupInterval(), Keep: set.BackupKeep, Log: log})
	if err != nil {
		return fail(err)
	}
	instance, err := db.InstanceID(ctx)
	if err != nil {
		return fail(err)
	}
	local, err := localcomic.Open(db, opts.DataDir, opts.Embedded, opts.LocalRoots)
	if err != nil {
		return fail(err)
	}
	if err := local.Problem(); err != nil {
		log.Error("saved local comic directories were not loaded", "err", err)
	}
	cfg := httpapi.Config{LocalComics: local, DB: db, InstanceID: instance, Settings: s.settings, Version: Version, Log: log, Sources: s.sources, Backups: s.backups,
		ExportTempDir: exportCacheDir,
		Tracking:      tracking.New(db, log, trackers(&http.Client{Transport: s.outbound, Timeout: 30 * time.Second})...)}
	if opts.Embedded {
		u, err := db.EnsureLocalUser(ctx)
		if err != nil {
			return fail(err)
		}
		cfg.LocalUser = &u
		s.syncHost.user = u.ID
	} else {
		if cfg.SetupToken, err = prepareSetup(ctx, db, opts.DataDir, log); err != nil {
			return fail(err)
		}
		tokenFile := filepath.Join(opts.DataDir, SetupTokenFile)
		cfg.SetupDone = func() {
			if err := os.Remove(tokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Warn("could not remove used setup token", "file", tokenFile, "err", err)
			}
		}
	}
	s.api = httpapi.New(cfg)
	// The scheduled update runs as a job of the API, so it starts after it.
	s.updates = schedule.Start(set.LibraryUpdateInterval(), s.lastScheduledUpdate, s.scheduledUpdate)
	s.settings.OnServerChange(func(set settings.Server) {
		proxy.Set(set.ProxyURL())
		s.plugins.AllowFakeIP(set.PluginFakeIP)
		cache.SetMax(set.ImageCacheBytes())
		s.sources.SetLimits(set.DownloadsAtOnce, set.UpdateSourcesAtOnce)
		s.sources.SetDownloadsMax(set.DownloadsMaxBytes())
		s.backups.SetSchedule(set.BackupInterval(), set.BackupKeep)
		s.updates.SetEvery(set.LibraryUpdateInterval())
	})
	return s, nil
}

// cleanStaleExports removes regular shiki-export-*.tachibk files left directly
// under DataDir/cache/exports after a crash or forced termination. It does not
// recurse, follow symlinks, or touch any other DataDir directory.
func cleanStaleExports(dir string, log *slog.Logger) {
	const (
		prefix = "shiki-export-"
		suffix = ".tachibk"
	)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("could not scan export cache directory", "dir", dir, "err", err)
		}
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if len(name) < len(prefix)+len(suffix) || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Warn("could not remove stale export file", "file", path, "err", err)
			}
			continue
		}
		log.Warn("removed stale export file", "file", path)
	}
}

// prepareSetup writes a fresh setup token while the server has no account,
// and removes a stale one otherwise. Reading the file proves access to the
// machine, which is what claiming a new server should require.
func prepareSetup(ctx context.Context, db *store.DB, dir string, log *slog.Logger) (string, error) {
	path := filepath.Join(dir, SetupTokenFile)
	users, err := db.Users(ctx)
	if err != nil {
		return "", err
	}
	if len(users) > 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "", nil
	}
	b := make([]byte, 18)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	if err := fsutil.WriteFileAtomic(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Info("no account yet; first-run setup needs the token in the data directory", "file", path)
	return token, nil
}

// Handler returns the HTTP API.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if !s.enter() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeInternal, Message: "server is shutting down"})
		return
	}
	defer s.inFlight.Done()
	s.api.ServeHTTP(w, r)
}

func (s *Server) enter() bool {
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.draining {
		return false
	}
	s.inFlight.Add(1)
	return true
}

// Shutdown is Close for a host that calls Handler in process, where no
// http.Server keeps track of requests: it turns new requests away, ends
// event streams, waits for the requests in flight and then closes. If ctx
// ends first it closes anyway and reports ctx's error. Outside event streams,
// an unread response body can hold its request in flight, so read or close it.
func (s *Server) Shutdown(ctx context.Context) error {
	s.gate.Lock()
	s.draining = true
	if s.syncHost.cancel != nil {
		s.syncHost.cancel()
	}
	s.gate.Unlock()
	s.CloseStreams()
	idle := make(chan struct{})
	go func() {
		s.inFlight.Wait()
		close(idle)
	}()
	var err error
	select {
	case <-idle:
	case <-ctx.Done():
		err = ctx.Err()
	}
	return errors.Join(err, s.Close())
}

// CloseStreams ends open event streams so that http.Server.Shutdown does not
// wait on them; pass it to http.Server.RegisterOnShutdown.
func (s *Server) CloseStreams() { s.api.CloseStreams() }

// Close stops background jobs and releases the data directory. Call it once
// no request is being served.
func (s *Server) Close() error {
	if s.updates != nil {
		s.updates.Close()
	}
	if s.api != nil {
		s.api.Close()
	}
	if s.backups != nil {
		s.backups.Close()
	}
	if s.sources != nil {
		s.sources.Close()
	}
	if s.outbound != nil {
		s.outbound.CloseIdleConnections()
	}
	var err error
	if s.plugins != nil {
		err = s.plugins.Close(context.Background())
	}
	if s.db != nil {
		err = errors.Join(err, s.db.Close())
	}
	return errors.Join(err, s.dataLock.Close())
}
