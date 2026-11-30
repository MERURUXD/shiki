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
	ChapterID  int64
	CategoryID int64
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
	ID   SourceID
	Key  string
	Kind SourceKind
	Name string
	Lang string
	NSFW bool
	// PluginID is the installed plugin serving the source; empty for
	// foreign sources and for plugin sources whose plugin is gone.
	PluginID string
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
	ID       CategoryID
	Name     string
	Sort     int
	Flags    int64
	InUpdate Inclusion
}

// Inclusion says whether a category's manga take part in updates of the
// whole library: if any category is included, only manga in an included
// one do, and manga in an excluded one never do.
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
