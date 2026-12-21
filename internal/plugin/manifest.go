package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

// ABI versions this host runs.
const (
	MinABI = 1
	MaxABI = 1
)

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	langPattern = regexp.MustCompile(`^[A-Za-z0-9-]{0,16}$`)
)

// ValidID reports whether s is a well-formed plugin id or source key:
// lowercase letters and digits, separated by single dots, dashes or
// underscores, at most 64 characters.
func ValidID(s string) bool { return len(s) <= 64 && idPattern.MatchString(s) }

// ModuleFilename names an installed module by its validated id and SHA-256.
func ModuleFilename(id, sha256 string) string { return id + "-" + sha256[:16] + ".wasm" }

// Version is a plugin version, MAJOR.MINOR.PATCH.
type Version [3]int

func ParseVersion(s string) (Version, error) {
	var v Version
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("version %q is not MAJOR.MINOR.PATCH", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || (len(p) > 1 && p[0] == '0') {
			return v, fmt.Errorf("version %q is not MAJOR.MINOR.PATCH", s)
		}
		v[i] = n
	}
	return v, nil
}

// Compare returns -1, 0 or 1 as v is older than, equal to or newer than w.
func (v Version) Compare(w Version) int { return slices.Compare(v[:], w[:]) }

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// NormalizeRatings also handles stored manifests written before contentRating.
func (m *Manifest) NormalizeRatings() {
	for i := range m.Sources {
		s := &m.Sources[i]
		s.ContentRating = model.NormalizeRating(s.ContentRating, s.NSFW)
		s.NSFW = s.ContentRating != model.RatingSafe
	}
}

// Validate checks a manifest and fills defaults: a select without a default
// takes its first option, a toggle "false", a multi none and a tri-state
// "ignore".
func (m *Manifest) Validate() error {
	if m.ABI < MinABI || m.ABI > MaxABI {
		return fmt.Errorf("plugin ABI %d not supported (host runs %d–%d)", m.ABI, MinABI, MaxABI)
	}
	if !ValidID(m.ID) {
		return fmt.Errorf("invalid plugin id %q", m.ID)
	}
	if _, err := ParseVersion(m.Version); err != nil {
		return err
	}
	if len(m.Sources) == 0 {
		return errors.New("plugin declares no sources")
	}
	if len(m.Sources) > maxSources {
		return fmt.Errorf("plugin declares %d sources, more than %d", len(m.Sources), maxSources)
	}
	if len(m.Icon) > 0 && IconType(m.Icon) == "" {
		return fmt.Errorf("icon must be a PNG, JPEG or WebP of at most %d KiB", MaxIconSize>>10)
	}
	m.NormalizeRatings()
	keys, mihon := map[string]bool{}, map[int64]bool{}
	for i := range m.Sources {
		s := &m.Sources[i]
		if !ValidID(s.Key) || keys[s.Key] {
			return fmt.Errorf("invalid or duplicate source key %q", s.Key)
		}
		keys[s.Key] = true
		if strings.TrimSpace(s.Name) == "" || !langPattern.MatchString(s.Lang) {
			return fmt.Errorf("source %s: name and language are required", s.Key)
		}
		if utf8.RuneCountInString(s.Name) > maxSourceName {
			return fmt.Errorf("source %s: name longer than %d characters", s.Key, maxSourceName)
		}
		for _, id := range s.MihonIDs {
			if mihon[id] {
				return fmt.Errorf("source %s: Mihon id %d claimed twice", s.Key, id)
			}
			mihon[id] = true
		}
		if len(s.MihonImportAliases) > 0 && len(s.MihonIDs) == 0 {
			return fmt.Errorf("source %s: import aliases require an export ID", s.Key)
		}
		for _, alias := range s.MihonImportAliases {
			if alias.ChapterURLRule != chapteralias.ComicUUIDPath || mihon[alias.ID] {
				return fmt.Errorf("source %s: invalid or duplicate Mihon import alias %d", s.Key, alias.ID)
			}
			mihon[alias.ID] = true
		}
		if s.RateLimit < 0 || s.RateLimit > 100 {
			return fmt.Errorf("source %s: rate limit %v out of range", s.Key, s.RateLimit)
		}
		for j, h := range s.Hosts {
			norm, err := normalizeHost(h)
			if err != nil {
				return fmt.Errorf("source %s hosts: %w", s.Key, err)
			}
			s.Hosts[j] = norm
		}
		if err := ValidHeaders(s.ImageHeaders); err != nil {
			return fmt.Errorf("source %s image headers: %w", s.Key, err)
		}
		if err := validateFields(s.Filters, false); err != nil {
			return fmt.Errorf("source %s filters: %w", s.Key, err)
		}
		if err := validateFields(s.Preferences, true); err != nil {
			return fmt.Errorf("source %s preferences: %w", s.Key, err)
		}
		if err := validateLogin(*s); err != nil {
			return fmt.Errorf("source %s login: %w", s.Key, err)
		}
	}
	return nil
}

