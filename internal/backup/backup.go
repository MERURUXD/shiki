// Package backup imports and exports user data as Mihon-compatible backups.
//
// Import maps a decoded backup onto one user. Sources Shiki has no plugin
// for become foreign sources, so every manga, chapter and reading record is
// kept and stays readable. Fields Shiki does not model are stored as the
// importing user's residue and written back by Export.
package backup

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/chapteralias"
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
	OrphanHistory   int // unmatched history in successfully imported manga
	UnknownCategory int // unmatched category references in successfully imported manga
	// MetaAccounts lists the Suwayomi accounts Sukimi's per-account chapter
	// meta spans, when there were several and Options named none. With one
	// account, or the named one, its keys are copied bare.
	MetaAccounts []int64
	// MetaAccountWarning says Options.MetaAccount named an account the
	// backup has numbered bookmarks for other accounts but not for it. The
	// import still succeeded; the numbered keys stayed as they are and
	// none were copied bare. Empty when the backup has no numbered keys
	// at all: its account may simply have no bookmarks.
	MetaAccountWarning string
}

// Options adjusts an import.
type Options struct {
	// MetaAccount names the Suwayomi account the backup was taken as: only
	// its per-account chapter meta is copied bare. Nil leaves it to the
	// backup, which decides only when it holds a single account.
	MetaAccount *int64
	// PreferBackup makes the backup's values replace the user's own where
	// both have one: metadata such as tags and NSFW marks, and the join
	// times of favorites and later. Otherwise the backup only fills in what
	// the user lacks. What merges without loss, such as reading progress,
	// does so either way.
	PreferBackup bool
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
func Import(ctx context.Context, db *store.DB, uid model.UserID, b *mihon.Backup, opts Options, progress func(done, total int)) (Report, error) {
	var rep Report
	names := sourceNames(b)
	sourceResidue, err := nestedResidue(b, names)
	if err != nil {
		return rep, err
	}
	// Import also accepts backups constructed without the wire decoder.
	residueBytes := 0
	for _, c := range b.Categories {
		if len(c.Unknown) > mihon.MaxCategoryResidueBytes-residueBytes {
			return rep, fmt.Errorf("backup: categories: %w", mihon.ErrTooLarge)
		}
		residueBytes += len(c.Unknown)
	}
	cats := make([]store.ImportCategory, 0, len(b.Categories))
	byOrder := map[int64]string{}
	byName := map[string]int{}
	ordered := slices.Clone(b.Categories)
	slices.SortStableFunc(ordered, func(x, y mihon.Category) int { return cmp.Compare(x.Order, y.Order) })
	for _, c := range ordered {
		if c.Name == "" {
			continue
		}
		// Manga name categories by order; Mihon takes the first category
		// of an order that several share.
		if _, ok := byOrder[c.Order]; !ok {
			byOrder[c.Order] = c.Name
		}
		if i, ok := byName[c.Name]; ok {
			cat := &cats[i]
			// Shiki has one category per name and can store one flags value.
			if cat.Flags == 0 {
				cat.Flags = c.Flags
			}
			// Preserve occurrences from every same-name category in this
			// upload. Deduplication applies between imports.
			cat.Residue = append(cat.Residue, c.Unknown...)
			if cat.Meta == nil && len(c.Meta) > 0 {
				cat.Meta = make(map[string]string, len(c.Meta))
			}
			maps.Copy(cat.Meta, c.Meta)
			continue
		}
		byName[c.Name] = len(cats)
		cats = append(cats, store.ImportCategory{
			Name: c.Name, Flags: c.Flags, Meta: maps.Clone(c.Meta), Residue: slices.Clip(c.Unknown),
		})
	}
	catIDs, err := db.ImportCategories(ctx, uid, cats, opts.PreferBackup, mihon.MaxCategoryResidueBytes, mihon.MergeCategoryResidue)
	if err != nil {
		return rep, fmt.Errorf("backup: categories: %w", err)
	}
	// Before any entry is imported, so a mark cannot match a manga this
	// import creates.
	refs := make([]store.BackupMangaRef, len(b.Manga))
	for i, m := range b.Manga {
		refs[i] = store.BackupMangaRef{MihonSource: m.Source, URL: m.URL}
	}
	if err := db.ImportGlobalMeta(ctx, uid, globalMeta(b.Meta), refs, opts.PreferBackup); err != nil {
		return rep, fmt.Errorf("backup: global meta: %w", err)
	}
	if err := db.SetBackupResidue(ctx, uid, b.Unknown); err != nil {
		return rep, fmt.Errorf("backup: %w", err)
	}
	if err := db.ImportMihonSourceResidue(ctx, uid, sourceResidue, mihon.MaxHistorySourceResidueBytes); err != nil {
		return rep, fmt.Errorf("backup: source fields: %w", err)
	}

	account := int64(-1)
	accounts := MetaAccounts(b)
	switch {
	case opts.MetaAccount != nil && len(accounts) > 0 && !slices.Contains(accounts, *opts.MetaAccount):
		// The backup numbers bookmarks for other accounts: say so, but keep
		// the import and never copy keys of an account that is not named.
		rep.MetaAccountWarning = fmt.Sprintf("backup has no numbered bookmarks for account %d; the other accounts' bookmarks were left unchanged", *opts.MetaAccount)
	case opts.MetaAccount != nil:
		account = *opts.MetaAccount
	case len(accounts) == 1:
		account = accounts[0]
	case len(accounts) > 1:
		rep.MetaAccounts = accounts
	}

	type backupSource struct {
		id          model.SourceID
		chapterRule string
	}
	sources := map[int64]backupSource{}
	for i, m := range b.Manga {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		src, ok := sources[m.Source]
		var importErr error
		if !ok {
			src.id, src.chapterRule, importErr = db.ResolveMihonBackupSource(ctx, m.Source, names[m.Source])
			if importErr == nil {
				sources[m.Source] = src
			} else {
				importErr = fmt.Errorf("source %d: %w", m.Source, importErr)
			}
		}
		var in store.ImportManga
		var orphans, unknownCats int
		if importErr == nil {
			in, orphans, unknownCats, importErr = toImport(m, byOrder, catIDs, account, src.chapterRule)
			if importErr == nil {
				in.PreferBackup = opts.PreferBackup
				_, importErr = db.ImportManga(ctx, uid, src.id, in)
			}
		}
		if importErr != nil {
			if err := ctx.Err(); err != nil {
				return rep, err
			}
			rep.Failed = append(rep.Failed, Failure{Title: m.Title, URL: m.URL, Err: importErr.Error()})
		} else {
			rep.Manga++
			rep.Chapters += len(in.Chapters)
			rep.OrphanHistory += orphans
			rep.UnknownCategory += unknownCats
		}
		if progress != nil {
			progress(i+1, len(b.Manga))
		}
	}
	return rep, nil
}

func nestedResidue(b *mihon.Backup, names map[int64]string) ([]store.MihonSourceResidue, error) {
	remaining := mihon.MaxHistorySourceResidueBytes
	for _, m := range b.Manga {
		for _, h := range m.History {
			if len(h.Unknown) != 0 {
				// Pay for the history record and its URL in case it has no chapter.
				remaining -= 128 + len(h.URL) + len(h.Unknown)
				if remaining < 0 {
					return nil, fmt.Errorf("backup: history fields: %w", mihon.ErrTooLarge)
				}
			}
		}
	}
	var sources []store.MihonSourceResidue
	byID := map[int64]int{}
	for _, s := range b.Sources {
		if len(s.Unknown) == 0 {
			continue
		}
		remaining -= 64 + len(names[s.SourceID]) + len(s.Unknown)
		if remaining < 0 {
			return nil, fmt.Errorf("backup: source fields: %w", mihon.ErrTooLarge)
		}
		i, ok := byID[s.SourceID]
		if !ok {
			i = len(sources)
			byID[s.SourceID] = i
			sources = append(sources, store.MihonSourceResidue{ID: s.SourceID, Name: names[s.SourceID]})
		}
		sources[i].Data = append(sources[i].Data, s.Unknown...)
	}
	return sources, nil
}

func sourceNames(b *mihon.Backup) map[int64]string {
	names := map[int64]string{}
	for _, s := range b.Sources {
		names[s.SourceID] = SourceName(s.Name)
	}
	return names
}

// maxSourceName caps, in characters, a source name taken from a backup or
// another Mihon-family server. It labels a foreign source every user sees.
const maxSourceName = 100

// SourceName cleans a source name from a backup or another Mihon-family
// server: control characters and invalid bytes go, and the rest is cut to
// maxSourceName characters.
func SourceName(name string) string {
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
		if strings.HasPrefix(k, store.WorkMarkPrefix) {
			continue
		}
		if k != "" {
			out[model.MetaKey{Scope: model.MetaGlobal, Key: k}] = v
		}
	}
	return out
}

