// Package settings holds the settings the server itself acts on: server
// settings an admin changes at runtime, and each user's personal ones.
// Settings a client keeps for itself belong in user meta instead.
//
// A setting is stored as one JSON value under its JSON field name, and only
// while it differs from the default, so renaming a field needs a migration
// and a default changed in a later version reaches everyone who left it.
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/MERURUXD/shiki/internal/store"
)

// Server is the server-wide settings.
type Server struct {
	// BackupIntervalHours makes a full server backup that often; 0 for
	// none.
	BackupIntervalHours int `json:"backupIntervalHours"`
	// BackupKeep is how many scheduled backups to keep.
	BackupKeep int `json:"backupKeep"`
	// LibraryUpdateIntervalHours updates every user's library that often;
	// 0 for never.
	LibraryUpdateIntervalHours int `json:"libraryUpdateIntervalHours"`
	// UpdateSourcesAtOnce is how many sources a library update asks at
	// once; the manga of one source are always refreshed one by one.
	UpdateSourcesAtOnce int `json:"updateSourcesAtOnce"`
	// DownloadsAtOnce is how many chapters download at once, never two of
	// one source.
	DownloadsAtOnce int `json:"downloadsAtOnce"`
	// ImageCacheMiB caps the image cache.
	ImageCacheMiB int `json:"imageCacheMiB"`
	// DownloadsMaxMiB stops new downloads once finished ones take that
	// much; 0 for no cap.
	DownloadsMaxMiB int `json:"downloadsMaxMiB"`
	// Proxy carries every outbound request; empty goes direct. See
	// netproxy.Parse for the form.
	Proxy string `json:"proxy"`
	// PluginFakeIP lets plugin requests reach 198.18.0.0/15, where fake-IP
	// proxies answer names; off, a machine behind one reaches no site.
	PluginFakeIP bool `json:"pluginFakeIP"`
}

func DefaultServer() Server {
	return Server{BackupKeep: 7, UpdateSourcesAtOnce: 3, DownloadsAtOnce: 3, ImageCacheMiB: 1024}
}

// MinLibraryUpdateInterval keeps scheduled updates from hammering sites.
const MinLibraryUpdateInterval = 6

func (s Server) Validate() error {
	switch {
	case s.BackupIntervalHours < 0 || s.BackupIntervalHours > 24*365:
		return invalid("backupIntervalHours must be 0 (off) to 8760")
	case s.BackupKeep < 1 || s.BackupKeep > 1000:
		return invalid("backupKeep must be 1 to 1000")
	case s.LibraryUpdateIntervalHours != 0 &&
		(s.LibraryUpdateIntervalHours < MinLibraryUpdateInterval || s.LibraryUpdateIntervalHours > 24*365):
		return invalid("libraryUpdateIntervalHours must be 0 (off) or %d to 8760", MinLibraryUpdateInterval)
	case s.UpdateSourcesAtOnce < 1 || s.UpdateSourcesAtOnce > 10:
		return invalid("updateSourcesAtOnce must be 1 to 10")
	case s.DownloadsAtOnce < 1 || s.DownloadsAtOnce > 10:
		return invalid("downloadsAtOnce must be 1 to 10")
	case s.ImageCacheMiB < 64 || s.ImageCacheMiB > 1<<20:
		return invalid("imageCacheMiB must be 64 to 1048576")
	case s.DownloadsMaxMiB != 0 && (s.DownloadsMaxMiB < 64 || s.DownloadsMaxMiB > 1<<30):
		return invalid("downloadsMaxMiB must be 0 (no cap) or 64 to 1073741824")
	}
	_, err := netproxy.Parse(s.Proxy)
	return err
}

func (s Server) BackupInterval() time.Duration {
	return time.Duration(s.BackupIntervalHours) * time.Hour
}

func (s Server) LibraryUpdateInterval() time.Duration {
	return time.Duration(s.LibraryUpdateIntervalHours) * time.Hour
}

func (s Server) ImageCacheBytes() int64 { return int64(s.ImageCacheMiB) << 20 }

// DownloadsMaxBytes is DownloadsMaxMiB in bytes; 0 for no cap.
func (s Server) DownloadsMaxBytes() int64 { return int64(s.DownloadsMaxMiB) << 20 }

// ProxyURL is Proxy parsed; nil for none. Only valid settings take effect.
func (s Server) ProxyURL() *url.URL {
	u, _ := netproxy.Parse(s.Proxy)
	return u
}

