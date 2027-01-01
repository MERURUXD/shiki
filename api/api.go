// Package api defines the JSON types of Shiki's HTTP API, version 1. It is
// shared by the server and by the Go client in package client and has no
// dependencies, so clients can import it on its own.
//
// Conventions: ids are JSON numbers except Mihon source ids, which exceed
// 2^53 and travel as strings; times are RFC 3339 in UTC; an absent optional
// time is null. A chapter's page indexes (the pages/{index} path,
// ChapterState.LastPage) are 0-based, while listing pages
// (BrowseRequest.Page) start at 1. A batch that lists the items to act on
// takes an empty list as a no-op.
//
// Limits: a JSON request body is at most 1 MiB, and a batch lists at most
// MaxBatch items, except chapter listings (MaxChaptersOf manga)
// and reading samples (MaxSampleManga manga). Feeds (history, updates,
// completed downloads) take a limit of 1 to 500, 50 by default.
// Stats rank 0 to 100 entries, 10 by default. Other bounds are on the
// type they apply to. A value out of bounds is CodeInvalid, a body too
// large CodeTooLarge.
package api

import (
	"encoding/json"
	"time"
)

const (
	MaxBatch       = 10_000
	MaxChaptersOf  = 1000
	MaxSampleManga = 100
)

// Error is the body of every non-2xx response, except a 304.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// KeyChange is set with CodeKeyChanged.
	KeyChange *KeyChange `json:"keyChange,omitempty"`
}

// KeyChange is a plugin repository signing with another key than the one
// pinned, which the server keeps until an admin accepts the new one with
// RepoKeyRequest.
type KeyChange struct {
	RepoID         int64  `json:"repoId"`
	PublicKey      string `json:"publicKey"` // pinned
	Fingerprint    string `json:"fingerprint"`
	NewPublicKey   string `json:"newPublicKey"` // as the repository publishes it now
	NewFingerprint string `json:"newFingerprint"`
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
	// A transfer (level 31) needs a new selection if the task or snapshot
	// changed. CodeConflict means the download volume is unavailable.
	CodeDownloadChanged = "download_changed"
	// CodeDownloadUnreadable: a specific archive cannot be read.
	CodeDownloadUnreadable = "download_unreadable"
	// CodeUnavailable: the source has no installed plugin that serves it.
	CodeUnavailable = "unavailable"
	// CodeUpstream: a source site, its plugin or a plugin repository
	// failed; the message says which and how.
	CodeUpstream = "upstream"
	// CodeTooManyRequests: a rate or concurrency limit was reached.
	// Login responses include Retry-After.
	CodeTooManyRequests = "too_many_requests"
	// CodeNoPublicKey: a repository added without its public key publishes
	// none that can be taken; give the key instead.
	CodeNoPublicKey = "no_public_key"
	// CodeKeyChanged: a plugin repository's signing key changed; see
	// Error.KeyChange.
	CodeKeyChanged = "key_changed"
)

// ServerInfo is served without authentication so a client can decide how
// to connect.
// Level counts the additions to this API that a client has to know a
// server has before relying on them. ServerInfo.APILevel reports the
// server's; servers from before levels report 0.
//
//	1: MangaSummary.FirstUnreadChapter
//	2: ImportMetaAccountParam
//	3: BackupExportPreview, GET /backup/export/preview
//	4: BackupValidation.MetaAccounts, ImportResult.MetaAccountWarning
//	5: ReadingSession details, GET /reading/sessions and reading activity stats
//	6: personal works, grouped library and Mihon export work omission notice
//	7: work-scoped history, reading sessions and stats, and rankings by work
//	8: work-level Sukimi metadata and atomic work merges
//	9: source content ratings, including WorkMarks.SourceRatings
//	10: AddRepoRequest.PublicKey is optional, Repo.Fingerprint,
//	    CodeKeyChanged and PUT /repos/{id}/key
//	11: atomic work library edits (POST /library/works)
//	12: work-level tracking under /works/{id}/tracks
//	13: batch reading samples via POST /reading/samples
//	14: cross-manga page bookmarks via GET /page-bookmarks
//	15: account smart shelves under /shelves
//	16: download scope, explicit retention and read-ahead windows
//	17: administrator-managed local comic roots and local sources
//	18: update history, per-source forecasts and optional smart checks
//	19: categories as shelves: discarded preset, shelf policy, revisions and outside-library members
//	20: favorite and later presets hold those work marks; WorkMarks and the
//	    legacy meta keys read and write their membership
//	21: smart shelf overrides via PUT /shelves/{id}/overrides and
//	    ShelfResult.Included/Excluded
//	22: NSFW system smart shelf (Shelf.System) and the nsfw rule field
//	23: smart shelf display policy (Shelf.Policy) and the hideFromHome policy key
//	24: deletable and restorable presets, shelf icons, quickButton and pinFirst
//	25: smart shelf rule preview (POST /shelves/preview)
//	26: Downloader.FilesMissing and POST /downloads/forget-missing
//	27: GET /server-backups/status; installing the installed version of a
//	    plugin again repairs its module file
//	28: ImportPreferParam; without it an import keeps the caller's own values
//	29: GET /downloads/completed, queue receipts, device downloads in shelf evaluation, and MangaSummary.EverRead
//	30: POST /downloads/completed/delete checks the confirmed task before deletion
//	31: GET /downloads/completed/{id}/pages?taskId=… and its image URLs
//	    read only the confirmed download, without cache or source fallback
//	32: POST /trackers/{id}/authorize and TrackerLogin.RequireState for
//	    per-user OAuth state and PKCE
const Level = 32

type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// APILevel is the server's Level.
	APILevel      int  `json:"apiLevel"`
	AuthRequired  bool `json:"authRequired"`
	SetupRequired bool `json:"setupRequired"` // no account exists yet
	// InstanceID names this server's data and stays the same across restarts
	// and address changes; a full server backup restores it. Clients key what
	// they keep locally about this server by it.
	InstanceID string `json:"instanceId"`
}

type User struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"` // "admin" or "user"
	IsLocal   bool      `json:"isLocal"`
	CreatedAt time.Time `json:"createdAt"`
}

// Credentials is the body of login.
type Credentials struct {
	Name     string `json:"name"`
	Password string `json:"password"`
}

// SetupRequest is the body of first-run setup: the first admin's
// credentials and the setup token the server wrote into its data
// directory.
type SetupRequest struct {
	Credentials
	SetupToken string `json:"setupToken"`
}

// Health is served without authentication while the server is up.
type Health struct {
	Status string `json:"status"` // "ok"
}

// Session is returned by login, setup and refresh. ExpiresIn is the access
// token's lifetime in seconds.
type Session struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	User         User   `json:"user"`
}

// RefreshRequest rotates a session. The refresh token presented stays
// valid until the one it is exchanged for is used, so a client that lost
// the reply can retry with it; retrying voids the lost reply's refresh token.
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

const (
	RatingSafe  = "safe"
	RatingMixed = "mixed"
	RatingAdult = "adult"
)