// toImport converts one manga. account, if not negative, is the Suwayomi
// account whose per-account chapter meta becomes the user's own.
func toImport(m mihon.Manga, byOrder map[int64]string, catIDs map[string]model.CategoryID, account int64, chapterRule string) (in store.ImportManga, orphanHistory, unknownCats int, err error) {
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
	// A status Mihon does not know shows as unknown there too; a refresh
	// brings the source's own.
	if !in.Info.Status.Valid() {
		in.Info.Status = model.StatusUnknown
	}
	for _, order := range m.Categories {
		id, ok := catIDs[byOrder[order]]
		if !ok {
			unknownCats++
			continue
		}
		in.Categories = append(in.Categories, id)
	}

	chapterURL := func(u string) string { return chapteralias.Canonical(chapterRule, m.URL, u) }
	rawHistory := map[string]mihon.History{}
	var historyOrder []string

	for _, h := range m.History {
		cur, exists := rawHistory[h.URL]
		if chapterRule != "" && !exists {
			historyOrder = append(historyOrder, h.URL)
		}
		cur.LastRead = max(cur.LastRead, h.LastRead)
		const maxDuration = math.MaxInt64 / int64(time.Millisecond)
		cur.ReadDuration += min(max(0, h.ReadDuration), maxDuration-cur.ReadDuration)
		cur.Unknown = append(cur.Unknown, h.Unknown...)
		rawHistory[h.URL] = cur
	}
	history := rawHistory
	if chapterRule != "" {
		history = make(map[string]mihon.History, len(rawHistory))
		for _, raw := range historyOrder {
			h := rawHistory[raw]
			u := chapterURL(raw)
			cur := history[u]
			cur.LastRead = max(cur.LastRead, h.LastRead)
			// Identical content described by both URL spellings is not two
			// separate reading totals.
			cur.ReadDuration = max(cur.ReadDuration, h.ReadDuration)
			cur.Unknown = append(cur.Unknown, h.Unknown...)
			history[u] = cur
		}
	}
	for _, c := range m.Chapters {
		u := chapterURL(c.URL)
		h := history[u]
		delete(history, u)
		in.Chapters = append(in.Chapters, store.ImportChapter{
			Info: model.ChapterInfo{
				URL: u, Name: c.Name, Scanlator: c.Scanlator, Number: finite(c.ChapterNumber, -1),
				SourceOrder: int(c.SourceOrder), UploadedAt: millis(c.DateUpload),
			},
			FetchedAt:      millis(c.DateFetch),
			Read:           c.Read,
			Bookmarked:     c.Bookmark,
			LastPage:       int(max(min(c.LastPageRead, 1<<31-1), 0)),
			LastReadAt:     millis(h.LastRead),
			ReadDuration:   time.Duration(h.ReadDuration) * time.Millisecond,
			Meta:           withBareKeys(c.Meta, account),
			Residue:        c.Unknown,
			HistoryResidue: h.Unknown,
		})
	}
	orphans := map[string][]mihon.History{}
	for _, h := range m.History {
		if _, unmatched := history[chapterURL(h.URL)]; unmatched && len(h.Unknown) > 0 {
			orphans[h.URL] = append(orphans[h.URL], h)
		}
	}
	if len(orphans) > 0 {
		in.OrphanHistory = make(map[string][]byte, len(orphans))
		for url, records := range orphans {
			in.OrphanHistory[url] = mihon.MarshalOrphanHistory(records)
		}
	}
	return in, len(history), unknownCats, nil
}