// User is one user's personal settings.
type User struct {
	// UpdateDefaultCategory is IncludeInUpdate for manga in no category.
	UpdateDefaultCategory model.Inclusion `json:"updateDefaultCategory"`
	// Library updates skip manga that are completed, that have unread
	// chapters, or that have chapters none of which was read, as Mihon's
	// update restrictions do.
	UpdateSkipCompleted bool `json:"updateSkipCompleted"`
	UpdateSkipUnread    bool `json:"updateSkipUnread"`
	// SmartUpdates defers eligible scheduled checks outside predicted release windows.
	// Manual refresh and existing category and skip rules are unchanged.
	SmartUpdates        bool `json:"smartUpdates"`
	UpdateSkipUnstarted bool `json:"updateSkipUnstarted"`

	// AutoDownload downloads the new chapters a refresh finds in manga of
	// the user's library that the categories' download inclusion lets in;
	// DownloadDefaultCategory is that inclusion for manga in no category.
	// The rest follow Suwayomi: AutoDownloadSkipUnread leaves out manga
	// with other unread chapters, AutoDownloadLimit (0 for none) caps how
	// many chapter numbers download, oldest first, and
	// AutoDownloadIgnoreReuploads leaves out chapters numbered below the
	// latest one listed before.
	AutoDownload                bool            `json:"autoDownload"`
	DownloadDefaultCategory     model.Inclusion `json:"downloadDefaultCategory"`
	AutoDownloadSkipUnread      bool            `json:"autoDownloadSkipUnread"`
	AutoDownloadFavorites       bool            `json:"autoDownloadFavorites"`
	AutoDownloadShelfID         int64           `json:"autoDownloadShelfId"`
	AutoDownloadLimit           int             `json:"autoDownloadLimit"`
	AutoDownloadIgnoreReuploads bool            `json:"autoDownloadIgnoreReuploads"`

	// DeleteAfterRead deletes the downloads of chapters the user finishes
	// reading, once every follower of the manga agrees (see
	// store.DeleteReadDownloads, which reads it as DeleteAfterReadKey).
	DeleteAfterRead bool `json:"deleteAfterRead"`
}

// DeleteAfterReadKey is the stored key of User.DeleteAfterRead, for the
// store to check every follower's choice in the transaction that deletes.
const DeleteAfterReadKey = "deleteAfterRead"

// DefaultUser turns on the update skip rules, as Mihon's defaults do, and
// leaves automatic downloads off with Suwayomi's defaults.
func DefaultUser() User {
	return User{UpdateDefaultCategory: model.InclusionUnset, UpdateSkipCompleted: true, UpdateSkipUnread: true, UpdateSkipUnstarted: true,
		DownloadDefaultCategory: model.InclusionUnset, AutoDownloadSkipUnread: true}
}

// MaxAutoDownloadLimit bounds AutoDownloadLimit.
const MaxAutoDownloadLimit = 1000

func (u User) Validate() error {
	switch {
	case !u.UpdateDefaultCategory.Valid():
		return invalid("updateDefaultCategory must be unset, include or exclude")
	case !u.DownloadDefaultCategory.Valid():
		return invalid("downloadDefaultCategory must be unset, include or exclude")
	case u.AutoDownloadShelfID < 0:
		return invalid("autoDownloadShelfId must be nonnegative")
	case u.AutoDownloadLimit < 0 || u.AutoDownloadLimit > MaxAutoDownloadLimit:
		return invalid("autoDownloadLimit must be 0 (no limit) to %d", MaxAutoDownloadLimit)
	}
	return nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{model.ErrInvalid}, args...)...)
}

// Service reads and changes settings. Changes are validated as a whole and
// stored before they take effect, so a change applies entirely or not at
// all.
type Service struct {
	db  *store.DB
	log *slog.Logger

	// serverUpdates serializes each write through the end of its callback
	// so an older change cannot apply after a newer one.
	serverUpdates chan struct{}
	callbackMu    sync.Mutex
	onServer      func(Server)
	server        atomic.Pointer[Server]
	// userChange serializes changes to personal settings, each a read,
	// a merge and a write, and the onUser calls that report them.
	userChange sync.Mutex
	onUser     func(model.UserID)
}

