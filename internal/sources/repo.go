package sources

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
)

// A plugin repository is a directory of files served over HTTP:
//
//	index.json      the Index, as JSON
//	index.json.sig  base64 ed25519 signature of index.json's exact bytes
//	repo.pub        optional public key, for adding by URL alone
//	*.wasm          plugin modules, at URLs relative to index.json
//	icons           optional plugin icons, likewise
//
// Adding a repository pins its public key, given by the admin or discovered
// (see repokey.go): an index that does not verify against it is never used.

// IndexFormat is the index format this build reads.
const IndexFormat = 1

type Index struct {
	Format int    `json:"format"`
	Name   string `json:"name"`
	// Sequence numbers the repository's indexes in the order they were
	// issued. It is part of the signed bytes, so a server that has accepted
	// one index refuses an older one replayed in its place, which would
	// bring back plugin versions the repository has since replaced. Zero,
	// or no field, is an index from before sequences: a repository that
	// never served a sequence keeps working, one that has refuses it.
	Sequence int64        `json:"sequence,omitempty"`
	Plugins  []IndexEntry `json:"plugins"`
}

type IndexEntry struct {
	ID      string        `json:"id"`
	Version string        `json:"version"`
	ABI     int           `json:"abi"`
	SHA256  string        `json:"sha256"`
	Size    int64         `json:"size"`
	URL     string        `json:"url"` // relative to the index
	Sources []IndexSource `json:"sources"`
	// Icon is the icon the module ships, so that admins see it before
	// installing. Builds before icons ignore it.
	Icon *IndexFile `json:"icon,omitempty"`
}

// IndexFile is a file of the repository other than a module.
type IndexFile struct {
	URL    string `json:"url"` // relative to the index
	SHA256 string `json:"sha256"`
}

type IndexSource struct {
	Key           string `json:"key"`
	Name          string `json:"name"`
	Lang          string `json:"lang"`
	NSFW          bool   `json:"nsfw,omitempty"`
	ContentRating string `json:"contentRating,omitempty"`
}

func (s *IndexSource) normalizeRating() {
	s.ContentRating = model.NormalizeRating(s.ContentRating, s.NSFW)
	s.NSFW = s.ContentRating != model.RatingSafe
}

func (ix *Index) normalizeRatings() {
	for _, e := range ix.Plugins {
		for i := range e.Sources {
			e.Sources[i].normalizeRating()
		}
	}
}

func (ix *Index) normalizeLangs() {
	for i := range ix.Plugins {
		for j := range ix.Plugins[i].Sources {
			if lang, ok := plugin.NormalizeLang(ix.Plugins[i].Sources[j].Lang); ok {
				ix.Plugins[i].Sources[j].Lang = lang
			}
		}
	}
}

// Entry returns the index entry of a plugin.
func (ix Index) Entry(id string) (IndexEntry, bool) {
	for _, e := range ix.Plugins {
		if e.ID == id {
			return e, true
		}
	}
	return IndexEntry{}, false
}

const keyPrefix = "ed25519:"

// FormatPublicKey renders a key the way admins paste it.
func FormatPublicKey(k ed25519.PublicKey) string {
	return keyPrefix + base64.StdEncoding.EncodeToString(k)
}

// ParsePublicKey accepts FormatPublicKey's output, with or without prefix.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), keyPrefix))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("public key must be ed25519:<base64 of 32 bytes>")
	}
	return ed25519.PublicKey(b), nil
}

// SignIndex encodes and signs an index.
func SignIndex(key ed25519.PrivateKey, ix Index) (data, sig []byte, err error) {
	ix.Format = IndexFormat
	data, err = json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	sig = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)))
	return data, sig, nil
}

