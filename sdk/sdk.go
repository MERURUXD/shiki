// Package sdk is what Shiki source plugins are written against.
//
// A plugin is a Go main package compiled to a WebAssembly reactor module:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -trimpath -ldflags=-s -o plugin.wasm .
//
// It registers itself from an init function and has an empty main:
//
//	func init() { sdk.Register(sdk.Plugin{ID: "example", Version: "1.0.0", Sources: []sdk.Source{src{}}}) }
//	func main() {}
//
// Inside Shiki the plugin has no files, environment or sockets; it reaches
// the network only through Env, whose requests Shiki performs, rate-limits
// and restricts. Source logic is ordinary Go and tests natively with
// sdktest and an httptest server.
package sdk

import (
	"errors"
	"time"
)

// ABIVersion is the plugin ABI this SDK speaks. Shiki refuses modules whose
// ABI it does not support.
const ABIVersion = 1

// Plugin is one installable module. ID and Version identify it in plugin
// repositories; Version is MAJOR.MINOR.PATCH and only ever increases.
type Plugin struct {
	ID      string
	Version string
	Sources []Source
	// Icon is a PNG, JPEG or WebP of at most 64 KiB, square, which clients
	// show for the plugin and its sources; embed it with go:embed.
	Icon []byte
}

// Source is one site in one language.
//
// Shiki refuses a whole result, as an invalid result, that holds more
// than 1,000 manga in a MangaPage, 20,000 chapters, 10,000 pages, 1,000
// entries in any other list or map, such as Genres or Headers, more than
// 262,144 entries in all its lists and maps together, or a string, map
// keys included, longer than 64 KiB once decoded.
type Source interface {
	Info() SourceInfo
	Popular(env *Env, page int) (MangaPage, error)
	// Latest returns ErrUnsupported when SourceInfo.HasLatest is false.
	Latest(env *Env, page int) (MangaPage, error)
	Search(env *Env, q SearchQuery) (MangaPage, error)
	Details(env *Env, mangaURL string) (Manga, error)
	// Chapters lists chapters newest first.
	Chapters(env *Env, mangaURL string) ([]Chapter, error)
	Pages(env *Env, chapterURL string) ([]Page, error)
}

// LoginSource is a Source with an account an admin logs in to, one for the
// whole server. Shiki never stores what the admin types into the form:
// Login trades it with the site for something to keep, such as a token.
type LoginSource interface {
	Source
	// Login gets the values of the SourceInfo.Login form, every key
	// present, and returns the preferences to store, by key. Shiki stores
	// only keys of secret preferences; logging out is clearing them, and
	// an admin may as well set them by hand. A source that cannot use what
	// it stored, such as an expired token, says so from the call that needs
	// it, since Shiki has nothing to log in again with.
	Login(env *Env, form map[string]string) (map[string]string, error)
}

// MihonImportAlias accepts a backup dialect without selecting its ID for
// export. Older hosts ignore these declarations and do not claim the ID.
type MihonImportAlias struct {
	ID             int64  `json:"id"`
	ChapterURLRule string `json:"chapterUrlRule"`
}

// MihonChapterComicUUIDPath accepts /comic/<slug>/chapter/<uuid> for a
// manga at /comic/<slug>. The plugin must emit stable <slug>/chapter/<uuid>
// identities; the host does not infer successors by name or number for it.
const MihonChapterComicUUIDPath = "comic-uuid-path"

const (
	RatingSafe  = "safe"
	RatingMixed = "mixed"
	RatingAdult = "adult"
)

// SourceInfo describes a source. Key is permanent: user data hangs off it,
// so a renamed site keeps its key.
type SourceInfo struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// Lang is a BCP-47 language tag of at most 16 bytes (such as "zh",
	// "zh-Hant", "en-US", "en-u-ca-gregory", or "x-private"). The host
	// canonicalizes its casing on install and manifest read, and rejects
	// invalid tags when installing or updating a plugin.
	Lang string `json:"lang"`
	// ContentRating describes the whole catalog. Keep NSFW true for mixed
	// and adult sources so older hosts can still display a warning.
	ContentRating string `json:"contentRating,omitempty"`
	NSFW          bool   `json:"nsfw,omitempty"`
	// MihonIDs are the Mihon source ids whose backed-up manga this source
	// takes over. Manga and chapter URLs must have the Mihon extension's form.
	MihonIDs           []int64            `json:"mihonIds,omitempty"`
	MihonImportAliases []MihonImportAlias `json:"mihonImportAliases,omitempty"`
	// Hosts lists the hosts the source contacts, shown to the admin and
	// enforced as an allowlist on the source's outbound HTTP requests
	// (including redirects). When empty, no host allowlist is enforced.
	// Entries may be bare hostnames, "*.example.com" wildcards, IP literals,
	// or URL/host:port forms (scheme and port are stripped; invalid entries
	// are ignored with a warning). A domain like "example.com" matches both
	// itself and its subdomains; "*.example.com" matches subdomains only;
	// IP literals match exactly; ports are ignored. Cover and page images
	// are fetched by Shiki via ImageClient and are not subject to this
	// allowlist.
	Hosts []string `json:"hosts,omitempty"`
	// RateLimit is the most requests per second Shiki sends for this source;
	// zero means Shiki's default. Image downloads are not limited.
	RateLimit float64 `json:"rateLimit,omitempty"`
	// ImageHeaders are sent with every cover and page image request of the
	// source, under the headers a Page carries itself; a Referer the image
	// host checks belongs here.
	ImageHeaders map[string]string `json:"imageHeaders,omitempty"`
	HasLatest    bool              `json:"hasLatest,omitempty"`
	Filters      []Field           `json:"filters,omitempty"`
	Preferences  []Field           `json:"preferences,omitempty"`
	// Login is the form of a LoginSource: text and secret fields only,
	// such as a user name and a password.
	Login []Field `json:"login,omitempty"`
}