// Source is a site in one language. A foreign source is known only from an
// imported backup; it, and a plugin source whose plugin is not installed,
// is not Available: its manga stay readable but cannot be refreshed.
type Source struct {
	ID            int64  `json:"id"`
	Key           string `json:"key"`
	Kind          string `json:"kind"` // "plugin", "foreign" or "local"
	Name          string `json:"name"`
	Lang          string `json:"lang"`
	ContentRating string `json:"contentRating"`
	NSFW          bool   `json:"nsfw"` // Mixed or Adult, for earlier clients.
	Plugin        string `json:"plugin,omitempty"`
	Available     bool   `json:"available"`
	// IconURL is the serving plugin's icon (an authenticated GET); empty
	// when it ships none.
	IconURL string `json:"iconUrl,omitempty"`
	// MihonIDs are the Mihon source ids the source answers to, as decimal
	// strings: a manga on it is the manga with the same URL on a Mihon or
	// Suwayomi source of one of these ids. Listed by GET /sources.
	MihonIDs []string `json:"mihonIds,omitempty"`
	// Listed by GET /sources for available sources.
	HasLatest bool    `json:"hasLatest,omitempty"`
	Filters   []Field `json:"filters,omitempty"`
	// Login is the form an admin fills to log the source in to a site
	// account (POST /sources/{id}/login): text and secret fields. Listed
	// by GET /sources for available sources that have one.
	Login []Field `json:"login,omitempty"`
}

// SourceLogin is the filled login form of a source, by field key. Shiki
// hands it to the source and stores only what the source gets for it,
// such as a token, as secret settings: clearing those logs out.
type SourceLogin struct {
	Values map[string]string `json:"values"`
}

// Field is a search filter or a source preference. Values are strings
// keyed by Key, one flat map even for fields in groups:
//
//   - select: one option value
//   - text, secret: any text; a secret preference reads back empty
//   - toggle: "true" or "false"
//   - multi: a JSON array of distinct option values, such as ["zh","en"]
//
// Filters may also be:
//
//   - tristate: "ignore", "include" or "exclude"
//   - sort: "<option value>:asc" or ":desc", or "" for the site's order
//   - group: Fields shown together under Name; no value of its own
//   - header (a heading) and separator (a line): no value, maybe no key
type Field struct {
	Key     string   `json:"key,omitempty"`
	Type    string   `json:"type"`
	Name    string   `json:"name,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Options []Option `json:"options,omitempty"`
	Default string   `json:"default,omitempty"`
	Fields  []Field  `json:"fields,omitempty"`
}

type Option struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

// Browse listings.
const (
	ListingPopular = "popular"
	ListingLatest  = "latest"
	ListingSearch  = "search"
)

// BrowseRequest asks a source for one page of a listing. Page starts at 1;
// Query and Filters apply to search.
type BrowseRequest struct {
	Listing string            `json:"listing"`
	Page    int               `json:"page"`
	Query   string            `json:"query,omitempty"`
	Filters map[string]string `json:"filters,omitempty"`
}

// BrowsePage holds the listed manga, already stored with ids.
type BrowsePage struct {
	Manga   []Manga `json:"manga"`
	HasNext bool    `json:"hasNext"`
}

// Page is one image of a chapter. URL is an opaque server path; fetch it
// like any other request. Images carry strong ETags.
type Page struct {
	Index int    `json:"index"`
	URL   string `json:"url"`
}

// Setting is a source preference with its value. Secret values are never
// returned; Set tells whether one is stored.
type Setting struct {
	Field
	Value string `json:"value"`
	Set   bool   `json:"set"`
}

// Repo is a plugin repository, pinned to its public key.
type Repo struct {
	ID        int64  `json:"id"`
	URL       string `json:"url"`
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
	// Fingerprint is "SHA256:" and the unpadded base64 SHA-256 of the raw
	// public key.
	Fingerprint string       `json:"fingerprint"`
	FetchedAt   *time.Time   `json:"fetchedAt"`
	Plugins     []RepoPlugin `json:"plugins"`
}

type RepoPlugin struct {
	ID        string         `json:"id"`
	Version   string         `json:"version"`
	Sources   []PluginSource `json:"sources"`
	Installed string         `json:"installed,omitempty"` // installed version
	// IconURL is the icon the listed version ships (an authenticated GET,
	// admins only); empty when the repository lists none.
	IconURL string `json:"iconUrl,omitempty"`
}

// AddRepoRequest adds a plugin repository. Without PublicKey the server
// takes the key the repository publishes as repo.pub beside its index and
// pins it, which needs an https URL and trusts the server on first use; a
// key obtained from the publisher by other means is stronger.
type AddRepoRequest struct {
	URL       string `json:"url"`
	PublicKey string `json:"publicKey,omitempty"`
}

// RepoKeyRequest replaces a repository's pinned key. PublicKey must verify
// the index served now; Replaces is the key pinned until then.
type RepoKeyRequest struct {
	PublicKey string `json:"publicKey"`
	Replaces  string `json:"replaces"`
}

// Plugin is an installed plugin. RepoID is 0 for one installed from a file.
type Plugin struct {
	ID          string         `json:"id"`
	Version     string         `json:"version"`
	RepoID      int64          `json:"repoId"`
	Latest      string         `json:"latest,omitempty"` // newer version its repository lists
	IconURL     string         `json:"iconUrl,omitempty"`
	Sources     []PluginSource `json:"sources"`
	InstalledAt time.Time      `json:"installedAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
}

type PluginSource struct {
	Key           string   `json:"key"`
	Name          string   `json:"name"`
	Lang          string   `json:"lang"`
	ContentRating string   `json:"contentRating"`
	NSFW          bool     `json:"nsfw,omitempty"`
	Hosts         []string `json:"hosts,omitempty"`
	MihonIDs      []string `json:"mihonIds,omitempty"`
}

type InstallRequest struct {
	RepoID int64  `json:"repoId"`
	ID     string `json:"id"`
}

// InstallResult reports an install or update. MovedManga counts manga of
// imported backups the plugin's sources took over.
type InstallResult struct {
	Plugin      Plugin   `json:"plugin"`
	MovedManga  int      `json:"movedManga"`
	MergedManga int      `json:"mergedManga"`
	Released    []string `json:"released,omitempty"` // source keys no longer served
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
	Status       int      `json:"status"`       // Mihon numbering
	ThumbnailURL string   `json:"thumbnailUrl"` // as the source gives it
	// WebURL is the manga's page on its site, an absolute http or https
	// URL to open in a browser; empty when the source does not say.
	WebURL string `json:"webUrl,omitempty"`
	// Cover is the opaque server path of the cover image, empty when the
	// manga has none. It changes when the source's cover does.
	Cover       string `json:"cover"`
	Initialized bool   `json:"initialized"`
}

// Category.Preset identifies a deletable default ("favorite", "later" or
// "discarded"). ShelfPolicy.quickButton shows a detail-page shortcut and
// pinFirst sorts members first in the library, regardless of preset.
type Category struct {
	Icon                string `json:"icon"`
	ID                  int64  `json:"id"`
	Name                string `json:"name"`
	Sort                int    `json:"sort"`
	Flags               int64  `json:"flags"`
	Preset              string `json:"preset,omitempty"`
	ShowInBar           bool   `json:"showInBar"`
	AllowOutsideLibrary bool   `json:"allowOutsideLibrary"`
	// Revision changes on every edit; send it back in CategoryPatch.Revision.
	Revision    int64           `json:"revision"`
	ShelfPolicy map[string]bool `json:"shelfPolicy,omitempty"`
	// IncludeInUpdate is unset, include or exclude: if any category is
	// included, an update of the whole library refreshes only manga in an
	// included one, and never manga in an excluded one.
	IncludeInUpdate string `json:"includeInUpdate"`
	// IncludeInDownload is unset, include or exclude, likewise picking
	// whose new chapters download automatically for users who turned
	// that on.
	IncludeInDownload string `json:"includeInDownload"`
}

// CategoryRequest creates a category. Set its shelf fields afterwards with a
// CategoryPatch carrying the returned revision.
type CategoryRequest struct {
	Icon string `json:"icon,omitempty"`
	Name string `json:"name"`
}