// validateLogin checks a login form: text and secret fields, and a secret
// preference for what logging in stores.
func validateLogin(s SourceInfo) error {
	if len(s.Login) == 0 {
		return nil
	}
	if err := validateFields(s.Login, true); err != nil {
		return err
	}
	for _, f := range s.Login {
		if f.Type != FieldText && f.Type != FieldSecret {
			return fmt.Errorf("%s: a login form takes text and secret fields only", f.Key)
		}
	}
	if !slices.ContainsFunc(ValueFields(s.Preferences), func(f Field) bool { return f.Type == FieldSecret }) {
		return errors.New("no secret preference to keep what logging in returns")
	}
	return nil
}

// Limits on what a manifest declares; the whole manifest is also capped in
// size when it is read.
const (
	maxSources    = 1000
	maxSourceName = 100 // characters
)

// maxGroupDepth is how deep groups of filters nest.
const maxGroupDepth = 3

func validateFields(fs []Field, prefs bool) error {
	return validateLevel(fs, prefs, map[string]bool{}, 1)
}

// validateLevel checks one level of fields. Keys are unique across every
// level, so values stay one flat map.
func validateLevel(fs []Field, prefs bool, seen map[string]bool, depth int) error {
	for i := range fs {
		f := &fs[i]
		name := f.Key
		if name == "" {
			name = fmt.Sprintf("%s %q", f.Type, f.Name)
		}
		if f.Key != "" || f.HasValue() {
			if f.Key == "" || seen[f.Key] {
				return fmt.Errorf("invalid or duplicate key %q", f.Key)
			}
			seen[f.Key] = true
		}
		if len(f.Fields) > 0 && f.Type != FieldGroup {
			return fmt.Errorf("%s: only a group has fields", name)
		}
		switch f.Type {
		case FieldSecret:
			if !prefs {
				return fmt.Errorf("%s: secret is only valid for preferences", name)
			}
		case FieldTriState, FieldSort, FieldGroup, FieldHeader, FieldSeparator:
			if prefs {
				return fmt.Errorf("%s: %s is only valid for filters", name, f.Type)
			}
		}
		switch f.Type {
		case FieldSelect, FieldMulti, FieldSort:
			if len(f.Options) == 0 {
				return fmt.Errorf("%s: %s without options", name, f.Type)
			}
			if values := map[string]bool{}; slices.ContainsFunc(f.Options, func(o Option) bool {
				dup := values[o.Value]
				values[o.Value] = true
				return dup
			}) {
				return fmt.Errorf("%s: duplicate option", name)
			}
		}
		switch f.Type {
		case FieldGroup:
			if depth >= maxGroupDepth {
				return fmt.Errorf("%s: groups nest at most %d deep", name, maxGroupDepth)
			}
			if err := validateLevel(f.Fields, prefs, seen, depth+1); err != nil {
				return err
			}
		case FieldHeader, FieldSeparator:
		case FieldSecret:
			// Anyone who has the plugin can read its manifest, and every user
			// sees a source's fields: a default would be no secret.
			if f.Default != "" {
				return fmt.Errorf("%s: a secret has no default", name)
			}
		case FieldText:
			if !f.ValidValue(f.Default) {
				return fmt.Errorf("%s: invalid default", name)
			}
		case FieldSelect, FieldToggle, FieldMulti, FieldTriState, FieldSort:
			if f.Default == "" {
				f.Default = f.zero()
			}
			if (f.Default != "" || f.Type != FieldSort) && !f.ValidValue(f.Default) {
				return fmt.Errorf("%s: invalid default %q", name, f.Default)
			}
		default:
			return fmt.Errorf("%s: unknown type %q", name, f.Type)
		}
	}
	return nil
}

// zero is what a field without a Default defaults to.
func (f Field) zero() string {
	switch f.Type {
	case FieldSelect:
		return f.Options[0].Value
	case FieldToggle:
		return "false"
	case FieldMulti:
		return "[]"
	case FieldTriState:
		return "ignore"
	}
	return ""
}

