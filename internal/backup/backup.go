// Package backup imports and exports user data as Mihon-compatible backups.
//
// Import maps a decoded backup onto one user. Sources Shiki has no plugin
// for become foreign sources, so every manga, chapter and reading record is
// kept and stays readable. Fields Shiki does not model are stored as the
// importing user's residue and written back by Export.
package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// MissingSource is a Mihon source in a backup that no plugin serves.
type MissingSource struct {
	MihonID    int64
	Name       string
	MangaCount int
}

// Validate lists the backup's sources that no installed plugin serves.
// Their manga still import, as foreign sources that cannot be refreshed.
func Validate(ctx context.Context, db *store.DB, b *mihon.Backup) ([]MissingSource, error) {
	names := sourceNames(b)
	counts := map[int64]int{}
	for _, m := range b.Manga {
		counts[m.Source]++
	}
	var out []MissingSource
	for id, n := range counts {
		served, err := db.MihonSourceServed(ctx, id)
		if err != nil {
			return nil, err
		}
		if !served {
			out = append(out, MissingSource{MihonID: id, Name: names[id], MangaCount: n})
		}
	}
	slices.SortFunc(out, func(a, b MissingSource) int { return b.MangaCount - a.MangaCount })
	return out, nil
}

// Report summarises an import.
type Report struct {
	Manga           int
	Chapters        int
	Failed          []Failure
	OrphanHistory   int // history entries naming a chapter the backup does not list
	UnknownCategory int // manga category references with no matching category
}

type Failure struct {
	Title string
	URL   string
	Err   string
}

// Import merges the backup into the user's data. Each manga is merged in its
// own transaction; one that fails is reported and the rest continue.
// Importing the same backup again changes nothing. progress, if not nil, is
// called after each manga.
func Import(ctx context.Context, db *store.DB, uid model.UserID, b *mihon.Backup, progress func(done, total int)) (Report, error) {
	var rep Report
	cats := make([]store.ImportCategory, 0, len(b.Categories))
	byOrder := map[int64]string{}
	ordered := slices.Clone(b.Categories)
	slices.SortStableFunc(ordered, func(x, y mihon.Category) int { return int(x.Order - y.Order) })
	for _, c := range ordered {
		cats = append(cats, store.ImportCategory{Name: c.Name, Flags: c.Flags, Meta: c.Meta, Residue: c.Unknown})
		// Manga name categories by order; Mihon takes the first category
		// of an order that several share. A nameless one is not imported.
		if _, ok := byOrder[c.Order]; !ok && c.Name != "" {
			byOrder[c.Order] = c.Name
		}
	}
	catIDs, err := db.ImportCategories(ctx, uid, cats)
	if err != nil {
		return rep, fmt.Errorf("backup: categories: %w", err)
	}
	if err := db.SetMeta(ctx, uid, globalMeta(b.Meta)); err != nil {
		return rep, fmt.Errorf("backup: global meta: %w", err)
	}
	if err := db.SetBackupResidue(ctx, uid, b.Unknown); err != nil {
		return rep, fmt.Errorf("backup: %w", err)
	}

	names := sourceNames(b)
	sources := map[int64]model.SourceID{}
	for i, m := range b.Manga {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		src, ok := sources[m.Source]
		if !ok {
			if src, err = db.ResolveMihonSource(ctx, m.Source, names[m.Source]); err != nil {
				return rep, fmt.Errorf("backup: source %d: %w", m.Source, err)
			}
			sources[m.Source] = src
		}
		in, orphans, unknownCats, err := toImport(m, byOrder, catIDs)
		if err == nil {
			rep.OrphanHistory += orphans
			rep.UnknownCategory += unknownCats
			_, err = db.ImportManga(ctx, uid, src, in)
		}
		if err != nil {
			rep.Failed = append(rep.Failed, Failure{Title: m.Title, URL: m.URL, Err: err.Error()})
		} else {
			rep.Manga++
			rep.Chapters += len(in.Chapters)
		}
		if progress != nil {
			progress(i+1, len(b.Manga))
		}
	}
	return rep, nil
}

func sourceNames(b *mihon.Backup) map[int64]string {
	names := map[int64]string{}
	for _, s := range b.Sources {
		names[s.SourceID] = sourceName(s.Name)
	}
	return names
}

// maxSourceName caps, in characters, a source name taken from a backup.
// The name labels a foreign source that every user sees.
const maxSourceName = 100

// sourceName cleans a source name from a backup: control characters and
// invalid bytes go, and the rest is cut to maxSourceName characters.
func sourceName(name string) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(name) {
		if n == maxSourceName {
			break
		}
		if r != utf8.RuneError && !unicode.IsControl(r) {
			b.WriteRune(r)
			n++
		}
	}
	return strings.TrimSpace(b.String())
}

func globalMeta(kv map[string]string) map[model.MetaKey]string {
	out := make(map[model.MetaKey]string, len(kv))
	for k, v := range kv {
		if k != "" {
			out[model.MetaKey{Scope: model.MetaGlobal, Key: k}] = v
		}
	}
	return out
}