// CategoryPatch changes the given fields of a category. Changing ShowInBar,
// AllowOutsideLibrary or ShelfPolicy requires Revision, the revision last
// read: a missing one is rejected with 400 and a stale one with 409. Name,
// Flags and the inclusions can still be changed without it. ShelfPolicy is
// tristate: nil leaves the policy unchanged, while a non-nil map (including an
// empty map) replaces the whole JSON policy so omitted keys become false
// (keeping AllowOutsideLibrary unless specified); an unknown key is rejected
// with 400. Sending conflicting values for AllowOutsideLibrary and
// ShelfPolicy["allowOutsideLibrary"] is rejected with 400. Turning
// AllowOutsideLibrary off drops the category's members outside the library.
type CategoryPatch struct {
	// Omit Icon to keep it or send an empty string to clear it.
	Icon                *string         `json:"icon,omitempty"`
	Name                *string         `json:"name,omitempty"`
	Flags               *int64          `json:"flags,omitempty"`
	IncludeInUpdate     *string         `json:"includeInUpdate,omitempty"`
	IncludeInDownload   *string         `json:"includeInDownload,omitempty"`
	ShowInBar           *bool           `json:"showInBar,omitempty"`
	AllowOutsideLibrary *bool           `json:"allowOutsideLibrary,omitempty"`
	ShelfPolicy         map[string]bool `json:"shelfPolicy,omitzero"`
	Revision            *int64          `json:"revision,omitempty"`
}

// CategoryOrder lists each of the caller's categories once, in the new
// order.
type CategoryOrder struct {
	IDs []int64 `json:"ids"`
}

// MangaSummary is what a list of manga shows of each one for the caller.
// Chapter counts and the latest chapter times leave out chapters the source
// no longer lists. EverRead and LastReadAt include them. A read flag,
// a positive page position or a recorded reading time sets EverRead.
type MangaSummary struct {
	Manga           Manga      `json:"manga"`
	InLibrary       bool       `json:"inLibrary"`
	ChapterCount    int        `json:"chapterCount"`
	UnreadCount     int        `json:"unreadCount"`
	DownloadedCount int        `json:"downloadedCount"`
	EverRead        bool       `json:"everRead"`
	LastReadAt      *time.Time `json:"lastReadAt"`
	// LastReadChapter is the listed chapter with the latest recorded
	// reading time, nil if no listed chapter has one.
	LastReadChapter *ChapterRef `json:"lastReadChapter"`
	// FirstUnreadChapter is where reading goes on: the first chapter in
	// reading order (the last in source order) still listed by the source
	// and not read, nil when there is none.
	FirstUnreadChapter *UnreadChapter `json:"firstUnreadChapter"`
	// LatestFetchedAt is when the newest chapter was first seen.
	LatestFetchedAt *time.Time `json:"latestFetchedAt"`
	// LatestUploadedAt is the newest chapter date the source gave.
	LatestUploadedAt *time.Time `json:"latestUploadedAt"`
}

// ChapterRef names a chapter without its contents.
type ChapterRef struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Number float64 `json:"number"` // -1 when unknown
}

// UnreadChapter is a chapter not read yet, with what resuming it takes.
type UnreadChapter struct {
	ChapterRef
	PageCount int          `json:"pageCount"` // 0 until its pages were loaded
	State     ChapterState `json:"state"`
}

type LibraryEntry struct {
	MangaSummary
	AddedAt    time.Time `json:"addedAt"`
	Categories []int64   `json:"categories"` // empty: default category
}

// MangaSummariesRequest asks for the summaries of up to 10 000 manga.
type MangaSummariesRequest struct {
	IDs []int64 `json:"ids"`
}

// MihonManga names a manga the way Mihon-family servers and backups do: by
// the Mihon id its source answers to and its URL on that source.
type MihonManga struct {
	Source int64 `json:"source,string"`
	// SourceName names the source Shiki records for a Mihon id it does not
	// know yet; such a source keeps its manga readable but cannot refresh.
	SourceName   string `json:"sourceName,omitempty"`
	URL          string `json:"url"`
	Title        string `json:"title,omitempty"`
	ThumbnailURL string `json:"thumbnailUrl,omitempty"`
}

// ResolveMangaRequest asks for the Shiki ids of up to MaxBatch manga known
// on another server, adding the ones Shiki lacks. A known manga keeps its
// details; Title and ThumbnailURL only fill empty ones. Nothing is added
// to the caller's library.
type ResolveMangaRequest struct {
	Manga []MihonManga `json:"manga"`
}

// ResolvedManga lists the ids in request order.
type ResolvedManga struct {
	IDs []int64 `json:"ids"`
}

// MangaIDs names manga for a batch: library removal (up to MaxBatch), listing
// available chapters (MaxChaptersOf), or reading samples (MaxSampleManga).
type MangaIDs struct {
	IDs []int64 `json:"ids"`
}

// ChangeCategories puts every manga (all in the caller's library) into
// the categories in Add and takes it out of those in Remove, all or
// nothing.
type ChangeCategories struct {
	MangaIDs []int64 `json:"mangaIds"`
	Add      []int64 `json:"add,omitempty"`
	Remove   []int64 `json:"remove,omitempty"`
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
	Downloaded  bool         `json:"downloaded"`
	State       ChapterState `json:"state"`
	// Meta is the caller's chapter meta. Manga details and history fill
	// it; chapter listings for bulk actions leave it out.
	Meta map[string]string `json:"meta,omitempty"`
}

type MangaDetail struct {
	Manga      Manga     `json:"manga"`
	Source     Source    `json:"source"`
	InLibrary  bool      `json:"inLibrary"`
	Categories []int64   `json:"categories"`
	Chapters   []Chapter `json:"chapters"` // in source order
}

// PatchChapters changes the listed fields of several chapters' states;
// omitted fields stay as they are. ReadAt records a read at that time,
// which must be after 1970 and before the year 10000 (UTC). A time ahead of
// the server's clock is recorded as the time the request arrives. A read
// older than the chapter's last one, such as one a device uploads late, keeps
// that time and its LastPage.
// LastPage is 0-based. Changing Read preserves past reading activity. The
// history delete endpoint clears it explicitly.
type PatchChapters struct {
	ChapterIDs []int64    `json:"chapterIds"`
	Read       *bool      `json:"read,omitempty"`
	Bookmarked *bool      `json:"bookmarked,omitempty"`
	LastPage   *int       `json:"lastPage,omitempty"`
	ReadAt     *time.Time `json:"readAt,omitempty"`
}

// ChaptersPatched answers PATCH /chapters/state with the unread count of
// each manga the chapters belong to, after the change.
type ChaptersPatched struct {
	Manga []MangaUnread `json:"manga"`
}

type MangaUnread struct {
	ID          int64 `json:"id"`
	UnreadCount int   `json:"unreadCount"`
}

// HistoryEntry is a read chapter and its manga. Chapter.Meta holds the
// caller's meta of the chapter.
type HistoryEntry struct {
	Manga   Manga   `json:"manga"`
	Chapter Chapter `json:"chapter"`
}

// HistoryDelete is the body of POST /history/delete: exactly one of
// ChapterIDs, MangaIDs (every chapter of each) and All. An empty list
// deletes nothing, including when both lists are explicitly empty. Deleting history
// forgets when the chapters were read, so they also leave the day counts
// of stats; whether they are read, the last page and bookmarks stay.
type HistoryDelete struct {
	ChapterIDs []int64 `json:"chapterIds"`
	MangaIDs   []int64 `json:"mangaIds"`
	All        bool    `json:"all,omitempty"`
}

type HistoryDeleted struct {
	// Cleared counts the chapters that left history.
	Cleared int `json:"cleared"`
}

// HistoryPage is one page of history, newest first. Pass Next as the
// cursor for the following page; it is empty on the last page.
type HistoryPage struct {
	Entries []HistoryEntry `json:"entries"`
	Next    string         `json:"next"`
}

