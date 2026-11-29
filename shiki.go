// Package shiki is the embeddable entry point of the Shiki manga server.
//
// The standalone binary (cmd/shiki) and an embedding host such as Sukimi
// Desktop both construct the same Server; the HTTP API returned by Handler is
// the only contract between Shiki and its clients, so embedded and remote
// deployments behave identically.
package shiki

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/MERURUXD/shiki/internal/store"
)

// Options configures a Server.
type Options struct {
	// DataDir holds the database, image cache and downloads. It is created
	// if missing.
	DataDir string
}

// Server owns all state of one Shiki instance.
type Server struct {
	db  *store.DB
	mux *http.ServeMux
}

// New opens the data directory and creates a Server. Call Close when done.
func New(ctx context.Context, opts Options) (*Server, error) {
	if opts.DataDir == "" {
		return nil, errors.New("shiki: DataDir is required")
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, filepath.Join(opts.DataDir, "shiki.db"))
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /api/v1/health", s.health)
	return s, nil
}

// Handler returns the HTTP API. Embedding hosts may serve it on a loopback
// listener or call it in-process through a RoundTripper.
func (s *Server) Handler() http.Handler { return s.mux }

// Close releases resources held by the Server.
func (s *Server) Close() error { return s.db.Close() }

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
