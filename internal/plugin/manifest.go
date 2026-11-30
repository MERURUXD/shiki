package plugin

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// Validate checks a manifest and fills defaults: a select without a default
// takes its first option, a toggle defaults to "false".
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
		for _, id := range s.MihonIDs {
			if mihon[id] {
				return fmt.Errorf("source %s: Mihon id %d claimed twice", s.Key, id)
			}
			mihon[id] = true
		}
		if s.RateLimit < 0 || s.RateLimit > 100 {
			return fmt.Errorf("source %s: rate limit %v out of range", s.Key, s.RateLimit)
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
	}
	return nil
}

func validateFields(fs []Field, prefs bool) error {
	seen := map[string]bool{}
	for i := range fs {
		f := &fs[i]
		if f.Key == "" || seen[f.Key] {
			return fmt.Errorf("invalid or duplicate key %q", f.Key)
		}
		seen[f.Key] = true
		switch f.Type {
		case FieldSelect:
			if len(f.Options) == 0 {
				return fmt.Errorf("%s: select without options", f.Key)
			}
			if f.Default == "" {
				f.Default = f.Options[0].Value
			}
			if !f.HasOption(f.Default) {
				return fmt.Errorf("%s: default %q is not an option", f.Key, f.Default)
			}
		case FieldToggle:
			if f.Default == "" {
				f.Default = "false"
			}
			if f.Default != "true" && f.Default != "false" {
				return fmt.Errorf("%s: toggle default must be true or false", f.Key)
			}
		case FieldText:
		case FieldSecret:
			if !prefs {
				return fmt.Errorf("%s: secret is only valid for preferences", f.Key)
			}
		default:
			return fmt.Errorf("%s: unknown type %q", f.Key, f.Type)
		}
	}
	return nil
}

// effectivePrefs returns every preference of s: stored values that are
// still valid, defaults for the rest. Values of keys the source no longer
// declares are dropped.
func effectivePrefs(s SourceInfo, stored map[string]string) map[string]string {
	out := make(map[string]string, len(s.Preferences))
	for _, f := range s.Preferences {
		if v, ok := stored[f.Key]; ok && f.ValidValue(v) {
			out[f.Key] = v
		} else {
			out[f.Key] = f.Default
		}
	}
	return out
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
	}
	return len(v) <= 4096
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