// Open loads the server settings.
func Open(ctx context.Context, db *store.DB, log *slog.Logger) (*Service, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{db: db, log: log, serverUpdates: make(chan struct{}, 1)}
	stored, err := db.ServerSettings(ctx)
	if err != nil {
		return nil, err
	}
	cur := decode(DefaultServer(), stored, Server.Validate, log)
	s.server.Store(&cur)
	return s, nil
}

// OnServerChange sets the function that applies changed server settings.
// An update that has selected a callback will still run it after replacement.
// The callback can read settings or replace itself. It must not fail or call
// UpdateServer synchronously.
func (s *Service) OnServerChange(fn func(Server)) {
	s.callbackMu.Lock()
	s.onServer = fn
	s.callbackMu.Unlock()
}

// OnUserChange sets what to call after a user's settings changed. It runs
// while further changes wait, so calls come in the order of the changes,
// and must not change settings itself.
func (s *Service) OnUserChange(fn func(model.UserID)) {
	s.userChange.Lock()
	s.onUser = fn
	s.userChange.Unlock()
}

func (s *Service) Server() Server { return *s.server.Load() }

// UpdateServer changes the server settings with change, stores and applies
// them, and returns the result once they are in effect.
func (s *Service) UpdateServer(ctx context.Context, change func(*Server)) (Server, error) {
	s.serverUpdates <- struct{}{}
	defer func() { <-s.serverUpdates }()
	cur := s.Server()
	next := cur
	change(&next)
	if err := next.Validate(); err != nil {
		return cur, err
	}
	if next == cur {
		return next, nil
	}
	if err := s.db.ReplaceServerSettings(ctx, encode(DefaultServer(), next)); err != nil {
		return cur, err
	}
	s.server.Store(&next)
	s.callbackMu.Lock()
	apply := s.onServer
	s.callbackMu.Unlock()
	if apply != nil {
		apply(next)
	}
	return next, nil
}

func (s *Service) User(ctx context.Context, uid model.UserID) (User, error) {
	stored, err := s.db.UserSettings(ctx, uid)
	if err != nil {
		return User{}, err
	}
	return decode(DefaultUser(), stored, User.Validate, s.log), nil
}

// UpdateUser changes the user's settings with change, stores them, and
// returns the result.
func (s *Service) UpdateUser(ctx context.Context, uid model.UserID, change func(*User)) (User, error) {
	s.userChange.Lock()
	defer s.userChange.Unlock()
	cur, err := s.User(ctx, uid)
	if err != nil {
		return User{}, err
	}
	next := cur
	change(&next)
	if err := next.Validate(); err != nil {
		return cur, err
	}
	if next == cur {
		_, err := s.db.User(ctx, uid)
		return cur, err
	}
	if err := s.db.ReplaceUserSettings(ctx, uid, encode(DefaultUser(), next)); err != nil {
		return cur, err
	}
	if s.onUser != nil {
		s.onUser(uid)
	}
	return next, nil
}

// decode lays the stored values over def one key at a time. A key no field
// has, a value that does not parse, or one that fails validation (left by
// another version) is ignored, so a bad value never stops the server.
func decode[T any](def T, stored map[string]string, validate func(T) error, log *slog.Logger) T {
	cur := def
	for k, v := range stored {
		next := cur
		obj, _ := json.Marshal(map[string]json.RawMessage{k: json.RawMessage(v)})
		dec := json.NewDecoder(bytes.NewReader(obj))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&next); err != nil {
			log.Warn("ignoring a stored setting", "key", k, "err", err)
			continue
		}
		if err := validate(next); err != nil {
			log.Warn("ignoring a stored setting", "key", k, "err", err)
			continue
		}
		cur = next
	}
	return cur
}

// encode returns the fields of v that differ from def, as JSON values.
func encode[T any](def, v T) map[string]string {
	out := map[string]string{}
	dv, vv := reflect.ValueOf(def), reflect.ValueOf(v)
	for i := range vv.NumField() {
		if reflect.DeepEqual(dv.Field(i).Interface(), vv.Field(i).Interface()) {
			continue
		}
		name := jsonName(vv.Type().Field(i))
		b, err := json.Marshal(vv.Field(i).Interface())
		if err != nil {
			panic(err) // settings are plain values
		}
		out[name] = string(b)
	}
	return out
}

func jsonName(f reflect.StructField) string {
	name := f.Tag.Get("json")
	if name == "" {
		panic("settings: field " + f.Name + " has no JSON name")
	}
	return name
}