// HasValue reports whether the field takes a value; groups, headers and
// separators only lay out the others.
func (f Field) HasValue() bool {
	switch f.Type {
	case FieldGroup, FieldHeader, FieldSeparator:
		return false
	}
	return true
}

// ValueFields returns the fields that take a value, out of their groups.
func ValueFields(fs []Field) []Field {
	var out []Field
	for _, f := range fs {
		switch {
		case f.Type == FieldGroup:
			out = append(out, ValueFields(f.Fields)...)
		case f.HasValue():
			out = append(out, f)
		}
	}
	return out
}

// WithDefaults returns values, which must be valid, completed with the
// default of every field they leave out.
func WithDefaults(fs []Field, values map[string]string) map[string]string {
	out := map[string]string{}
	for _, f := range ValueFields(fs) {
		if v, ok := values[f.Key]; ok {
			out[f.Key] = v
		} else {
			out[f.Key] = f.Default
		}
	}
	return out
}

// effectivePrefs returns every preference of s: stored values that are
// still valid, defaults for the rest. Values of keys the source no longer
// declares are dropped.
func effectivePrefs(s SourceInfo, stored map[string]string) map[string]string {
	valid := map[string]string{}
	for _, f := range ValueFields(s.Preferences) {
		if v, ok := stored[f.Key]; ok && f.ValidValue(v) {
			valid[f.Key] = v
		}
	}
	return WithDefaults(s.Preferences, valid)
}

func (f Field) HasOption(v string) bool {
	return slices.ContainsFunc(f.Options, func(o Option) bool { return o.Value == v })
}

// ValidValue reports whether v is an acceptable value for f.
func (f Field) ValidValue(v string) bool {
	switch f.Type {
	case FieldSelect:
		return f.HasOption(v)
	case FieldToggle:
		return v == "true" || v == "false"
	case FieldTriState:
		return v == "ignore" || v == "include" || v == "exclude"
	case FieldSort:
		by, dir, ok := cutLast(v, ":")
		return v == "" || ok && (dir == "asc" || dir == "desc") && f.HasOption(by)
	case FieldMulti:
		var vs []string
		if len(v) > 4096 || json.Unmarshal([]byte(v), &vs) != nil || vs == nil {
			return false
		}
		seen := map[string]bool{}
		for _, x := range vs {
			if seen[x] || !f.HasOption(x) {
				return false
			}
			seen[x] = true
		}
		return true
	case FieldGroup, FieldHeader, FieldSeparator:
		return false
	}
	return len(v) <= maxPrefValue
}

// maxPrefValue bounds a text or secret value.
const maxPrefValue = 4096

func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

// MaxIconSize caps a plugin's icon.
const MaxIconSize = 64 << 10

// IconType returns the media type of an acceptable icon, or "" if b is too
// big or not a PNG, JPEG or WebP. Clients get only these, labelled by
// what the bytes are.
func IconType(b []byte) string {
	if len(b) > MaxIconSize {
		return ""
	}
	switch t := http.DetectContentType(b); t {
	case "image/png", "image/jpeg", "image/webp":
		return t
	}
	return ""
}

// ValidHeaders checks request headers a plugin asks Shiki to send. Headers
// that frame the request itself are Shiki's to set.
func ValidHeaders(h map[string]string) error {
	for k, v := range h {
		if !validHeaderName(k) {
			return fmt.Errorf("invalid header name %q", k)
		}
		switch http.CanonicalHeaderKey(k) {
		case "Host", "Content-Length", "Transfer-Encoding", "Connection", "Upgrade", "Te", "Trailer":
			return fmt.Errorf("header %s cannot be set", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("header %s: invalid value", k)
		}
	}
	return nil
}

func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// normalizeHost validates and canonicalizes a bare host name or IP literal for
// SourceInfo.Hosts and outbound request matching. DNS names are lowercased with
// an optional single trailing dot removed; IP literals must not carry a zone.
func normalizeHost(s string) (string, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return "", fmt.Errorf("invalid host %q", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return "", fmt.Errorf("invalid host %q", s)
		}
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		if addr.Zone() != "" {
			return "", fmt.Errorf("invalid host %q", s)
		}
		return addr.String(), nil
	}
	host := strings.ToLower(strings.TrimSuffix(s, "."))
	if len(host) == 0 || len(host) > 253 {
		return "", fmt.Errorf("invalid host %q", s)
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid host %q", s)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", fmt.Errorf("invalid host %q", s)
			}
		}
	}
	return host, nil
}
