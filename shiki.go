// Package shiki is the embeddable entry point of the Shiki manga server.
//
// The standalone binary (cmd/shiki) and an embedding host such as Sukimi
// Desktop both construct the same Server; the HTTP API returned by Handler is
// the only contract between Shiki and its clients, so embedded and remote
// deployments behave identically.
package shiki

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

// Version is set at build time with -ldflags "-X github.com/MERURUXD/shiki.Version=…".
var Version = "dev"

// Options configures a Server.
type Options struct {
	// DataDir holds the database, image cache and downloads. It is created
	// if missing.
	DataDir string

	// Embedded serves every request as the implicit local user, without
	// login. The handler must then be reachable only in process (see
	// package client); never serve it on a network listener.
	Embedded bool

	// ImageCacheSize caps the image cache in bytes; zero means 1 GiB.
	ImageCacheSize int64

	// BackupEvery makes a full server backup in DataDir/backups on that
	// schedule; zero, the default, makes none unless an admin asks.
	BackupEvery time.Duration
	// BackupKeep is how many scheduled backups to keep; zero means 7.
	BackupKeep int

	Log *slog.Logger
}

// Server owns all state of one Shiki instance.
type Server struct {
	db      *store.DB
	plugins *plugin.Runtime
	sources *sources.Manager
	backups *snapshot.Manager
	api     *httpapi.Handler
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
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, filepath.Join(opts.DataDir, "shiki.db"))
	if err != nil {
		return nil, err
	}
	s := &Server{db: db}
	fail := func(err error) (*Server, error) {
		s.Close()
		return nil, err
	}
	s.plugins, err = plugin.NewRuntime(ctx, plugin.Config{CacheDir: filepath.Join(opts.DataDir, "cache", "wazero"), Log: log})
	if err != nil {
		return fail(err)
	}
	if opts.ImageCacheSize <= 0 {
		opts.ImageCacheSize = 1 << 30
	}
	cache, err := images.Open(filepath.Join(opts.DataDir, "cache", "images"), opts.ImageCacheSize)
	if err != nil {
		return fail(err)
	}
	pluginDir := filepath.Join(opts.DataDir, "plugins")
	s.sources, err = sources.New(sources.Config{DB: db, Runtime: s.plugins, Dir: pluginDir, Images: cache,
		Downloads: filepath.Join(opts.DataDir, "downloads"), Log: log})
	if err != nil {
		return fail(err)
	}
	s.backups, err = snapshot.New(snapshot.Config{Source: snapshot.Source{DB: db, PluginDir: pluginDir, Version: Version},
		Dir: filepath.Join(opts.DataDir, "backups"), Every: opts.BackupEvery, Keep: opts.BackupKeep, Log: log})
	if err != nil {
		return fail(err)
	}
	cfg := httpapi.Config{DB: db, Version: Version, Log: log, Sources: s.sources, Backups: s.backups}
	if opts.Embedded {
		u, err := db.EnsureLocalUser(ctx)
		if err != nil {
			return fail(err)
		}
		cfg.LocalUser = &u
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
	return s, nil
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
func (s *Server) Handler() http.Handler { return s.api }

// CloseStreams ends open event streams so that http.Server.Shutdown does not
// wait on them; pass it to http.Server.RegisterOnShutdown.
func (s *Server) CloseStreams() { s.api.CloseStreams() }

// Close stops background jobs and releases the data directory. Call it once
// no request is being served.
func (s *Server) Close() error {
	if s.api != nil {
		s.api.Close()
	}
	if s.backups != nil {
		s.backups.Close()
	}
	if s.sources != nil {
		s.sources.Close()
	}
	var err error
	if s.plugins != nil {
		err = s.plugins.Close(context.Background())
	}
	return errors.Join(err, s.db.Close())
}
