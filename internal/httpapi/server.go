// Package httpapi serves Shiki's HTTP API (see package api for the types).
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/events"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
)

type Config struct {
	DB *store.DB
	// Settings is required.
	Settings *settings.Service
	Version  string
	// InstanceID is served by /info; see api.ServerInfo.
	InstanceID string
	Log        *slog.Logger

	// LocalUser, when set, puts the API in embedded mode: no login, every
	// request acts as this user. Only for in-process transports.
	LocalUser *model.User

	// SetupToken must accompany first-run setup. Empty disables setup.
	SetupToken string
	// SetupDone, if set, runs after first-run setup has created the admin.
	SetupDone func()

	// Sources serves source plugins; nil disables browsing and plugins.
	Sources     *sources.Manager
	LocalComics *localcomic.Manager
	// Backups makes full server backups; nil disables them.
	Backups *snapshot.Manager
	// Tracking talks to trackers; nil disables tracking.
	Tracking *tracking.Service
	// ExportTempDir holds temporary Mihon backup exports while they stream.
	// Empty falls back to os.TempDir().
	ExportTempDir string

	AccessTTL  time.Duration // default 15 minutes
	RefreshTTL time.Duration // default 30 days
}

type server struct {
	Config
	log  *slog.Logger
	jobs *jobs.Manager
	bus  *events.Bus
	// Order stream registration against password changes, which revoke every old session.
	eventAdmission sync.RWMutex
	// Keep handlers registered until they return, even if the bus drops a subscriber.
	eventMu      sync.Mutex
	eventStreams map[model.UserID]map[*eventStream]struct{}
	// logins throttles password checks; see loginlimit.go.
	logins *loginLimiter
	// downloader orders pauses and resumes with their events, so the last
	// event tells the state.
	downloader sync.Mutex
	// backupSlot admits one backup in memory at a time; see backupTurn.
	backupSlot chan struct{}
	// exporting holds the users whose Mihon export is under way, along with
	// the total size of active export temp files on disk.
	exportMu        sync.Mutex
	exporting       map[model.UserID]bool
	exportTempBytes int64
	// stopping closes when the server starts shutting down.
	stopping chan struct{}
	stop     sync.Once
}

// Handler is the API. Close it after the HTTP server has stopped.
type Handler struct {
	http.Handler
	s *server
}

var errStopping = &httpError{http.StatusServiceUnavailable, api.CodeInternal, "server is shutting down"}

// CloseStreams ends open event streams and turns away requests waiting
// for a backup turn, which would otherwise keep an http.Server.Shutdown
// waiting. Register it with RegisterOnShutdown.
func (h *Handler) CloseStreams() {
	s := h.s
	s.stop.Do(func() {
		s.eventMu.Lock()
		defer s.eventMu.Unlock()
		close(s.stopping)
		for _, streams := range s.eventStreams {
			for stream := range streams {
				stream.cancel()
			}
		}
	})
	s.bus.Close()
}

// Close stops running jobs, waits for them, and ends event streams.
func (h *Handler) Close() {
	h.CloseStreams()
	h.s.jobs.Close()
	if h.s.LocalComics != nil {
		h.s.LocalComics.Close()
	}
}

func New(cfg Config) *Handler {
	if cfg.DB == nil || cfg.Settings == nil {
		panic("httpapi: Config.DB and Config.Settings are required")
	}
	if cfg.AccessTTL == 0 {
		cfg.AccessTTL = 15 * time.Minute
	}
	if cfg.RefreshTTL == 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	s := &server{Config: cfg, log: cfg.Log, jobs: jobs.NewManager(), bus: events.NewBus(),
		logins: newLoginLimiter(), backupSlot: make(chan struct{}, 1), stopping: make(chan struct{}),
		exporting: map[model.UserID]bool{}}
	if s.log == nil {
		s.log = slog.Default()
	}
	if cfg.LocalUser == nil {
		go dummyHash()
	}
	s.jobs.OnChange = func(j jobs.Job) {
		aj := s.toAPIJob(j)
		ev := api.Event{Type: api.EventJob, Job: &aj}
		switch j.Owner {
		case jobs.Everyone:
			s.bus.Broadcast(ev)
		case jobs.Admins:
			s.bus.PublishAdmins(ev)
		default:
			s.bus.Publish(j.Owner, ev)
		}
	}
	s.Settings.OnUserChange(func(uid model.UserID) { s.changed(uid, nil, api.EventSettings) })
	if s.Tracking != nil {
		s.Tracking.OnLoginChange(func(uid model.UserID) { s.changed(uid, nil, api.EventTrackers) })
	}
	if s.Sources != nil {
		s.Sources.OnDownload(s.publishDownload)
		s.Sources.OnDownloaderChange(s.publishDownloader)
		s.Sources.OnMangaChange(s.sharedMangaChanged)
	}

	mux := http.NewServeMux()
	public := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, s.handle(fn))
	}
	user := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, s.authenticate(s.handle(fn)))
	}
	admin := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, s.authenticate(s.requireAdmin(s.handle(fn))))
	}

	public("GET /api/v1/health", s.health)
	public("GET /api/v1/info", s.info)
	public("POST /api/v1/auth/setup", s.setup)
	public("POST /api/v1/auth/login", s.login)
	public("POST /api/v1/auth/refresh", s.refresh)
	user("POST /api/v1/auth/logout", s.logout)
	user("GET /api/v1/me", s.me)
	user("PUT /api/v1/me/password", s.setOwnPassword)

	admin("GET /api/v1/users", s.listUsers)
	admin("POST /api/v1/users", s.createUser)
	admin("DELETE /api/v1/users/{id}", s.deleteUser)
	admin("PUT /api/v1/users/{id}/password", s.setUserPassword)

	s.libraryRoutes(user)
	s.workRoutes(user)
	s.backupRoutes(user)
	user("GET /api/v1/events", s.events)
	s.updateRoutes(user)
	s.statsRoutes(user)
	s.settingsRoutes(user, admin)
	s.serverBackupRoutes(admin)
	s.sourceRoutes(user, admin)
	if s.LocalComics != nil {
		s.localRoutes(admin)
	}
	s.downloadRoutes(user, admin)
	if s.Tracking != nil {
		s.trackingRoutes(user)
	}

	return &Handler{Handler: jsonFallback(mux), s: s}
}

// jsonFallback gives the mux's own 404 and 405 replies the JSON error body
// every other failure has.
func jsonFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r) // sets the path values h needs
			return
		}
		rec := &statusRecorder{header: http.Header{}}
		h.ServeHTTP(rec, r)
		if allow := rec.header.Get("Allow"); allow != "" {
			w.Header().Set("Allow", allow)
		}
		switch rec.status {
		case http.StatusMethodNotAllowed:
			writeError(w, rec.status, api.CodeInvalid, "method not allowed")
		default:
			writeError(w, http.StatusNotFound, api.CodeNotFound, "no such endpoint")
		}
	})
}

type statusRecorder struct {
	header http.Header
	status int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(status int)      { r.status = status }

func (s *server) health(w http.ResponseWriter, _ *http.Request) error {
	return writeJSON(w, http.StatusOK, api.Health{Status: "ok"})
}

type ctxKey struct{}

func withUser(ctx context.Context, u model.User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

// currentUser is set by authenticate on every user and admin route.
func currentUser(r *http.Request) model.User { return r.Context().Value(ctxKey{}).(model.User) }