// ServerBackup is a full server backup: database and plugin modules,
// with password hashes and secret source settings but no login sessions.
// Admins only.
type ServerBackup struct {
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
	Auto      bool      `json:"auto"` // made on schedule and pruned by it
}

// ServerBackupStatus tells how server backups are going. Admins only.
type ServerBackupStatus struct {
	// LastFailure is absent once a backup succeeds, by hand or on schedule,
	// and after a restart until one fails. Failed scheduled backups are
	// tried again within the hour.
	LastFailure *ServerBackupFailure `json:"lastFailure,omitempty"`
}

type ServerBackupFailure struct {
	At   time.Time `json:"at"`
	Auto bool      `json:"auto"` // the backup was on schedule
	// DamagedPlugins lists plugins whose module files were missing or
	// damaged; no backup is made without them. Installing the same version
	// again repairs one. Empty when the backup failed for another reason.
	DamagedPlugins []string `json:"damagedPlugins,omitempty"`
}

// ReadingSession is one visit to a chapter. Keep SessionID, ChapterID,
// and StartedAt stable across checkpoints and offline retries. Start a new
// session on a new visit, including a reread. SessionID is scoped to the
// caller and takes 1 to 128 ASCII letters, digits, underscores or hyphens
// (a UUID works). Reports without an ID use chapter and start time for
// compatibility. An ID is required to report any of the optional details.
//
// Times use millisecond precision, must be after the Unix epoch, and can
// be at most five minutes ahead of the server. DurationMs is cumulative
// active reading time, at most one day. The server keeps the longest
// reported duration and unions the reported pages. Pause and background
// time count toward the wall-clock interval but not toward DurationMs.
// When the reader cannot observe the end, leave EndedAt absent.
type ReadingSession struct {
	ChapterID   int64        `json:"chapterId"`
	StartedAt   time.Time    `json:"startedAt"`
	DurationMs  int64        `json:"durationMs"`
	SessionID   string       `json:"sessionId,omitempty"`
	EndedAt     *time.Time   `json:"endedAt,omitempty"`     // actual end, if observed
	CompletedAt *time.Time   `json:"completedAt,omitempty"` // when the reader observed completion
	PageCount   *int         `json:"pageCount,omitempty"`   // total at the time of reading, 1 to 10000
	Pages       *[]PageRange `json:"pages,omitempty"`       // nil is unknown, [] is a known empty set
}

// PageRange covers zero-based page indexes in [Start, End). Report at most
// 256 ranges in one session update, with End at most 10000 and no greater
// than PageCount when known. Record pages that enter the active reader's
// reading viewport, including either page of a spread and pages reached by
// scrolling. Preloaded images and manual read-status changes are separate
// from reading. CompletedAt records at most one completion per session.
type PageRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type ReadingSessions struct {
	Sessions []ReadingSession `json:"sessions"`
}

// ReadingRecorded reports sessions of chapters that no longer exist, which
// were dropped; the client should not send them again.
type ReadingRecorded struct {
	Skipped int `json:"skipped"`
}

type ReadingEntry struct {
	ReadingSession
	MangaID  int64 `json:"mangaId"`
	SourceID int64 `json:"sourceId"`
}

// ReadingSample pairs active time with the number of distinct observed
// pages in one session. Sessions without page observations are omitted,
// but an explicitly empty set yields zero. PageCount is the optional
// chapter size at the time of reading. SessionID can link local reader
// preferences to a visit; the server does not infer reading mode.
type ReadingSample struct {
	MangaID       int64     `json:"mangaId"`
	SourceID      int64     `json:"sourceId"`
	ChapterID     int64     `json:"chapterId"`
	SessionID     string    `json:"sessionId"`
	StartedAt     time.Time `json:"startedAt"`
	DurationMs    int64     `json:"durationMs"`
	ObservedPages int       `json:"observedPages"`
	PageCount     *int      `json:"pageCount,omitempty"`
}

// ReadingPage lists the caller's reported sessions newest first. Imported
// cumulative durations have no session details and are available in Stats.
type ReadingPage struct {
	Entries []ReadingEntry `json:"entries"`
	Next    string         `json:"next"` // empty at the end
}

// Stats sums up the caller's library and activity. The library is a current
// snapshot. DurationMs and Sessions include remaining imported time.
// ChaptersRead is the legacy count based on the current last-read time.
type Stats struct {
	Library      LibraryStats  `json:"library"`
	DurationMs   int64         `json:"durationMs"`
	Sessions     int           `json:"sessions"`
	ChaptersRead int           `json:"chaptersRead"`
	Days         []DayStats    `json:"days"` // oldest first, only days with reading
	TopManga     []MangaTime   `json:"topManga"`
	TopWorks     []WorkTime    `json:"topWorks,omitempty"` // populated by groupBy=work
	Reading      ReadingTotals `json:"reading"`
}

// ReadingActivity counts reported sessions, observed pages, and actual
// completion events. Sessions and pages belong to the start day in the
// requested offset. Completions belong to the day they happened.
// SessionsWithPages counts sessions with known page data. The page
// total adds the size of each session's page set, so rereads count again.
type ReadingActivity struct {
	ReportedSessions  int   `json:"reportedSessions"`
	SessionsWithPages int   `json:"sessionsWithPages"`
	PagesRead         int64 `json:"pagesRead"`
	Completions       int   `json:"completions"`
}

type ReadingTotals struct {
	ReadingActivity
	UniquePages      int64      `json:"uniquePages"`                // distinct (chapter ID, page index) pairs across the window
	FirstCompletedAt *time.Time `json:"firstCompletedAt,omitempty"` // earliest known completion in the window
}

type LibraryStats struct {
	Manga      int `json:"manga"`
	Finished   int `json:"finished"` // every listed chapter read
	Chapters   int `json:"chapters"`
	Read       int `json:"read"`
	Downloaded int `json:"downloaded"`
}

type DayStats struct {
	Date         string          `json:"date"` // YYYY-MM-DD at the requested UTC offset
	DurationMs   int64           `json:"durationMs"`
	ChaptersRead int             `json:"chaptersRead"`
	Reading      ReadingActivity `json:"reading"`
}

type MangaTime struct {
	Manga      Manga `json:"manga"`
	DurationMs int64 `json:"durationMs"`
}

// WorkTime ranks a work using its primary manga, or an unassociated
// source manga when WorkID is zero.
type WorkTime struct {
	WorkID     int64 `json:"workId,omitempty"`
	Manga      Manga `json:"manga"`
	DurationMs int64 `json:"durationMs"`
}

// MigrateRequest moves the caller's data on a manga to TargetID, usually
// the same series on another source. The target's chapters are refreshed
// first. RemoveOld takes the old manga out of the library, clears its
// sukimi.favorite, sukimi.later, and sukimi.tags marks (while keeping
// sukimi.nsfw so browse/search covers stay masked), and takes its
// chapters whose data a target chapter took out of history, where they
// would show twice; whether they are read, pages and bookmarks stay either
// way.
type MigrateRequest struct {
	TargetID  int64 `json:"targetId"`
	RemoveOld bool  `json:"removeOld"`
}

// MigrateResult says how chapters matched by number. The server migrates
// and merges sukimi.favorite, sukimi.later, sukimi.tags, and sukimi.nsfw
// global work marks automatically; any other global meta keys that embed
// the old manga id remain the client's to re-key.
type MigrateResult struct {
	MangaID    int64 `json:"mangaId"`
	TargetID   int64 `json:"targetId"`
	Matched    int   `json:"matched"`    // target chapters that took over an old chapter's state
	MarkedRead int   `json:"markedRead"` // unmatched target chapters below the last read number
	Unmatched  int   `json:"unmatched"`  // old chapters with state and no counterpart
}

