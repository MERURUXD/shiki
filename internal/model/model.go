// Package model holds the identifiers and value types shared by Shiki's
// storage, services and API layers.
package model

import (
	"errors"
	"time"
)

// Distinct identifier types keep a manga id from being passed where a
// chapter or user id is expected.
type (
	UserID     int64
	SourceID   int64
	MangaID    int64
	WorkID     int64
	ChapterID  int64
	CategoryID int64
	TrackID    int64
	// TrackerID is Mihon's id for a tracker, so backups map one to one.
	TrackerID int64
)

// Role is a user's permission level.
type Role string

const (
	RoleAdmin Role = "admin"
	RoleUser  Role = "user"
)

func (r Role) Valid() bool { return r == RoleAdmin || r == RoleUser }

// SourceKind tells whether a source is backed by an installed plugin or only
// known from imported data.
type SourceKind string

// LocalSourceKey identifies the host-managed catalog, refreshed only by scanning.
const LocalSourceKey = "shiki:local"

const (
	SourcePlugin  SourceKind = "plugin"
	SourceForeign SourceKind = "foreign"
)

// MetaScope is the kind of object a user meta entry is attached to.
type MetaScope string

const (
	MetaGlobal   MetaScope = "global"
	MetaManga    MetaScope = "manga"
	MetaChapter  MetaScope = "chapter"
	MetaCategory MetaScope = "category"
)

func (s MetaScope) Valid() bool {
	switch s {
	case MetaGlobal, MetaManga, MetaChapter, MetaCategory:
		return true
	}
	return false
}

// Errors returned across layers; callers match them with errors.Is.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid argument")
	// ErrUnavailable means a source cannot be asked: its plugin is not
	// installed, failed to load, or the source is only known from a backup.
	ErrUnavailable = errors.New("source unavailable")
)

type User struct {
	ID        UserID
	Name      string
	Role      Role
	IsLocal   bool
	CreatedAt time.Time
}

type Source struct {
	ID            SourceID
	Key           string
	Kind          SourceKind
	Name          string
	Lang          string
	NSFW          bool // Legacy flag for both mixed and adult sources.
	ContentRating string
	// PluginID is the installed plugin serving the source; empty for
	// foreign sources and for plugin sources whose plugin is gone.
	PluginID string
	// IconVersion changes whenever the serving plugin's icon may have; it
	// is empty when the plugin ships none.
	IconVersion string
}

// MangaStatus follows Mihon's numbering so backups map one to one.
type MangaStatus int

const (
	StatusUnknown MangaStatus = iota
	StatusOngoing
	StatusCompleted
	StatusLicensed
	StatusPublishingFinished
	StatusCancelled
	StatusOnHiatus
)

// Valid reports whether s is one of Mihon's statuses.
func (s MangaStatus) Valid() bool { return StatusUnknown <= s && s <= StatusOnHiatus }

// MangaInfo is the source-provided part of a manga.
type MangaInfo struct {
	URL          string
	Title        string
	Author       string
	Artist       string
	Description  string
	Genres       []string
	Status       MangaStatus
	ThumbnailURL string
	WebURL       string // an absolute http(s) URL, or ""
	Initialized  bool
}

type Manga struct {
	ID       MangaID
	SourceID SourceID
	MangaInfo
	CreatedAt time.Time
	FetchedAt time.Time // zero if never fetched from the source
}

// ChapterInfo is the source-provided part of a chapter.
type ChapterInfo struct {
	URL         string
	Name        string
	Scanlator   string
	Number      float64 // -1 when unknown
	SourceOrder int
	UploadedAt  time.Time
}

type Chapter struct {
	ID      ChapterID
	MangaID MangaID
	ChapterInfo
	FetchedAt    time.Time
	MissingSince time.Time // zero while the source still lists it
	PageCount    int       // 0 when unknown
	Downloaded   bool      // a finished download exists
}

// ChapterState is one user's reading state of one chapter.
type ChapterState struct {
	ChapterID  ChapterID
	Read       bool
	Bookmarked bool
	LastPage   int
	LastReadAt time.Time // zero if never read
	UpdatedAt  time.Time
}

type Category struct {
	ID    CategoryID
	Name  string
	Icon  string
	Sort  int
	Flags int64
	// Preset is empty for a user-created shelf, else "discarded",
	// "favorite" or "later". Favorite and later hold those work marks
	// and always keep members outside the library.
	Preset string
	// ShowInBar controls whether the shelf is offered in the category bar.
	ShowInBar bool
	// AllowOutsideLibrary keeps members that leave the library, and lets
	// manga outside it join, instead of dropping them with the library entry.
	AllowOutsideLibrary bool
	// Revision protects shelf policy edits from lost updates.
	Revision    int64
	ShelfPolicy string
	// InUpdate is whether its manga take part in updates of the whole
	// library, InDownload whether their new chapters download by
	// themselves.
	InUpdate   Inclusion
	InDownload Inclusion
}

// ShelfPolicy holds client-side settings for categories and smart shelves.
// HideFromHome keeps works off home regardless of other shelves.
// Server-side update and download inclusion remains in the category columns.
type ShelfPolicy struct {
	UpdateNotification  bool `json:"updateNotification"`
	ShowOnHome          bool `json:"showOnHome"`
	ShowContinueReading bool `json:"showContinueReading"`
	ShowUnreadCount     bool `json:"showUnreadCount"`
	BlurCovers          bool `json:"blurCovers"`
	HideFromHome        bool `json:"hideFromHome"`
	RemoveAfterRead     bool `json:"removeAfterRead"`
	QuickButton         bool `json:"quickButton"`
	PinFirst            bool `json:"pinFirst"`
}

// Inclusion says whether a category's manga take part in something: if any
// category is included, only manga in an included one do, and manga in an
// excluded one never do.
type Inclusion string

const (
	InclusionUnset   Inclusion = "unset"
	InclusionInclude Inclusion = "include"
	InclusionExclude Inclusion = "exclude"
)

func (i Inclusion) Valid() bool {
	return i == InclusionUnset || i == InclusionInclude || i == InclusionExclude
}

type LibraryEntry struct {
	MangaID    MangaID
	AddedAt    time.Time
	Categories []CategoryID // empty means the default category
}

// MetaKey addresses one user meta entry.
type MetaKey struct {
	Scope    MetaScope
	TargetID int64 // 0 for MetaGlobal
	Key      string
}

// Trackers Shiki can talk to, by Mihon's ids.
const (
	TrackerMyAnimeList TrackerID = 1
	TrackerAniList     TrackerID = 2
	TrackerBangumi     TrackerID = 5
)

// Track binds a user's manga to an entry on a tracker. Score is on the
// tracker's own scale. StartedAt and FinishedAt are calendar days, held as
// their UTC midnight; zero is unknown.
type Track struct {
	ID              TrackID
	UserID          UserID
	MangaID         MangaID
	Tracker         TrackerID
	RemoteID        int64
	LibraryID       int64 // the user's list entry on the tracker, 0 if unknown
	Title           string
	URL             string
	Status          int
	LastChapterRead float64
	TotalChapters   int
	Score           float64
	StartedAt       time.Time
	FinishedAt      time.Time
	Private         bool
}

// TrackerLogin is a user's credentials for a tracker.
type TrackerLogin struct {
	Tracker      TrackerID
	RemoteUser   string // what the tracker's API calls the user by
	Username     string
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time // zero if unknown
	Expired      bool      // the tracker refused the token
	ScoreFormat  string
}
