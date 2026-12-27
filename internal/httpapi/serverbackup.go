package httpapi

import (
	"context"
	"fmt"
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
)

// Full server backups hold every account's password hash, so only admins
// see them. Restoring one is done offline (shiki restore).
func (s *server) serverBackupRoutes(admin route) {
	admin("GET /api/v1/server-backups", s.listServerBackups)
	admin("POST /api/v1/server-backups", s.createServerBackup)
	admin("GET /api/v1/server-backups/status", s.serverBackupStatus)
	admin("GET /api/v1/server-backups/{name}", s.downloadServerBackup)
	admin("DELETE /api/v1/server-backups/{name}", s.deleteServerBackup)
}

func (s *server) backups() (*snapshot.Manager, error) {
	if s.Backups == nil {
		return nil, fmt.Errorf("%w: this server makes no server backups", model.ErrUnavailable)
	}
	return s.Backups, nil
}

func toAPIServerBackup(b snapshot.Backup) api.ServerBackup {
	return api.ServerBackup{Name: b.Name, Size: b.Size, CreatedAt: b.CreatedAt, Auto: b.Auto}
}

func (s *server) listServerBackups(w http.ResponseWriter, r *http.Request) error {
	m, err := s.backups()
	if err != nil {
		return err
	}
	all, err := m.List()
	if err != nil {
		return err
	}
	out := make([]api.ServerBackup, len(all))
	for i, b := range all {
		out[i] = toAPIServerBackup(b)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) serverBackupStatus(w http.ResponseWriter, r *http.Request) error {
	m, err := s.backups()
	if err != nil {
		return err
	}
	var out api.ServerBackupStatus
	if f := m.LastFailure(); f != nil {
		out.LastFailure = &api.ServerBackupFailure{At: f.At, Auto: f.Auto, DamagedPlugins: f.DamagedPlugins}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) createServerBackup(w http.ResponseWriter, r *http.Request) error {
	m, err := s.backups()
	if err != nil {
		return err
	}
	select {
	case <-s.stopping:
		return errStopping
	default:
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-s.stopping:
			cancel()
		case <-ctx.Done():
		}
	}()

	b, err := m.Create(ctx)
	cancel()
	<-watchDone
	if err != nil {
		if r.Context().Err() == nil {
			select {
			case <-s.stopping:
				return errStopping
			default:
			}
		}
		return err
	}
	return writeJSON(w, http.StatusCreated, toAPIServerBackup(b))
}

func (s *server) downloadServerBackup(w http.ResponseWriter, r *http.Request) error {
	m, err := s.backups()
	if err != nil {
		return err
	}
	f, b, err := m.Open(r.PathValue("name"))
	if err != nil {
		return err
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+b.Name+`"`)
	h.Set("Cache-Control", "no-store")
	serveContent(w, r, b.CreatedAt, f)
	return nil
}

func (s *server) deleteServerBackup(w http.ResponseWriter, r *http.Request) error {
	m, err := s.backups()
	if err != nil {
		return err
	}
	if err := m.Delete(r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