// UpdateEntry is a chapter that appeared in a manga of the library.
type UpdateEntry struct {
	Manga   Manga   `json:"manga"`
	Chapter Chapter `json:"chapter"`
}

// UpdatesPage is one page of new chapters, newest first. Chapters count as
// new when first seen after their manga joined the library, except the
// first chapter list ever fetched for a manga. Pass Next as the cursor for
// the following page; it is empty on the last page.
type UpdatesPage struct {
	Entries []UpdateEntry `json:"entries"`
	Next    string        `json:"next"`
}

// LibraryUpdateRequest starts a library update. CategoryID limits it to
// one category, 0 meaning manga in no category; omitted updates the
// manga the categories' IncludeInUpdate lets in. The caller's skip
// settings apply either way.
type LibraryUpdateRequest struct {
	CategoryID *int64 `json:"categoryId,omitempty"`
}

// LibraryUpdateStatus is the caller's view of library updates.
type LibraryUpdateStatus struct {
	// LastUpdatedAt is when the caller's library was last fully checked
	// for new chapters, by their own update or the scheduled one; nil if
	// never.
	LastUpdatedAt *time.Time `json:"lastUpdatedAt"`
	// Running lists the "library.update" jobs running that the caller
	// sees: their own and the shared scheduled one.
	Running []Job `json:"running"`
}

// LibraryUpdateResult is the result of a "library.update" job.
type LibraryUpdateResult struct {
	Refreshed   int `json:"refreshed"`
	NewChapters int `json:"newChapters"`
	// Skipped counts manga the caller's skip settings left out.
	Skipped int `json:"skipped"`
	// Unavailable counts manga whose source no installed plugin serves.
	Unavailable int `json:"unavailable"`
	// FailedCount includes the manga left for the next update because
	// their source kept timing out.
	FailedCount int `json:"failedCount"`
	// Failed lists the failures of the caller's own update. The shared
	// scheduled update spans every user's library and lists none.
	Failed []LibraryUpdateFailure `json:"failed"`
}

type LibraryUpdateFailure struct {
	MangaID int64  `json:"mangaId"`
	Title   string `json:"title"`
	Error   string `json:"error"`
}

// ServerSettings are the server-wide settings, which only an admin may
// read and change. Changes take effect without a restart: at once, except
// that running library updates and downloads finish as they started.
type ServerSettings struct {
	// BackupIntervalHours makes a full server backup that often, timed
	// from the newest scheduled one; 0 (the default) for none.
	BackupIntervalHours int `json:"backupIntervalHours"`
	// BackupKeep is how many scheduled backups to keep (default 7).
	BackupKeep int `json:"backupKeep"`
	// LibraryUpdateIntervalHours updates every user's library that often,
	// at least 6; 0 (the default) for never. Each user's IncludeInUpdate
	// and skip settings pick what of their library takes part.
	LibraryUpdateIntervalHours int `json:"libraryUpdateIntervalHours"`
	// UpdateSourcesAtOnce is how many sources a library update asks at
	// once, 1 to 10 (default 3), from the next update on; one source's
	// manga go one by one, also across updates running at the same time.
	UpdateSourcesAtOnce int `json:"updateSourcesAtOnce"`
	// DownloadsAtOnce is how many chapters download at once, 1 to 10
	// (default 3), never two of one source. Lowering it lets running
	// downloads finish.
	DownloadsAtOnce int `json:"downloadsAtOnce"`
	// ImageCacheMiB caps the image cache, at least 64 (default 1024).
	ImageCacheMiB int `json:"imageCacheMiB"`
	// DownloadsMaxMiB caps the space finished downloads take: once they
	// take that much, no download starts (Downloader.Full) until some are
	// deleted or the cap is raised. Running downloads finish, so the
	// total can pass the cap by up to DownloadsAtOnce chapters; lowering
	// it below what is used deletes nothing. 0 (the default) for no cap,
	// else at least 64.
	DownloadsMaxMiB int `json:"downloadsMaxMiB"`
	// Proxy carries every request the server makes: plugin requests,
	// images, plugin repositories and trackers. It is scheme://host:port
	// with scheme http, https, socks5 or socks5h, without credentials; ""
	// (the default) goes direct. It applies from the next request. Every
	// request is tunnelled (HTTP CONNECT or SOCKS5), plain HTTP included,
	// so an HTTP proxy must allow CONNECT to port 80 as well as to 443.
	// Plugin requests and images still may not reach this machine or
	// private networks: their names are resolved by the server and the
	// proxy is handed the checked address. The server's own requests hand
	// the proxy the name, except through socks5, which resolves names on
	// the server.
	Proxy string `json:"proxy"`
	// PluginFakeIP lets plugin requests and images reach 198.18.0.0/15,
	// the range fake-IP proxies (Clash and the like, in TUN or fake-ip DNS
	// mode) answer every name with; without it nothing resolves to a
	// public address on such a machine and every source fails. The proxy
	// then resolves the name itself, so a site whose name leads to this
	// machine or a private network is no longer refused. Default false.
	PluginFakeIP bool `json:"pluginFakeIP"`
}

// ServerSettingsPatch changes the given server settings, all or none.
type ServerSettingsPatch struct {
	BackupIntervalHours        *int    `json:"backupIntervalHours,omitempty"`
	BackupKeep                 *int    `json:"backupKeep,omitempty"`
	LibraryUpdateIntervalHours *int    `json:"libraryUpdateIntervalHours,omitempty"`
	UpdateSourcesAtOnce        *int    `json:"updateSourcesAtOnce,omitempty"`
	DownloadsAtOnce            *int    `json:"downloadsAtOnce,omitempty"`
	ImageCacheMiB              *int    `json:"imageCacheMiB,omitempty"`
	DownloadsMaxMiB            *int    `json:"downloadsMaxMiB,omitempty"`
	Proxy                      *string `json:"proxy,omitempty"`
	PluginFakeIP               *bool   `json:"pluginFakeIP,omitempty"`
}

// UserSettings are the caller's own settings that the server acts on.
// Settings only a client reads belong in meta.
type UserSettings struct {
	// UpdateDefaultCategory is IncludeInUpdate for manga in no category.
	UpdateDefaultCategory string `json:"updateDefaultCategory"`
	// Library updates skip manga that are completed, that have unread
	// chapters, or that have chapters none of which was read. All three
	// default to true, as in Mihon.
	UpdateSkipCompleted bool `json:"updateSkipCompleted"`
	UpdateSkipUnread    bool `json:"updateSkipUnread"`
	// SmartUpdates defers eligible scheduled checks outside predicted release windows.
	// Manual refresh and existing category and skip rules are unchanged.
	SmartUpdates        bool `json:"smartUpdates"`
	UpdateSkipUnstarted bool `json:"updateSkipUnstarted"`

	// AutoDownload (default false) queues the new chapters any refresh
	// finds (a library update, scheduled or not, or a single manga's) in
	// manga of the caller's library that the categories'
	// IncludeInDownload lets in. Chapters of a manga's first chapter list
	// and chapters that took over a vanished one are not new.
	AutoDownload bool `json:"autoDownload"`
	// DownloadDefaultCategory is IncludeInDownload for manga in no
	// category.
	DownloadDefaultCategory string `json:"downloadDefaultCategory"`
	// AutoDownloadSkipUnread (default true) downloads nothing for a manga
	// with unread chapters besides the new ones.
	AutoDownloadSkipUnread bool `json:"autoDownloadSkipUnread"`
	// Favorites and a server-evaluable shelf extend category inclusion.
	// Explicit category exclusions take precedence. Zero disables the shelf.
	AutoDownloadFavorites bool  `json:"autoDownloadFavorites"`
	AutoDownloadShelfID   int64 `json:"autoDownloadShelfId"`
	// AutoDownloadLimit caps how many chapter numbers download per
	// refresh, oldest first, 0 (the default) to 1000 with 0 for no cap.
	// Chapters sharing a number (one per scanlator) download together.
	AutoDownloadLimit int `json:"autoDownloadLimit"`
	// AutoDownloadIgnoreReuploads (default false) leaves out new chapters
	// numbered below the highest number the source listed before.
	AutoDownloadIgnoreReuploads bool `json:"autoDownloadIgnoreReuploads"`

	// DeleteAfterRead (default false) deletes a chapter's download once the
	// caller finishes it in a reader: PATCH /chapters with read true and a
	// readAt. Marking chapters read without readAt (by hand, in bulk, from
	// a tracker) deletes nothing. Downloads are shared, so a download goes
	// only when everyone who has the manga in their library, directly or
	// as an edition of a work in their library, has this on and has read
	// the chapter, nobody bookmarked it, and the source still lists it.
	DeleteAfterRead bool `json:"deleteAfterRead"`
}