// VerifyIndex checks data against sig and parses it.
func VerifyIndex(key ed25519.PublicKey, data, sig []byte) (Index, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !ed25519.Verify(key, data, raw) {
		return Index{}, errors.New("repository index signature does not verify against the pinned key")
	}
	var ix Index
	if err := json.Unmarshal(data, &ix); err != nil {
		return Index{}, fmt.Errorf("repository index: %w", err)
	}
	if ix.Format != IndexFormat {
		return Index{}, fmt.Errorf("repository index format %d not supported", ix.Format)
	}
	if ix.Sequence < 0 {
		return Index{}, fmt.Errorf("repository index: negative sequence %d", ix.Sequence)
	}
	seenPlugins := make(map[string]struct{}, len(ix.Plugins))
	for i := range ix.Plugins {
		e := &ix.Plugins[i]
		if !plugin.ValidID(e.ID) {
			return Index{}, fmt.Errorf("repository index: invalid plugin id %q", e.ID)
		}
		if _, dup := seenPlugins[e.ID]; dup {
			return Index{}, fmt.Errorf("%w: repository index: duplicate plugin id %q", model.ErrInvalid, e.ID)
		}
		seenPlugins[e.ID] = struct{}{}
		if _, err := plugin.ParseVersion(e.Version); err != nil {
			return Index{}, fmt.Errorf("repository index: plugin %s: %w", e.ID, err)
		}
		if !isSHA256(e.SHA256) {
			return Index{}, fmt.Errorf("%w: repository index: plugin %s: invalid SHA-256", model.ErrInvalid, e.ID)
		}
		if _, err := parseRelativeRef(e.URL); err != nil {
			return Index{}, fmt.Errorf("repository index: plugin %s: %w", e.ID, err)
		}
		if e.Icon != nil {
			if e.Icon.URL == "" || !isSHA256(e.Icon.SHA256) {
				return Index{}, fmt.Errorf("%w: repository index: plugin %s: icon needs a URL and a SHA-256", model.ErrInvalid, e.ID)
			}
			if _, err := parseRelativeRef(e.Icon.URL); err != nil {
				return Index{}, fmt.Errorf("repository index: plugin %s: icon: %w", e.ID, err)
			}
		}
		seenKeys := make(map[string]struct{}, len(e.Sources))
		for j := range e.Sources {
			s := &e.Sources[j]
			if !plugin.ValidID(s.Key) {
				return Index{}, fmt.Errorf("%w: repository index: plugin %s: invalid source key %q", model.ErrInvalid, e.ID, s.Key)
			}
			if _, dup := seenKeys[s.Key]; dup {
				return Index{}, fmt.Errorf("%w: repository index: plugin %s: duplicate source key %q", model.ErrInvalid, e.ID, s.Key)
			}
			seenKeys[s.Key] = struct{}{}
			lang, ok := plugin.NormalizeLang(s.Lang)
			if !ok {
				return Index{}, fmt.Errorf("%w: repository index: plugin %s: source %s: invalid language %q", model.ErrInvalid, e.ID, s.Key, s.Lang)
			}
			s.Lang = lang
		}
	}
	ix.normalizeRatings()
	return ix, nil
}

func parseRelativeRef(ref string) (*url.URL, error) {
	if strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "//") {
		return nil, fmt.Errorf("%w: URL must be a relative path", model.ErrInvalid)
	}
	r, err := url.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: bad relative URL %q", model.ErrInvalid, ref)
	}
	if r.IsAbs() || r.Scheme != "" || r.Host != "" || r.Opaque != "" || r.User != nil {
		return nil, fmt.Errorf("%w: URL must be a relative path", model.ErrInvalid)
	}
	return r, nil
}

func isSHA256(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && s == strings.ToLower(s)
}

// IndexEntryFor describes a built plugin for an index.
func IndexEntryFor(m plugin.Manifest, sha256 string, size int64, url string) IndexEntry {
	e := IndexEntry{ID: m.ID, Version: m.Version, ABI: m.ABI, SHA256: sha256, Size: size, URL: url}
	for _, s := range m.Sources {
		lang := s.Lang
		if norm, ok := plugin.NormalizeLang(lang); ok {
			lang = norm
		}
		src := IndexSource{Key: s.Key, Name: s.Name, Lang: lang, NSFW: s.NSFW, ContentRating: s.ContentRating}
		src.normalizeRating()
		e.Sources = append(e.Sources, src)
	}
	return e
}