func toImport(m mihon.Manga, byOrder map[int64]string, catIDs map[string]model.CategoryID) (in store.ImportManga, orphanHistory, unknownCats int, err error) {
	tracks, residue, err := splitTracks(m.Unknown)
	if err != nil {
		return in, 0, 0, err
	}
	in = store.ImportManga{
		Info: model.MangaInfo{
			URL: m.URL, Title: m.Title, Author: m.Author, Artist: m.Artist, Description: m.Description,
			Genres: m.Genres, Status: model.MangaStatus(m.Status), ThumbnailURL: m.ThumbnailURL, Initialized: m.Initialized,
		},
		InLibrary: m.Favorite,
		AddedAt:   millis(m.DateAdded),
		Tracks:    tracks,
		Meta:      m.Meta,
		Residue:   residue,
	}
	for _, order := range m.Categories {
		id, ok := catIDs[byOrder[order]]
		if !ok {
			unknownCats++
			continue
		}
		in.Categories = append(in.Categories, id)
	}

	type hist struct{ last, dur int64 }
	history := map[string]hist{}
	for _, h := range m.History {
		cur := history[h.URL]
		history[h.URL] = hist{last: max(cur.last, h.LastRead), dur: cur.dur + h.ReadDuration}
	}
	for _, c := range m.Chapters {
		h := history[c.URL]
		delete(history, c.URL)
		in.Chapters = append(in.Chapters, store.ImportChapter{
			Info: model.ChapterInfo{
				URL: c.URL, Name: c.Name, Scanlator: c.Scanlator, Number: float64(c.ChapterNumber),
				SourceOrder: int(c.SourceOrder), UploadedAt: millis(c.DateUpload),
			},
			FetchedAt:    millis(c.DateFetch),
			Read:         c.Read,
			Bookmarked:   c.Bookmark,
			LastPage:     int(max(min(c.LastPageRead, 1<<31-1), 0)),
			LastReadAt:   millis(h.last),
			ReadDuration: time.Duration(h.dur) * time.Millisecond,
			Meta:         c.Meta,
			Residue:      c.Unknown,
		})
	}
	return in, len(history), unknownCats, nil
}

func millis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// ExportReport lists manga Export had to leave out.
type ExportReport struct {
	// Manga whose source has no Mihon id, so Mihon could not place them.
	NoMihonSource []string
}

// Export builds a Mihon-compatible backup of the user's data.
func Export(ctx context.Context, db *store.DB, uid model.UserID) (*mihon.Backup, ExportReport, error) {
	var rep ExportReport
	data, err := db.ExportUser(ctx, uid)
	if err != nil {
		return nil, rep, err
	}
	b := &mihon.Backup{Meta: data.GlobalMeta, Unknown: data.BackupResidue}
	order := map[model.CategoryID]int64{}
	for _, c := range data.Categories {
		order[c.ID] = int64(c.Sort)
		b.Categories = append(b.Categories, mihon.Category{Name: c.Name, Order: int64(c.Sort), Flags: c.Flags, Meta: c.Meta, Unknown: c.Residue})
	}
	seen := map[int64]bool{}
	for _, m := range data.Manga {
		if m.MihonSource == 0 {
			rep.NoMihonSource = append(rep.NoMihonSource, m.Title)
			continue
		}
		if !seen[m.MihonSource] {
			seen[m.MihonSource] = true
			b.Sources = append(b.Sources, mihon.Source{Name: m.SourceName, SourceID: m.MihonSource})
		}
		unknown, err := joinTracks(m.Residue, m.Tracks)
		if err != nil {
			return nil, rep, fmt.Errorf("backup: manga %q: %w", m.Title, err)
		}
		bm := mihon.Manga{
			Source: m.MihonSource, URL: m.URL, Title: m.Title, Artist: m.Artist, Author: m.Author,
			Description: m.Description, Genres: m.Genres, Status: int32(m.Status), ThumbnailURL: m.ThumbnailURL,
			Favorite: m.InLibrary, Initialized: m.Initialized, Meta: m.Meta, Unknown: unknown,
		}
		if m.InLibrary {
			bm.DateAdded = m.AddedAt.UnixMilli()
		}
		for _, c := range m.Categories {
			bm.Categories = append(bm.Categories, order[c])
		}
		for _, c := range m.Chapters {
			bc := mihon.Chapter{
				URL: c.URL, Name: c.Name, Scanlator: c.Scanlator, ChapterNumber: float32(c.Number),
				SourceOrder: int64(c.SourceOrder), DateFetch: c.FetchedAt.UnixMilli(), Meta: c.Meta, Unknown: c.Residue,
			}
			if !c.UploadedAt.IsZero() {
				bc.DateUpload = c.UploadedAt.UnixMilli()
			}
			if c.HasState {
				bc.Read, bc.Bookmark, bc.LastPageRead = c.State.Read, c.State.Bookmarked, int64(c.State.LastPage)
				if !c.State.LastReadAt.IsZero() {
					bm.History = append(bm.History, mihon.History{
						URL: c.URL, LastRead: c.State.LastReadAt.UnixMilli(), ReadDuration: c.ReadDuration.Milliseconds(),
					})
				}
			}
			bm.Chapters = append(bm.Chapters, bc)
		}
		b.Manga = append(b.Manga, bm)
	}
	return b, rep, nil
}
