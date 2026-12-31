package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func validateShelf(s Shelf) error {
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 256 || s.Position < 0 || s.Position > 1_000_000 {
		return fmt.Errorf("%w: invalid shelf name or position", model.ErrInvalid)
	}
	return validateShelfRules(s)
}

func validateSystemRules(s Shelf) error {
	if s.Match != "all" || len(s.Rules) != 1 || s.Rules[0] != (ShelfRule{Field: "nsfw", Op: "is"}) {
		return fmt.Errorf("%w: fixed system shelf rules", model.ErrInvalid)
	}
	return nil
}

func validateShelfRules(s Shelf) error {
	if (s.Match != "all" && s.Match != "any") || len(s.Rules) < 1 || len(s.Rules) > 32 {
		return fmt.Errorf("%w: invalid shelf match or rule count", model.ErrInvalid)
	}
	for i, r := range s.Rules {
		if !validShelfRule(r) {
			return fmt.Errorf("%w: invalid shelf rule %d", model.ErrInvalid, i)
		}
	}
	return nil
}

func validShelfRule(r ShelfRule) bool {
	membership := r.Op == "is" || r.Op == "isNot"
	switch r.Field {
	case "source", "category":
		return membership && r.Number > 0 && r.Text == ""
	case "genre", "tag", "author":
		return membership && r.Number == 0 && strings.TrimSpace(r.Text) != "" && len(r.Text) <= 256
	case "started", "favorite", "later", "nsfw":
		return membership && r.Number == 0 && r.Text == ""
	case "unread", "downloaded", "downloadedUnread", "lastReadDays", "updatedDays", "estimatedMinutes":
		return (r.Op == "gte" || r.Op == "lte" || r.Op == "eq") && r.Number >= 0 && r.Number <= 1_000_000 && r.Text == ""
	}
	return false
}

// A single unsupported condition disables the whole background selector,
// even when another branch of an "any" shelf would match.
func (s Shelf) BackgroundBlock() string {
	if s.InvalidCategory {
		return "missingCategory"
	}
	if validateShelf(s) != nil {
		return "invalidRule"
	}
	block := ""
	for _, r := range s.Rules {
		switch r.Field {
		case "estimatedMinutes":
			return "clientOnly"
		case "downloaded", "downloadedUnread":
			block = "downloadDependent"
		}
	}
	return block
}

type shelfMatch uint8

const (
	shelfUnknown shelfMatch = iota
	shelfNo
	shelfYes
)

func (s Shelf) matches(f *shelfFacts, at time.Time) shelfMatch {
	if s.InvalidCategory {
		return shelfUnknown
	}
	all := s.Match == "all"
	result := shelfNo
	if all {
		result = shelfYes
	}
	for _, r := range s.Rules {
		m := r.test(f, at)
		if m == shelfUnknown {
			result = shelfUnknown
			continue
		}
		if (m == shelfYes) != all {
			return m
		}
	}
	return result
}

func (r ShelfRule) test(f *shelfFacts, at time.Time) shelfMatch {
	var yes bool
	switch r.Field {
	case "category":
		yes = slices.Contains(f.Categories, model.CategoryID(r.Number))
	case "source":
		yes = slices.Contains(f.Sources, model.SourceID(r.Number))
	case "author", "tag", "genre":
		values := f.Authors
		if r.Field == "tag" {
			values = f.Tags
		}
		if r.Field == "genre" {
			values = f.Genres
		}
		yes = slices.ContainsFunc(values, func(v string) bool { return strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(r.Text)) })
	case "started":
		if !f.Started && !f.Complete {
			return shelfUnknown
		}
		yes = f.Started
	case "nsfw":
		yes = f.NSFW
	case "favorite":
		yes = f.Favorite
	case "later":
		yes = f.Later
	default:
		var n int64
		switch r.Field {
		case "lastReadDays", "updatedDays":
			t := f.LastRead
			if r.Field == "updatedDays" {
				t = f.Updated
			}
			if t.IsZero() {
				return shelfUnknown
			}
			n = max(0, int64(at.Sub(t)/(24*time.Hour)))
		case "unread":
			if !f.Complete {
				return shelfUnknown
			}
			n = int64(f.Unread)
		case "downloaded", "downloadedUnread":
			n = int64(f.Downloaded)
			if r.Field == "downloadedUnread" {
				if !f.Complete {
					return shelfUnknown
				}
				n = int64(f.DownloadedUnread)
			} else if f.HasDownload {
				n = max(1, n)
			}
			uncertainUnread := r.Field == "downloadedUnread" && f.DownloadedUnreadUncertain
			if !f.Complete || f.HasWithdrawnDownload || len(f.unverifiedVersions) != 0 || uncertainUnread {
				// Only comparisons decided by a positive lower bound are safe.
				if n == 0 || r.Number > n || r.Number == n && r.Op != "gte" {
					return shelfUnknown
				}
			}
		default:
			return shelfUnknown
		}
		yes = (r.Op == "eq" && n == r.Number) || (r.Op == "gte" && n >= r.Number) || (r.Op == "lte" && n <= r.Number)
	}
	if r.Op == "isNot" {
		yes = !yes
	}
	if yes {
		return shelfYes
	}
	return shelfNo
}

