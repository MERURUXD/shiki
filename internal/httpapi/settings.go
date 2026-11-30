package httpapi

import (
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/settings"
)

func (s *server) settingsRoutes(admin route) {
	admin("GET /api/v1/server/settings", s.serverSettings)
	admin("PATCH /api/v1/server/settings", s.patchServerSettings)
}

func (s *server) serverSettings(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, toAPIServerSettings(s.Settings.Server()))
	return nil
}

func (s *server) patchServerSettings(w http.ResponseWriter, r *http.Request) error {
	var p api.ServerSettingsPatch
	if err := decodeJSON(w, r, &p); err != nil {
		return err
	}
	out, err := s.Settings.UpdateServer(r.Context(), func(c *settings.Server) {
		set(&c.BackupIntervalHours, p.BackupIntervalHours)
		set(&c.BackupKeep, p.BackupKeep)
		set(&c.UpdateSourcesAtOnce, p.UpdateSourcesAtOnce)
		set(&c.DownloadsAtOnce, p.DownloadsAtOnce)
		set(&c.ImageCacheMiB, p.ImageCacheMiB)
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toAPIServerSettings(out))
	return nil
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func toAPIServerSettings(c settings.Server) api.ServerSettings {
	return api.ServerSettings{
		BackupIntervalHours: c.BackupIntervalHours,
		BackupKeep:          c.BackupKeep,
		UpdateSourcesAtOnce: c.UpdateSourcesAtOnce,
		DownloadsAtOnce:     c.DownloadsAtOnce,
		ImageCacheMiB:       c.ImageCacheMiB,
	}
}
