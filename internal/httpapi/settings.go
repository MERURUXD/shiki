package httpapi

import (
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
)

func (s *server) settingsRoutes(user, admin route) {
	admin("GET /api/v1/server/settings", s.serverSettings)
	admin("PATCH /api/v1/server/settings", s.patchServerSettings)
	user("GET /api/v1/me/settings", s.userSettings)
	user("PATCH /api/v1/me/settings", s.patchUserSettings)
}

func (s *server) serverSettings(w http.ResponseWriter, _ *http.Request) error {
	return writeJSON(w, http.StatusOK, toAPIServerSettings(s.Settings.Server()))
}

func (s *server) patchServerSettings(w http.ResponseWriter, r *http.Request) error {
	var p api.ServerSettingsPatch
	if err := decodeJSON(w, r, &p); err != nil {
		return err
	}
	out, err := s.Settings.UpdateServer(r.Context(), func(c *settings.Server) {
		set(&c.BackupIntervalHours, p.BackupIntervalHours)
		set(&c.BackupKeep, p.BackupKeep)
		set(&c.LibraryUpdateIntervalHours, p.LibraryUpdateIntervalHours)
		set(&c.UpdateSourcesAtOnce, p.UpdateSourcesAtOnce)
		set(&c.DownloadsAtOnce, p.DownloadsAtOnce)
		set(&c.ImageCacheMiB, p.ImageCacheMiB)
		set(&c.DownloadsMaxMiB, p.DownloadsMaxMiB)
		set(&c.Proxy, p.Proxy)
		set(&c.PluginFakeIP, p.PluginFakeIP)
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPIServerSettings(out))
}

func (s *server) userSettings(w http.ResponseWriter, r *http.Request) error {
	u, err := s.Settings.User(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPIUserSettings(u))
}

func (s *server) patchUserSettings(w http.ResponseWriter, r *http.Request) error {
	var p api.UserSettingsPatch
	if err := decodeJSON(w, r, &p); err != nil {
		return err
	}
	out, err := s.Settings.UpdateUser(r.Context(), currentUser(r).ID, func(c *settings.User) {
		if p.UpdateDefaultCategory != nil {
			c.UpdateDefaultCategory = model.Inclusion(*p.UpdateDefaultCategory)
		}
		set(&c.UpdateSkipCompleted, p.UpdateSkipCompleted)
		set(&c.UpdateSkipUnread, p.UpdateSkipUnread)
		set(&c.SmartUpdates, p.SmartUpdates)
		set(&c.UpdateSkipUnstarted, p.UpdateSkipUnstarted)
		set(&c.AutoDownload, p.AutoDownload)
		set(&c.DownloadDefaultCategory, (*model.Inclusion)(p.DownloadDefaultCategory))
		set(&c.AutoDownloadSkipUnread, p.AutoDownloadSkipUnread)
		set(&c.AutoDownloadShelfID, p.AutoDownloadShelfID)
		set(&c.AutoDownloadFavorites, p.AutoDownloadFavorites)
		set(&c.AutoDownloadLimit, p.AutoDownloadLimit)
		set(&c.AutoDownloadIgnoreReuploads, p.AutoDownloadIgnoreReuploads)
		set(&c.DeleteAfterRead, p.DeleteAfterRead)
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPIUserSettings(out))
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func toAPIServerSettings(c settings.Server) api.ServerSettings {
	return api.ServerSettings{
		BackupIntervalHours:        c.BackupIntervalHours,
		BackupKeep:                 c.BackupKeep,
		LibraryUpdateIntervalHours: c.LibraryUpdateIntervalHours,
		UpdateSourcesAtOnce:        c.UpdateSourcesAtOnce,
		DownloadsAtOnce:            c.DownloadsAtOnce,
		ImageCacheMiB:              c.ImageCacheMiB,
		DownloadsMaxMiB:            c.DownloadsMaxMiB,
		Proxy:                      c.Proxy,
		PluginFakeIP:               c.PluginFakeIP,
	}
}

func toAPIUserSettings(u settings.User) api.UserSettings {
	return api.UserSettings{
		UpdateDefaultCategory: string(u.UpdateDefaultCategory),
		UpdateSkipCompleted:   u.UpdateSkipCompleted,
		UpdateSkipUnread:      u.UpdateSkipUnread,
		SmartUpdates:          u.SmartUpdates,
		UpdateSkipUnstarted:   u.UpdateSkipUnstarted,

		AutoDownload:            u.AutoDownload,
		DownloadDefaultCategory: string(u.DownloadDefaultCategory),
		AutoDownloadSkipUnread:  u.AutoDownloadSkipUnread,
		AutoDownloadFavorites:   u.AutoDownloadFavorites, AutoDownloadShelfID: u.AutoDownloadShelfID,
		AutoDownloadLimit:           u.AutoDownloadLimit,
		AutoDownloadIgnoreReuploads: u.AutoDownloadIgnoreReuploads,

		DeleteAfterRead: u.DeleteAfterRead,
	}
}