// ShelfResult lists cards by primary manga. Included and Excluded are the
// cards an override puts on or keeps off the shelf; Included are in Matched.
type ShelfResult struct {
	Shelf
	Matched, Unknown    []model.MangaID
	Included, Excluded  []model.MangaID
	UnverifiedDownloads []model.MangaID
}

type shelfChapterMode uint8

const (
	shelfChaptersNone shelfChapterMode = iota
	shelfChaptersActivity
	shelfChaptersStarted
	shelfChaptersCounts
)

func shelfRuleChapterMode(field string) shelfChapterMode {
	switch field {
	case "category", "source", "author", "tag", "genre", "favorite", "later", "nsfw", "estimatedMinutes":
		return shelfChaptersNone
	case "lastReadDays", "updatedDays":
		return shelfChaptersActivity
	case "started":
		return shelfChaptersStarted
	default:
		return shelfChaptersCounts
	}
}

func (r ShelfRule) dependsOnDownloads() bool {
	return r.Field == "downloaded" || r.Field == "downloadedUnread"
}

func needsDownloadFiles(rules []ShelfRule) bool {
	return slices.ContainsFunc(rules, ShelfRule.dependsOnDownloads)
}

func shelfRulesChapterMode(rules []ShelfRule) shelfChapterMode {
	mode := shelfChaptersNone
	for _, r := range rules {
		if m := shelfRuleChapterMode(r.Field); m > mode {
			mode = m
			if mode == shelfChaptersCounts {
				return mode
			}
		}
	}
	return mode
}

// shelvesChapterMode computes the highest chapter-loading tier required by any
// valid shelf. Invalid shelves never evaluate rules in DB.Shelves and are skipped.
// Unknown fields conservatively return shelfChaptersCounts.
func shelvesChapterMode(shelves []Shelf) shelfChapterMode {
	mode := shelfChaptersNone
	for _, s := range shelves {
		if s.InvalidCategory || validateShelf(s) != nil {
			continue
		}
		if m := shelfRulesChapterMode(s.Rules); m > mode {
			mode = m
			if mode == shelfChaptersCounts {
				return mode
			}
		}
	}
	return mode
}

func shelfRuleNeedsChapters(field string) bool {
	return shelfRuleChapterMode(field) != shelfChaptersNone
}

// shelvesNeedChapters reports whether any valid shelf requires chapter-derived
// facts. Invalid shelves never evaluate rules in DB.Shelves and are skipped.
// Unknown fields conservatively return true.
func shelvesNeedChapters(shelves []Shelf) bool {
	return shelvesChapterMode(shelves) != shelfChaptersNone
}

// Shelves evaluates all rules against one account snapshot. A primary manga
// identifies a card even when that card has no work ID.
func (db *DB) Shelves(ctx context.Context, uid model.UserID) ([]ShelfResult, error) {
	return db.ShelvesForDevice(ctx, uid, ShelfScope{})
}

func (db *DB) ShelvesForDevice(ctx context.Context, uid model.UserID, scope ShelfScope) ([]ShelfResult, error) {
	var out []ShelfResult
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		shelves, err := listShelves(ctx, tx, uid)
		if err != nil || len(shelves) == 0 {
			return err
		}
		if !slices.ContainsFunc(shelves, func(s Shelf) bool { return needsDownloadFiles(s.Rules) }) {
			scope.CheckFile = nil
		}
		facts, err := scope.loadFacts(ctx, tx, uid, shelvesChapterMode(shelves))
		if err != nil {
			return err
		}
		at := time.Now()
		for _, s := range shelves {
			if err := ctx.Err(); err != nil {
				return err
			}
			result := s.evaluate(facts, at, validateShelf(s) == nil)
			out = append(out, result)
		}
		return nil
	})
	return out, err
}

func (s Shelf) evaluate(facts []shelfFacts, at time.Time, valid bool) ShelfResult {
	result := ShelfResult{Shelf: s}
	for i := range facts {
		f := &facts[i]
		mode := s.overrideMode(f)
		switch mode {
		case ShelfInclude:
			result.Included = append(result.Included, f.Primary)
		case ShelfExclude:
			result.Excluded = append(result.Excluded, f.Primary)
		}
		switch s.cardMatch(f, at, mode, valid) {
		case shelfYes:
			result.Matched = append(result.Matched, f.Primary)
		case shelfUnknown:
			result.Unknown = append(result.Unknown, f.Primary)
			// A device copy can settle the download condition even when
			// a different rule (for example a missing date) is undecided.
			if valid && !s.InvalidCategory && len(f.unverifiedVersions) != 0 && slices.ContainsFunc(s.Rules, func(r ShelfRule) bool {
				return r.dependsOnDownloads() && r.test(f, at) == shelfUnknown
			}) {
				result.UnverifiedDownloads = append(result.UnverifiedDownloads, f.Primary)
			}
		}
	}
	return result
}