// UserSettingsPatch changes the given settings of the caller.
type UserSettingsPatch struct {
	UpdateDefaultCategory       *string `json:"updateDefaultCategory,omitempty"`
	UpdateSkipCompleted         *bool   `json:"updateSkipCompleted,omitempty"`
	UpdateSkipUnread            *bool   `json:"updateSkipUnread,omitempty"`
	SmartUpdates                *bool   `json:"smartUpdates,omitempty"`
	UpdateSkipUnstarted         *bool   `json:"updateSkipUnstarted,omitempty"`
	AutoDownload                *bool   `json:"autoDownload,omitempty"`
	DownloadDefaultCategory     *string `json:"downloadDefaultCategory,omitempty"`
	AutoDownloadSkipUnread      *bool   `json:"autoDownloadSkipUnread,omitempty"`
	AutoDownloadFavorites       *bool   `json:"autoDownloadFavorites,omitempty"`
	AutoDownloadShelfID         *int64  `json:"autoDownloadShelfId,omitempty"`
	AutoDownloadLimit           *int    `json:"autoDownloadLimit,omitempty"`
	AutoDownloadIgnoreReuploads *bool   `json:"autoDownloadIgnoreReuploads,omitempty"`
	DeleteAfterRead             *bool   `json:"deleteAfterRead,omitempty"`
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
	// MissingTrackers are trackers the backup has entries for that the
	// caller is not logged in to (or whose login expired). The entries
	// still import; they sync once the caller logs in. Trackers Shiki does
	// not support are not listed: their entries are kept as they are.
	MissingTrackers []MissingTracker `json:"missingTrackers"`
	// MetaAccounts lists, in ascending order, the Suwayomi account numbers
	// the backup's numbered Sukimi chapter bookmarks carry, so a client can
	// offer them for ImportMetaAccountParam. It is empty when the backup
	// has no numbered bookmarks: that says nothing about the login, since
	// an account may simply have none. It needs API level 4.
	MetaAccounts []int64 `json:"metaAccounts"`
}

type MissingTracker struct {
	ID   int64  `json:"id"` // Mihon's tracker id
	Name string `json:"name"`
}

type ImportFailure struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	Error string `json:"error"`
}

// ImportMetaAccountParam is the query parameter of POST /backup/import
// naming the Suwayomi account a backup was taken as, a number from 0.
// Only that account's per-account Sukimi chapter meta becomes the user's
// own, and ImportResult.MetaAccounts stays empty. Without it, the backup
// decides: a single account is taken as the user's. Servers below level 2
// ignore it.
const ImportMetaAccountParam = "metaAccount"

// ImportPreferParam is the query parameter of POST /backup/import saying
// whose value stands where the caller and the backup both have one:
// ImportPreferCurrent, the default, or ImportPreferBackup. It applies to
// metadata, such as tags, NSFW marks and per-manga reader settings, and to
// the join times of favorites and later. A value the caller has removed
// counts as missing, so the backup fills it in. Reading progress, page
// bookmarks and category memberships add up either way, and the marks of a
// work, which a backup cannot hold, stay as they are.
//
// It needs API level 28. Servers below it ignore the parameter and always
// prefer the backup.
const ImportPreferParam = "prefer"

// Values of ImportPreferParam.
const (
	ImportPreferCurrent = "current"
	ImportPreferBackup  = "backup"
)

// BackupExportPreview is the answer of GET /backup/export/preview: what a
// Mihon-compatible export would leave out before it runs. Skipped counts
// manga whose source has no Mihon id; SkippedTitles lists up to 100 of
// their titles in manga id order, and Truncated says more are skipped than
// listed. The count is advisory: the file's X-Shiki-Skipped header is the
// actual number after export. WorksOmitted counts the user's works whose
// grouping and primary source can only be preserved in a Shiki server backup.
// WorkMarksOmitted counts those works with a saved mark or explicit clear.
type BackupExportPreview struct {
	Skipped          int      `json:"skipped"`
	SkippedTitles    []string `json:"skippedTitles"`
	Truncated        bool     `json:"truncated"`
	WorksOmitted     int      `json:"worksOmitted"`
	WorkMarksOmitted int      `json:"workMarksOmitted"`
	// OutsideLibraryOmitted counts shelf memberships of manga outside the
	// library, which a Mihon backup cannot hold.
	OutsideLibraryOmitted int `json:"outsideLibraryOmitted"`
}

type ImportResult struct {
	Manga           int             `json:"manga"`
	Chapters        int             `json:"chapters"`
	Failed          []ImportFailure `json:"failed"`
	OrphanHistory   int             `json:"orphanHistory"`
	UnknownCategory int             `json:"unknownCategory"`
	// MetaAccounts lists the Suwayomi account numbers found on Sukimi's
	// per-account chapter meta (sukimi.pageBookmarks.<account>) when there
	// were several and the import did not name one: those keys were kept
	// as they are. With a single or named account, each of its keys also
	// gets a bare copy, which is what Sukimi reads on Shiki.
	MetaAccounts []int64 `json:"metaAccounts,omitempty"`
	// MetaAccountWarning is set when the import named a Suwayomi account
	// that the backup has numbered bookmarks for other accounts but not
	// for it. The import succeeded and no one else's bookmarks were made
	// the user's own; the numbered keys stayed as they are. It is empty
	// when the backup has no numbered bookmarks at all, since the named
	// account may simply have none. It needs API level 4.
	MetaAccountWarning string `json:"metaAccountWarning,omitempty"`
}

