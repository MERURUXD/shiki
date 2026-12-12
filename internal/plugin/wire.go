package plugin

import "time"

// Wire types of ABI 1. They mirror the sdk module's JSON field for field;
// the host does not import the sdk so that the two modules version apart.
// TestRealPlugin builds a plugin from the sdk and checks the contract.

type Manifest struct {
	ABI     int          `json:"abi"`
	ID      string       `json:"id"`
	Version string       `json:"version"`
	Sources []SourceInfo `json:"sources"`
	Icon    []byte       `json:"icon,omitempty"`
}

type MihonImportAlias struct {
	ID             int64  `json:"id"`
	ChapterURLRule string `json:"chapterUrlRule"`
}

type SourceInfo struct {
	Key                string             `json:"key"`
	Name               string             `json:"name"`
	Lang               string             `json:"lang"`
	NSFW               bool               `json:"nsfw,omitempty"`
	ContentRating      string             `json:"contentRating,omitempty"`
	MihonIDs           []int64            `json:"mihonIds,omitempty"`
	MihonImportAliases []MihonImportAlias `json:"mihonImportAliases,omitempty"`
	Hosts              []string           `json:"hosts,omitempty"`
	RateLimit          float64            `json:"rateLimit,omitempty"`
	ImageHeaders       map[string]string  `json:"imageHeaders,omitempty"`
	HasLatest          bool               `json:"hasLatest,omitempty"`
	Filters            []Field            `json:"filters,omitempty"`
	Preferences        []Field            `json:"preferences,omitempty"`
	Login              []Field            `json:"login,omitempty"`
}

type FieldType string

const (
	FieldSelect FieldType = "select"
	FieldText   FieldType = "text"
	FieldToggle FieldType = "toggle"
	FieldSecret FieldType = "secret"
	FieldMulti  FieldType = "multi"
	// Filters only.
	FieldTriState  FieldType = "tristate"
	FieldSort      FieldType = "sort"
	FieldGroup     FieldType = "group"
	FieldHeader    FieldType = "header"
	FieldSeparator FieldType = "separator"
)

type Field struct {
	Key     string    `json:"key"`
	Type    FieldType `json:"type"`
	Name    string    `json:"name"`
	Summary string    `json:"summary,omitempty"`
	Options []Option  `json:"options,omitempty"`
	Default string    `json:"default,omitempty"`
	Fields  []Field   `json:"fields,omitempty"`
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

type Manga struct {
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	Author       string   `json:"author,omitempty"`
	Artist       string   `json:"artist,omitempty"`
	Description  string   `json:"description,omitempty"`
	Genres       []string `json:"genres,omitzero"`
	Status       int      `json:"status,omitempty"`
	ThumbnailURL string   `json:"thumbnailUrl,omitempty"`
	WebURL       string   `json:"webUrl,omitempty"`
}

type Chapter struct {
	URL        string    `json:"url"`
	Name       string    `json:"name"`
	Scanlator  string    `json:"scanlator,omitempty"`
	Number     *float64  `json:"number,omitempty"`
	UploadedAt time.Time `json:"uploadedAt,omitzero"`
}

type Page struct {
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Text    *TextPage         `json:"text,omitempty"`
}

type TextPage struct {
	Title string   `json:"title,omitempty"`
	Lines []string `json:"lines"`
}

type call struct {
	Method string            `json:"method"`
	Source string            `json:"source,omitempty"`
	Prefs  map[string]string `json:"prefs,omitempty"`
	Page   int               `json:"page,omitempty"`
	Search *SearchQuery      `json:"search,omitempty"`
	URL    string            `json:"url,omitempty"`
	Form   map[string]string `json:"form,omitempty"`
}

type reply[T any] struct {
	Result *T         `json:"result"`
	Error  *callError `json:"error"`
}

type callError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type httpRequest struct {
	Method string            `json:"method"`
	URL    string            `json:"url"`
	Header map[string]string `json:"header"`
	Body   []byte            `json:"body"`
}

type httpResponse struct {
	Status int               `json:"status"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
	URL    string            `json:"url"`
}

type httpReply struct {
	Response *httpResponse `json:"response,omitempty"`
	Error    string        `json:"error,omitempty"`
}