// FieldType is the kind of a filter or preference. Values travel as
// strings; Parse and Format functions in this package read and write the
// structured ones.
type FieldType string

const (
	FieldSelect FieldType = "select" // one of Options
	FieldText   FieldType = "text"
	FieldToggle FieldType = "toggle" // "true" or "false"
	// FieldSecret is a text preference Shiki never shows back, such as a
	// token. Not valid for filters.
	FieldSecret FieldType = "secret"
	// FieldMulti is any number of Options, as FormatMulti writes them;
	// default none.
	FieldMulti FieldType = "multi"

	// The rest are only valid for filters.

	// FieldTriState is "ignore" (the default), "include" or "exclude"; see
	// TriState.
	FieldTriState FieldType = "tristate"
	// FieldSort is one of Options in either direction, as FormatSort
	// writes it, or "" for the site's own order (the default).
	FieldSort FieldType = "sort"
	// FieldGroup shows Fields together under Name. It has no value; its
	// fields have their own keys, unique across the whole list.
	FieldGroup FieldType = "group"
	// FieldHeader and FieldSeparator only lay out the filters: a heading
	// of Name, and a line. They have no value and need no key.
	FieldHeader    FieldType = "header"
	FieldSeparator FieldType = "separator"
)

// Field is a search filter or a source preference. Values travel as strings
// keyed by Key; an unset field has its Default.
type Field struct {
	Key     string    `json:"key,omitempty"`
	Type    FieldType `json:"type"`
	Name    string    `json:"name,omitempty"`
	Summary string    `json:"summary,omitempty"`
	Options []Option  `json:"options,omitempty"`
	Default string    `json:"default,omitempty"`
	Fields  []Field   `json:"fields,omitempty"` // of a group
}

// defaultValue is Default, or what Shiki uses in its place.
func (f Field) defaultValue() string {
	switch {
	case f.Default != "":
		return f.Default
	case f.Type == FieldSelect && len(f.Options) > 0:
		return f.Options[0].Value
	case f.Type == FieldToggle:
		return "false"
	case f.Type == FieldMulti:
		return FormatMulti()
	case f.Type == FieldTriState:
		return string(TriIgnore)
	}
	return ""
}

type Option struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

type SearchQuery struct {
	Query   string            `json:"query"`
	Page    int               `json:"page"`
	Filters map[string]string `json:"filters,omitempty"`
}

type MangaPage struct {
	Manga   []Manga `json:"manga"`
	HasNext bool    `json:"hasNext"`
}

// Status follows Mihon's numbering.
type Status int

const (
	StatusUnknown Status = iota
	StatusOngoing
	StatusCompleted
	StatusLicensed
	StatusPublishingFinished
	StatusCancelled
	StatusOnHiatus
)

// Manga is what a source knows about a title. List results may fill only
// URL, Title and ThumbnailURL; Details fills everything it can.
// WebURL is the title's page on the site for a reader to open in a
// browser, an absolute http or https URL; leave it empty when URL is not
// one already. In Details, nil Genres leaves stored genres alone, while
// an empty non-nil slice clears them.
type Manga struct {
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	Author       string   `json:"author,omitempty"`
	Artist       string   `json:"artist,omitempty"`
	Description  string   `json:"description,omitempty"`
	Genres       []string `json:"genres,omitzero"`
	Status       Status   `json:"status,omitempty"`
	ThumbnailURL string   `json:"thumbnailUrl,omitempty"`
	WebURL       string   `json:"webUrl,omitempty"`
}

type Chapter struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	Scanlator string `json:"scanlator,omitempty"`
	// Number is nil when the site gives none; Shiki then recognises it
	// from Name the way Mihon does.
	Number     *float64  `json:"number,omitempty"`
	UploadedAt time.Time `json:"uploadedAt,omitzero"`
}

// Num returns a pointer for Chapter.Number.
func Num(n float64) *float64 { return &n }

// Page is one page of a chapter: either an image URL (with optional Headers
// sent when Shiki fetches it) or a TextPage that Shiki renders into an image.
// Set exactly one of URL and Text.
type Page struct {
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Text    *TextPage         `json:"text,omitempty"`
}

// TextPage is a page of text, such as chapter comments, which Shiki renders
// into an image.
type TextPage struct {
	Title string   `json:"title,omitempty"`
	Lines []string `json:"lines"`
}

// ErrUnsupported reports a listing the source does not offer.
var ErrUnsupported = errors.New("unsupported")