// Job states.
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// Job is a background task owned by one user, shared by all users, or shared
// among admins.
type Job struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"` // e.g. "backup.import"
	State string `json:"state"`
	// Shared jobs are server-wide tasks rather than one user's own: either
	// visible to every user (such as the scheduled library update) or visible
	// only to admins (such as downloads.verify and local.scan).
	Shared     bool            `json:"shared"`
	Done       int             `json:"done"`
	Total      int             `json:"total"`
	Error      string          `json:"error,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	StartedAt  time.Time       `json:"startedAt"`
	FinishedAt *time.Time      `json:"finishedAt"`
}

// Download states.
const (
	DownloadQueued      = "queued"
	DownloadDownloading = "downloading"
	DownloadDone        = "done"
	DownloadFailed      = "failed"
)

// Download is a chapter in the download queue. Downloads are shared by
// every user, like the chapters.
type Download struct {
	TaskID      string `json:"taskId,omitempty"` // mirrors CompletedDownload.TaskID
	ChapterID   int64  `json:"chapterId"`
	MangaID     int64  `json:"mangaId"`
	SourceID    int64  `json:"sourceId"`
	MangaTitle  string `json:"mangaTitle"`
	ChapterName string `json:"chapterName"`
	State       string `json:"state"`
	Done        int    `json:"done"`  // pages so far, while downloading
	Pages       int    `json:"pages"` // known once the download starts
	// Tries counts failed tries and the running one. A download that
	// failed is queued again with its Error and the RetryAt time it may
	// try again; on its third failed try it fails for good.
	Tries    int        `json:"tries"`
	Error    string     `json:"error,omitempty"`
	RetryAt  *time.Time `json:"retryAt,omitempty"`
	QueuedAt time.Time  `json:"queuedAt"`
}

// CompletedDownload is a saved chapter, including editions outside the
// library and chapters withdrawn by their source.
type CompletedDownload struct {
	TaskID      string    `json:"taskId,omitempty"` // empty for downloads predating level 29
	ChapterID   int64     `json:"chapterId"`
	MangaID     int64     `json:"mangaId"`
	SourceID    int64     `json:"sourceId"`
	MangaTitle  string    `json:"mangaTitle"`
	Cover       string    `json:"cover"` // same opaque path as Manga.Cover, or empty
	ChapterName string    `json:"chapterName"`
	Scanlator   string    `json:"scanlator"`
	Number      float64   `json:"number"` // -1 when unknown
	SourceOrder int       `json:"sourceOrder"`
	Pages       int       `json:"pages"`
	Size        int64     `json:"size"`        // bytes
	CompletedAt time.Time `json:"completedAt"` // zero when unknown
	FetchedAt   time.Time `json:"fetchedAt"`
	Retained    bool      `json:"retained"`              // protected from automatic deletion
	Missing     bool      `json:"missing"`               // no longer listed by the source
	Unavailable bool      `json:"unavailable,omitempty"` // file missing, truncated or inaccessible
}

// CompletedDownloadPage lists the newest completions first, undated ones
// last. Pass Next as cursor until it is empty.
type CompletedDownloadPage struct {
	Items []CompletedDownload `json:"items"`
	Next  string              `json:"next"`
}

// DownloadRequest names chapters to queue, cancel or delete.
type DownloadRequest struct {
	ChapterIDs []int64 `json:"chapterIds"`
}

// Downloader is the state of the shared download queue as a whole. Any
// user may pause it. Paused, running downloads go back to their places in
// the queue and none starts until it is resumed or the server restarts.
type Downloader struct {
	Paused bool `json:"paused"`
	// Full says finished downloads have reached the server's
	// DownloadsMaxMiB, so queued downloads wait. Clients cannot set it.
	Full bool `json:"full"`
	// FilesMissing says that none of the finished downloads' files are in
	// the downloads directory, as when its volume is not mounted. The server
	// then keeps their records and starts no download, and Paused is true
	// too. Resuming succeeds once files are back and is CodeConflict until
	// then; POST /downloads/forget-missing (admin) confirms that they are
	// gone.
	FilesMissing bool `json:"filesMissing"`
}

// DownloadsForgotten answers POST /downloads/forget-missing with how many
// finished downloads were forgotten because their files are gone. Unless
// Downloader.FilesMissing is set, the request does nothing.
type DownloadsForgotten struct {
	Forgotten int `json:"forgotten"`
}

// DownloaderChange is the body of PUT /downloader: what a client may set.
type DownloaderChange struct {
	Paused bool `json:"paused"`
}

// DownloadMove moves a chapter to index To of the queue GET /downloads
// lists, clamped to the queue; the others keep their order.
type DownloadMove struct {
	ChapterID int64 `json:"chapterId"`
	To        int   `json:"to"`
}

// DownloadTask identifies a newly queued chapter. A later request after
// cancellation gets a different TaskID, even for the same chapter.
// Reading or deleting a completed download takes the chapter and task ID
// from CompletedDownload. An empty ID matches only a legacy task without an ID.
type DownloadTask struct {
	ChapterID int64  `json:"chapterId"`
	TaskID    string `json:"taskId"`
}

// DownloadEnqueued says how many chapters were newly queued. Chapters
// already queued, downloaded or withdrawn by the source are skipped.
type DownloadEnqueued struct {
	Tasks  []DownloadTask `json:"tasks,omitempty"` // API level 29
	Queued int            `json:"queued"`
}

// DownloadsDeleted answers POST /downloads/delete and POST /downloads/completed/delete with the manga of the
// chapters that exist, each with how many of its chapters stay downloaded.
type DownloadsDeleted struct {
	Manga []MangaDownloads `json:"manga"`
}

// DownloadsVerified is the result of a "downloads.verify" job, which an
// admin starts with POST /downloads/verify. It reads every finished
// download through: damaged ones (a missing file, a broken archive, other
// pages than recorded) are queued to download again and their files
// removed; those whose chapter the source no longer lists are kept as
// they are and listed. Files that cannot be read for another reason, such
// as being in use, are left alone and counted.
type DownloadsVerified struct {
	Checked    int     `json:"checked"`
	Requeued   int     `json:"requeued"`
	Kept       []int64 `json:"kept"`
	Unreadable int     `json:"unreadable"`
}

type MangaDownloads struct {
	ID         int64   `json:"id"`
	ChapterIDs []int64 `json:"chapterIds"` // the deleted chapters of this manga
	// DownloadedCount counts the downloaded chapters the source still
	// lists, as MangaSummary does.
	DownloadedCount int `json:"downloadedCount"`
}

// DownloadProgress is the payload of a download event. A zero ChapterID
// means the queue changed as a whole: reload it.
type DownloadProgress struct {
	ChapterID int64  `json:"chapterId,omitempty"`
	State     string `json:"state,omitempty"`
	Done      int    `json:"done,omitempty"`
	Total     int    `json:"total,omitempty"`
	Error     string `json:"error,omitempty"`
	// RetryAt is set when a failed download is queued to try again.
	RetryAt *time.Time `json:"retryAt,omitempty"`
}

// Event types sent on /api/v1/events.
const (
	EventJob      = "job"
	EventDownload = "download" // sent to every user
	// EventDownloader says the Downloader state changed; sent to every
	// user.
	EventDownloader = "downloader"

	// Change events say that data the caller may be showing changed: by
	// any of the caller's devices (the one that made the change too), a
	// job, or a refresh of shared manga. They carry no data; reload what
	// Changed names.

	// EventLibrary: the caller's library entries or categories changed.
	EventLibrary = "library"
	// EventManga: manga details or chapter lists changed, or the caller's
	// chapter states, history or tracks on them. A refresh of shared manga
	// reaches users with the manga in their library. If the server cannot
	// determine them, it sends a generic reload without manga IDs.
	EventManga = "manga"
	// EventMeta: the caller's meta changed.
	EventMeta = "meta"
	// EventSettings: the caller's own settings (/me/settings) changed.
	EventSettings = "settings"
	// EventSources asks clients to reload their sources after a shared
	// plugin or source change. It carries no source or account details.
	EventSources = "sources"
	// EventTrackers: the caller logged in to or out of a tracker, or a
	// tracker refused the caller's token (/trackers).
	EventTrackers = "trackers"
)

// Changed names what a change event is about.
type Changed struct {
	// MangaIDs lists the manga concerned. Empty means everything of the
	// event's kind may have changed: reload all of it.
	MangaIDs []int64 `json:"mangaIds,omitempty"`
}

// Event is the data of one server-sent event; its SSE event name is Type.
type Event struct {
	Type       string            `json:"type"`
	Job        *Job              `json:"job,omitempty"`
	Download   *DownloadProgress `json:"download,omitempty"`
	Downloader *Downloader       `json:"downloader,omitempty"`
	Changed    *Changed          `json:"changed,omitempty"`
}

// Tracker is a tracker (AniList, Bangumi, MyAnimeList...) as the caller sees it. Ids are
// Mihon's tracker ids.
type Tracker struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// AuthURL is where the user logs in; the URL the tracker sends them
	// back to goes to Login as CallbackURL. Empty when the server has no
	// app registered with the tracker: then only a pasted token works.
	AuthURL  string `json:"authUrl"`
	LoggedIn bool   `json:"loggedIn"`
	// TokenExpired: the tracker no longer takes the login; log in again.
	TokenExpired bool   `json:"tokenExpired"`
	Username     string `json:"username"`
	// Scores are the scores the caller can give, lowest first, in the
	// caller's own scoring format on the tracker.
	Scores               []string        `json:"scores"`
	Statuses             []TrackerStatus `json:"statuses"`
	SupportsPrivate      bool            `json:"supportsPrivate"`
	SupportsReadingDates bool            `json:"supportsReadingDates"`
	SupportsDeletion     bool            `json:"supportsDeletion"`
}

type TrackerStatus struct {
	Value int    `json:"value"`
	Name  string `json:"name"`
}

// TrackerAuth is the authorization URL for one per-user OAuth sign-in attempt,
// returned by POST /api/v1/trackers/{id}/authorize (API level 32). For
// authorization-code trackers (such as MyAnimeList and Bangumi), AuthURL
// carries a single-use server state bound to the caller and (where supported)
// an independent PKCE challenge, and RequireState is true; clients should
// preserve that state and pass the redirect URL back to
// POST /api/v1/trackers/{id}/login with RequireState set to this value. For
// implicit-grant trackers (such as AniList), RequireState is false.
type TrackerAuth struct {
	AuthURL      string `json:"authUrl"`
	RequireState bool   `json:"requireState,omitempty"`
}

// TrackerLogin carries exactly one of the URL the tracker sent the user
// back to after AuthURL, or a token the user got from the tracker.
type TrackerLogin struct {
	CallbackURL string `json:"callbackUrl,omitempty"`
	Token       string `json:"token,omitempty"`
	// RequireState, when true, requires an OAuth authorization-code
	// CallbackURL to carry a valid, unexpired, single-use server state
	// issued by POST /api/v1/trackers/{id}/authorize for the caller. It
	// must only be set for CallbackURL logins where TrackerAuth.RequireState
	// is true; setting it together with Token or on an implicit-grant
	// tracker (such as AniList) is rejected with CodeInvalid. Older clients
	// that read authUrl from GET /api/v1/trackers omit it.
	RequireState bool `json:"requireState,omitempty"`
}

// TrackSearchResult is an entry a manga can be bound to.
type TrackSearchResult struct {
	RemoteID         int64   `json:"remoteId"`
	Title            string  `json:"title"`
	CoverURL         string  `json:"coverUrl"`
	Summary          string  `json:"summary"`
	PublishingStatus string  `json:"publishingStatus"`
	PublishingType   string  `json:"publishingType"`
	StartDate        string  `json:"startDate"` // as the tracker gives it, often YYYY-MM-DD
	URL              string  `json:"url"`
	TotalChapters    int     `json:"totalChapters"`
	Score            float64 `json:"score"` // the tracker's average, -1 if unknown
}

type TrackSearchResults struct {
	Results []TrackSearchResult `json:"results"`
}

// Track binds one of the caller's manga to an entry on a tracker.
type Track struct {
	ID              int64   `json:"id"`
	MangaID         int64   `json:"mangaId"`
	TrackerID       int64   `json:"trackerId"`
	RemoteID        int64   `json:"remoteId"`
	Title           string  `json:"title"`
	URL             string  `json:"url"`
	Status          int     `json:"status"`
	LastChapterRead float64 `json:"lastChapterRead"`
	TotalChapters   int     `json:"totalChapters"` // 0 if unknown
	// Score is on the tracker's own scale; DisplayScore is it as one of
	// the tracker's Scores.
	Score        float64 `json:"score"`
	DisplayScore string  `json:"displayScore"`
	// StartDate and FinishDate are calendar days, YYYY-MM-DD, or "" when
	// unknown. Days the server works out itself (binding, finishing) are
	// on its own clock.
	StartDate  string `json:"startDate"`
	FinishDate string `json:"finishDate"`
	Private    bool   `json:"private"`
}

type Tracks struct {
	Tracks []Track `json:"tracks"`
}

// TrackBind binds a manga to RemoteID on a tracker, taking over the entry
// on the caller's list or adding it, then brings it up to the chapters
// read. Private omitted keeps what the tracker has. For a manga in a work,
// binding writes every member of the work and fails with CodeConflict when
// any member is bound to another entry on the same tracker (including
// rebinding this manga).
type TrackBind struct {
	TrackerID int64 `json:"trackerId"`
	RemoteID  int64 `json:"remoteId"`
	Private   *bool `json:"private,omitempty"`
}

// WorkTrack is a work's binding to one entry on a tracker. Track is the
// primary member's record when it has one, and MangaIDs are the members
// bound to the entry; work writes bind every member. Two WorkTracks on
// one tracker are a conflict: until one is unbound, the others' writes on
// that tracker fail with CodeConflict.
type WorkTrack struct {
	Track
	MangaIDs []int64 `json:"mangaIds"`
}

type WorkTracks struct {
	Tracks []WorkTrack `json:"tracks"`
}

// WorkTrackBind binds a work as TrackBind binds a manga, except that the
// entry is brought up to LastChapterRead, the progress the client worked
// out across the members: chapter numbers of different sources do not
// compare. A work bound to another entry on the tracker must be unbound
// from it first.
type WorkTrackBind struct {
	TrackerID       int64   `json:"trackerId"`
	RemoteID        int64   `json:"remoteId"`
	Private         *bool   `json:"private,omitempty"`
	LastChapterRead float64 `json:"lastChapterRead,omitempty"`
}

// TrackProgress moves an entry forward to LastChapterRead, capped at the
// entry's chapter count. The server reads the entry from the tracker first
// and never moves it back, so stale or concurrent pushes are harmless.
type TrackProgress struct {
	LastChapterRead float64 `json:"lastChapterRead"`
}

// TrackPatch changes a track record and the tracker's entry with it;
// omitted fields stay. Setting LastChapterRead to the last chapter
// completes the entry, as setting the completed status fills progress.
// For a manga in a work, the update writes every member of the work and
// fails with CodeConflict while members hold conflicting entries on the
// same tracker.
type TrackPatch struct {
	Status          *int     `json:"status,omitempty"`
	LastChapterRead *float64 `json:"lastChapterRead,omitempty"`
	// Score is one of the tracker's Scores.
	Score *string `json:"score,omitempty"`
	// StartDate and FinishDate are YYYY-MM-DD, or "" to clear the date.
	// Completing an entry fills a missing finish date on trackers with dates.
	// An explicit FinishDate takes precedence, and reopening keeps the date.
	StartDate  *string `json:"startDate,omitempty"`
	FinishDate *string `json:"finishDate,omitempty"`
	Private    *bool   `json:"private,omitempty"`
}

// DownloadWindow identifies the concrete edition to open for each requested
// chapter in order. Zero means unavailable. An excluded window returns no IDs.
// Check download state before offline use. Queued counts only new jobs.
type DownloadWindow struct {
	Queued     int     `json:"queued"`
	ChapterIDs []int64 `json:"chapterIds"`
}

// DownloadAhead replaces the caller's current window. Supply up to 50
// reliable successors of Anchor in reading order. An empty list with Anchor 0
// releases the window completely; a positive Anchor keeps an in-flight
// download of the current chapter referenced until the window moves or closes.
type DownloadAhead struct {
	Anchor     int64   `json:"anchor"`
	ChapterIDs []int64 `json:"chapterIds"`
}