// finite returns v as the decimal it was written as, or unknown when v is NaN
// or infinite: SQLite stores NaN
// as NULL, and JSON has no infinities, so either would fail every response
// that carries the value.
func finite(v float32, unknown float64) float64 {
	if f := mihon.Decimal(v); !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f
	}
	return unknown
}

// maxMillis is the start of the year 9999. Later times cannot be written as
// JSON or RFC 3339, so every response carrying one would fail; a backup that
// holds one holds no real time.
const maxMillis = 253370764800000

func millis(ms int64) time.Time {
	if ms <= 0 || ms >= maxMillis {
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
	return ExportWithin(ctx, db, uid, 0)
}

// ExportWithin builds a backup after checking the store's export budget.
func ExportWithin(ctx context.Context, db *store.DB, uid model.UserID, budget int64) (*mihon.Backup, ExportReport, error) {
	return ExportWithinExcludingSource(ctx, db, uid, budget, 0)
}

// ExportWithinExcludingSource behaves like ExportWithin while excluding manga
// belonging to excludeSource when excludeSource is non-zero.
func ExportWithinExcludingSource(ctx context.Context, db *store.DB, uid model.UserID, budget int64, excludeSource model.SourceID) (*mihon.Backup, ExportReport, error) {
	var rep ExportReport
	data, err := db.ExportUserWithinExcludingSource(ctx, uid, budget, excludeSource)
	if err != nil {
		return nil, rep, err
	}
	maps.DeleteFunc(data.GlobalMeta, func(key, _ string) bool { return strings.HasPrefix(key, store.WorkMarkPrefix) })
	b := &mihon.Backup{Meta: data.GlobalMeta, Unknown: data.BackupResidue}
	order := make(map[model.CategoryID]int64, len(data.Categories))
	for i, c := range data.Categories {
		order[c.ID] = int64(i)
		b.Categories = append(b.Categories, mihon.Category{Name: c.Name, Order: int64(i), Flags: c.Flags, Meta: c.Meta, Unknown: c.Residue})
	}
	seen := map[int64]bool{}
	sourceResidue := make(map[int64][]byte, len(data.SourceResidue))
	for _, s := range data.SourceResidue {
		sourceResidue[s.ID] = s.Data
	}
	b.Manga = slices.Grow(b.Manga, len(data.Manga))
	for _, m := range data.Manga {
		if !m.HasMihonSource {
			rep.NoMihonSource = append(rep.NoMihonSource, m.Title)
			continue
		}
		if !seen[m.MihonSource] {
			seen[m.MihonSource] = true
			b.Sources = append(b.Sources, mihon.Source{Name: m.SourceName, SourceID: m.MihonSource, Unknown: sourceResidue[m.MihonSource]})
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
		bm.Chapters = slices.Grow(bm.Chapters, len(m.Chapters))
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
			}
			if stored := m.OrphanHistory[c.URL]; len(stored) > 0 || !c.State.LastReadAt.IsZero() || len(c.HistoryResidue) > 0 {
				h, err := exportChapterHistory(c, stored)
				if err != nil {
					return nil, rep, fmt.Errorf("backup: manga %q history fields: %w", m.Title, err)
				}
				bm.History = append(bm.History, h)
				delete(m.OrphanHistory, c.URL)
			}
			bm.Chapters = append(bm.Chapters, bc)
		}
		for _, url := range slices.Sorted(maps.Keys(m.OrphanHistory)) {
			records, err := mihon.UnmarshalOrphanHistory(m.OrphanHistory[url])
			if err != nil {
				return nil, rep, fmt.Errorf("backup: manga %q history fields: %w", m.Title, err)
			}
			bm.History = append(bm.History, records...)
		}
		b.Manga = append(b.Manga, bm)
	}
	for _, s := range data.SourceResidue {
		if !seen[s.ID] {
			b.Sources = append(b.Sources, mihon.Source{Name: s.Name, SourceID: s.ID, Unknown: s.Data})
		}
	}
	return b, rep, nil
}

func exportChapterHistory(c store.ExportChapter, stored []byte) (mihon.History, error) {
	h := mihon.History{URL: c.URL, Unknown: c.HistoryResidue}
	if !c.State.LastReadAt.IsZero() {
		h.LastRead = c.State.LastReadAt.UnixMilli()
		h.ReadDuration = c.ReadDuration.Milliseconds()
	}
	if len(stored) == 0 {
		return h, nil
	}
	records, err := mihon.UnmarshalOrphanHistory(stored)
	if err != nil {
		return h, err
	}
	// The formerly unmatched records were never imported into Shiki's
	// reading history. Carry their unknown fields without adding their time.
	var unknown []byte
	for _, record := range records {
		unknown = append(unknown, record.Unknown...)
	}
	h.Unknown, err = mihon.MergeHistoryResidue(h.Unknown, unknown)
	return h, err
}
