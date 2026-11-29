// Package httpapi serves Shiki's HTTP API (see package api for the types).
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

type Config struct {
	DB      *store.DB
	Version string
	Log     *slog.Logger

	// LocalUser, when set, puts the API in embedded mode: no login, every
	// request acts as this user. Only for in-process transports.
	LocalUser *model.User

	// SetupToken must accompany first-run setup. Empty disables setup.
	SetupToken string

	AccessTTL  time.Duration // default 15 minutes
	RefreshTTL time.Duration // default 30 days
}

type server struct {
	Config
	log *slog.Logger
}

func New(cfg Config) http.Handler {
	if cfg.AccessTTL == 0 {
		cfg.AccessTTL = 15 * time.Minute
	}
	if cfg.RefreshTTL == 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	s := &server{Config: cfg, log: cfg.Log}
	if s.log == nil {
		s.log = slog.Default()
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

	return jsonFallback(mux)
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
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

type ctxKey struct{}

func withUser(ctx context.Context, u model.User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

// currentUser is set by authenticate on every user and admin route.
func currentUser(r *http.Request) model.User { return r.Context().Value(ctxKey{}).(model.User) }
