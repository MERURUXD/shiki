// Package api defines the JSON types of Shiki's HTTP API, version 1. It is
// shared by the server and by the Go client in package client and has no
// dependencies, so clients can import it on its own.
//
// Conventions: ids are JSON numbers except Mihon source ids, which exceed
// 2^53 and travel as strings; times are RFC 3339 in UTC; pages are 0-based;
// an absent optional time is null.
package api

import (
	"encoding/json"
	"time"
)

// Error is the body of every non-2xx response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Error codes.
const (
	CodeInvalid      = "invalid"
	CodeNotFound     = "not_found"
	CodeConflict     = "conflict"
	CodeUnauthorized = "unauthorized"
	CodeForbidden    = "forbidden"
	CodeTooLarge     = "too_large"
	CodeInternal     = "internal"
)

// ServerInfo is served without authentication so a client can decide how
// to connect.
type ServerInfo struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	AuthRequired  bool   `json:"authRequired"`
	SetupRequired bool   `json:"setupRequired"` // no account exists yet
}

type User struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"` // "admin" or "user"
	IsLocal   bool      `json:"isLocal"`
	CreatedAt time.Time `json:"createdAt"`
}

// Credentials is the body of login and of first-run setup.
type Credentials struct {
	Name     string `json:"name"`
	Password string `json:"password"`
}

// Session is returned by login, setup and refresh. ExpiresIn is the access
// token's lifetime in seconds.
type Session struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	User         User   `json:"user"`
}

type RefreshRequest struct {
	RefreshToken string `json:"refreshToken"`
}

type CreateUserRequest struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

// SetPasswordRequest changes a password. CurrentPassword is required when
// changing one's own password and ignored when an admin resets another's.
type SetPasswordRequest struct {
	CurrentPassword string `json:"currentPassword,omitempty"`
	Password        string `json:"password"`
}

type Source struct {
	ID   int64  `json:"id"`
	Key  string `json:"key"`
	Kind string `json:"kind"` // "plugin" or "foreign"
	Name string `json:"name"`
	Lang string `json:"lang"`
}

type Manga struct {
	ID           int64    `json:"id"`
	SourceID     int64    `json:"sourceId"`
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	Author       string   `json:"author"`
	Artist       string   `json:"artist"`
	Description  string   `json:"description"`
	Genres       []string `json:"genres"`
	Status       int      `json:"status"` // Mihon numbering
	ThumbnailURL string   `json:"thumbnailUrl"`
	Initialized  bool     `json:"initialized"`
}

type Category struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Sort  int    `json:"sort"`
	Flags int64  `json:"flags"`
}

type CategoryRequest struct {
	Name string `json:"name"`
}

// CategoryPatch changes the given fields of a category.
type CategoryPatch struct {
	Name  *string `json:"name,omitempty"`
	Flags *int64  `json:"flags,omitempty"`
}

type CategoryOrder struct {
	IDs []int64 `json:"ids"`
}

type LibraryEntry struct {
	Manga        Manga      `json:"manga"`
	AddedAt      time.Time  `json:"addedAt"`
	Categories   []int64    `json:"categories"` // empty: default category
	ChapterCount int        `json:"chapterCount"`
	UnreadCount  int        `json:"unreadCount"`
	LastReadAt   *time.Time `json:"lastReadAt"`
}

type Library struct {
	Categories []Category     `json:"categories"`
	Entries    []LibraryEntry `json:"entries"`
}

type SetCategories struct {
	CategoryIDs []int64 `json:"categoryIds"`
}

type ChapterState struct {
	Read       bool       `json:"read"`
	Bookmarked bool       `json:"bookmarked"`
	LastPage   int        `json:"lastPage"`
	LastReadAt *time.Time `json:"lastReadAt"`
}

type Chapter struct {
	ID          int64        `json:"id"`
	MangaID     int64        `json:"mangaId"`
	URL         string       `json:"url"`
	Name        string       `json:"name"`
	Scanlator   string       `json:"scanlator"`
	Number      float64      `json:"number"` // -1 when unknown
	SourceOrder int          `json:"sourceOrder"`
	UploadedAt  *time.Time   `json:"uploadedAt"`
	FetchedAt   time.Time    `json:"fetchedAt"`
	Missing     bool         `json:"missing"` // no longer listed by the source
	PageCount   int          `json:"pageCount"`
	State       ChapterState `json:"state"`
}

type MangaDetail struct {
	Manga      Manga     `json:"manga"`
	Source     Source    `json:"source"`
	InLibrary  bool      `json:"inLibrary"`
	Categories []int64   `json:"categories"`
	Chapters   []Chapter `json:"chapters"` // in source order
}

// PatchChapters changes the listed fields of several chapters' states;
// omitted fields stay as they are. ReadAt records a read at that time.
type PatchChapters struct {
	ChapterIDs []int64    `json:"chapterIds"`
	Read       *bool      `json:"read,omitempty"`
	Bookmarked *bool      `json:"bookmarked,omitempty"`
	LastPage   *int       `json:"lastPage,omitempty"`
	ReadAt     *time.Time `json:"readAt,omitempty"`
}

// HistoryEntry is the most recently read chapter of one manga.
type HistoryEntry struct {
	Manga   Manga   `json:"manga"`
	Chapter Chapter `json:"chapter"`
}

// HistoryPage is one page of history, newest first. Pass Next as the
// cursor for the following page; it is empty on the last page.
type HistoryPage struct {
	Entries []HistoryEntry `json:"entries"`
	Next    string         `json:"next"`
}

type MetaKey struct {
	Scope  string `json:"scope"`  // global, manga, chapter or category
	Target int64  `json:"target"` // 0 for global
	Key    string `json:"key"`
}

type MetaEntry struct {
	MetaKey
	Value string `json:"value"`
}

// MetaList is the body of GET and PUT /meta.
type MetaList struct {
	Entries []MetaEntry `json:"entries"`
}

type MetaDelete struct {
	Keys []MetaKey `json:"keys"`
}

type MissingSource struct {
	MihonID    int64  `json:"mihonId,string"`
	Name       string `json:"name"`
	MangaCount int    `json:"mangaCount"`
}

type BackupValidation struct {
	MissingSources []MissingSource `json:"missingSources"`
}

type ImportFailure struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	Error string `json:"error"`
}

type ImportResult struct {
	Manga           int             `json:"manga"`
	Chapters        int             `json:"chapters"`
	Failed          []ImportFailure `json:"failed"`
	OrphanHistory   int             `json:"orphanHistory"`
	UnknownCategory int             `json:"unknownCategory"`
}

// Job states.
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// Job is a background task owned by one user.
type Job struct {
	ID     string          `json:"id"`
	Kind   string          `json:"kind"` // e.g. "backup.import"
	State  string          `json:"state"`
	Done   int             `json:"done"`
	Total  int             `json:"total"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Event types sent on /api/v1/events.
const EventJob = "job"

// Event is the data of one server-sent event; its SSE event name is Type.
type Event struct {
	Type string `json:"type"`
	Job  *Job   `json:"job,omitempty"`
}
