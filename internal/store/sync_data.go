package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

// SyncTx binds a sync projection and its edits to the caller's transaction.
type SyncTx struct {
	tx     *sql.Tx
	userID model.UserID
}

// A cleared chapter state is still a personal edit. Catalog, tracking,
// settings and backup residue alone never select a manga for sync.
const syncMangaIDs = `WITH personal(id) AS MATERIALIZED (
		SELECT manga_id FROM library_entry WHERE user_id = ?1
		UNION SELECT c.manga_id FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id WHERE s.user_id = ?1
) `

const syncChaptersQuery = syncMangaIDs + `SELECT c.id, c.manga_id, c.url, c.name, c.scanlator, c.number, c.source_order, c.fetched_at, coalesce(c.uploaded_at, 0),
	coalesce(s.read, 0), coalesce(s.bookmarked, 0), coalesce(s.last_page, 0), s.updated_at, s.last_read_at
	FROM personal p JOIN manga m ON m.id = p.id JOIN chapter c ON c.manga_id = p.id
	LEFT JOIN chapter_state s ON s.chapter_id = c.id AND s.user_id = ?1
	WHERE EXISTS (SELECT 1 FROM source_alias WHERE source_id = m.source_id AND chapter_url_rule = '')`

func (s SyncTx) syncRows(ctx context.Context, query string, scan func(*sql.Rows) error) error {
	rows, err := s.tx.QueryContext(ctx, query, s.userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Snapshot returns local category IDs in both Order and Categories, and
// counts personal manga without a canonical Mihon source.
func (s SyncTx) Snapshot(ctx context.Context) (*mihon.Backup, int, error) {
	b := new(mihon.Backup)
	err := s.syncRows(ctx, `SELECT id, name, flags FROM category WHERE user_id = ? ORDER BY sort, id`, func(rows *sql.Rows) error {
		var c mihon.Category
		if err := rows.Scan(&c.Order, &c.Name, &c.Flags); err != nil {
			return err
		}
		b.Categories = append(b.Categories, c)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	index := make(map[int64]int)
	seen := make(map[int64]bool)
	unmapped := 0
	err = s.syncRows(ctx, syncMangaIDs+`SELECT m.id,
		(SELECT min(mihon_id) FROM source_alias WHERE source_id = m.source_id AND chapter_url_rule = ''),
		src.name, m.url, m.title, m.artist, m.author, m.description, m.genres, m.status, m.thumbnail_url, m.initialized, l.added_at
		FROM personal p JOIN manga m ON m.id = p.id JOIN source src ON src.id = m.source_id
		LEFT JOIN library_entry l ON l.user_id = ?1 AND l.manga_id = m.id ORDER BY m.id`, func(rows *sql.Rows) error {
		var id int64
		var alias, added sql.NullInt64
		var name, genres string
		var m mihon.Manga
		if err := rows.Scan(&id, &alias, &name, &m.URL, &m.Title, &m.Artist, &m.Author, &m.Description, &genres, &m.Status, &m.ThumbnailURL, &m.Initialized, &added); err != nil {
			return err
		}
		if !alias.Valid {
			unmapped++
			return nil
		}
		if err := json.Unmarshal([]byte(genres), &m.Genres); err != nil {
			return err
		}
		m.Source, m.Favorite, m.DateAdded = alias.Int64, added.Valid, added.Int64
		if !seen[m.Source] {
			seen[m.Source] = true
			b.Sources = append(b.Sources, mihon.Source{SourceID: m.Source, Name: name})
		}
		index[id] = len(b.Manga)
		b.Manga = append(b.Manga, m)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(index) == 0 {
		return b, unmapped, nil
	}

	err = s.syncRows(ctx, exportCategoriesQuery, func(rows *sql.Rows) error {
		var mid, cid int64
		if err := rows.Scan(&mid, &cid); err != nil {
			return err
		}
		if i, ok := index[mid]; ok {
			m := &b.Manga[i]
			m.Categories = append(m.Categories, cid)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	readEvents, err := userReadEvents(ctx, s.tx, s.userID)
	if err != nil {
		return nil, 0, err
	}

	type syncChapterRow struct {
		id      model.ChapterID
		chapter mihon.Chapter
		last    sql.NullInt64
	}
	chaptersByManga := make([][]syncChapterRow, len(b.Manga))
	var (
		cid           model.ChapterID
		mid           int64
		updated, last sql.NullInt64
		c             mihon.Chapter
	)
	err = s.syncRows(ctx, syncChaptersQuery, func(rows *sql.Rows) error {
		c = mihon.Chapter{}
		var num float64
		if err := rows.Scan(&cid, &mid, &c.URL, &c.Name, &c.Scanlator, &num, &c.SourceOrder, &c.DateFetch, &c.DateUpload,
			&c.Read, &c.Bookmark, &c.LastPageRead, &updated, &last); err != nil {
			return err
		}
		if math.IsNaN(num) || math.IsInf(num, 0) || math.IsInf(float64(float32(num)), 0) {
			c.ChapterNumber = -1
		} else {
			c.ChapterNumber = float32(num)
		}
		i, ok := index[mid]
		if !ok {
			return nil
		}
		if updated.Valid {
			c.Unknown = mihon.SetSyncVersion(nil, "chapter", 0, updated.Int64/1000, "")
		}
		chaptersByManga[i] = append(chaptersByManga[i], syncChapterRow{id: cid, chapter: c, last: last})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	for i, chs := range chaptersByManga {
		if len(chs) == 0 {
			continue
		}
		slices.SortFunc(chs, func(a, b syncChapterRow) int {
			return cmp.Or(cmp.Compare(a.chapter.SourceOrder, b.chapter.SourceOrder), cmp.Compare(a.id, b.id))
		})
		m := &b.Manga[i]
		m.Chapters = make([]mihon.Chapter, 0, len(chs))
		for _, ch := range chs {
			m.Chapters = append(m.Chapters, ch.chapter)
			if ch.last.Valid {
				m.History = append(m.History, mihon.History{
					URL:          ch.chapter.URL,
					LastRead:     ch.last.Int64,
					ReadDuration: int64(readEvents[ch.id].durationMs),
				})
			}
		}
	}
	return b, unmapped, nil
}

// Apply replaces membership and the supplied chapter and history fields.
// Categories must already be resolved to IDs owned by this user.
func (s SyncTx) Apply(ctx context.Context, b *mihon.Backup) error {
	return s.applySync(ctx, b, nil)
}

func (s SyncTx) applySync(ctx context.Context, b *mihon.Backup, skipLibrary map[string]bool) error {
	names := make(map[int64]string)
	for _, src := range b.Sources {
		names[src.SourceID] = src.Name
	}
	st, err := prepareChapterImport(ctx, s.tx, false)
	if err != nil {
		return err
	}
	defer st.close()
	state, err := s.tx.PrepareContext(ctx, `INSERT INTO chapter_state(user_id, chapter_id, read, bookmarked, last_page, updated_at)
		VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, chapter_id) DO UPDATE SET
		read = excluded.read, bookmarked = excluded.bookmarked, last_page = excluded.last_page, updated_at = excluded.updated_at
		WHERE (read, bookmarked, last_page) IS NOT (excluded.read, excluded.bookmarked, excluded.last_page)`)
	if err != nil {
		return err
	}
	defer state.Close()
	stamp := now()
	for _, m := range b.Manga {
		if m.URL == "" {
			return fmt.Errorf("%w: manga URL is required", model.ErrInvalid)
		}
		src, err := resolveMihonSource(ctx, s.tx, m.Source, names[m.Source])
		if err != nil {
			return err
		}
		var rule string
		if err := s.tx.QueryRowContext(ctx, `SELECT chapter_url_rule FROM source_alias WHERE mihon_id = ?`, m.Source).Scan(&rule); err != nil {
			return err
		}
		genres, err := json.Marshal(nonNil(m.Genres))
		if err != nil {
			return err
		}
		var mid model.MangaID
		err = s.tx.QueryRowContext(ctx, `INSERT INTO manga
		(id, source_id, url, title, artist, author, description, genres, status, thumbnail_url, initialized, created_at)
		VALUES(`+nextMangaID+`, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (source_id, url) DO UPDATE SET title = iif(title = '', excluded.title, title) RETURNING id`,
			src, m.URL, m.Title, m.Artist, m.Author, m.Description, string(genres), m.Status, m.ThumbnailURL, m.Initialized, stamp).Scan(&mid)
		if err != nil {
			return err
		}
		if !skipLibrary[mangaKey(m)] {
			if err := s.syncMembership(ctx, mid, m, stamp); err != nil {
				return err
			}
		}
		ids := make(map[string]model.ChapterID, len(m.History))
		for _, c := range m.Chapters {
			if c.URL == "" {
				return fmt.Errorf("%w: chapter URL is required", model.ErrInvalid)
			}
			url := chapteralias.Canonical(rule, m.URL, c.URL)
			fetched := c.DateFetch
			if fetched <= 0 || fetched > maxMillis {
				fetched = stamp
			}
			var uploaded sql.NullInt64
			if c.DateUpload > 0 && c.DateUpload <= maxMillis {
				uploaded = sql.NullInt64{Int64: c.DateUpload, Valid: true}
			}
			var cid model.ChapterID
			err := st.chapter.QueryRowContext(ctx, mid, url, c.Name, c.Scanlator, finiteChapterNumber(c.ChapterNumber), c.SourceOrder,
				uploaded, fetched).Scan(&cid)
			if err != nil {
				return err
			}
			if len(m.History) > 0 {
				ids[url] = cid
			}
			if _, err := state.ExecContext(ctx, s.userID, cid, c.Read, c.Bookmark, max(0, c.LastPageRead), stamp); err != nil {
				return err
			}
		}
		for _, h := range m.History {
			h.URL = chapteralias.Canonical(rule, m.URL, h.URL)
			if h.URL == "" || h.LastRead <= 0 || h.LastRead > maxMillis {
				return fmt.Errorf("%w: invalid chapter history", model.ErrInvalid)
			}
			cid, ok := ids[h.URL]
			if !ok {
				// History can arrive before the chapter catalog.
				if err := st.chapter.QueryRowContext(ctx, mid, h.URL, "", "", -1, 0, nil, stamp).Scan(&cid); err != nil {
					return err
				}
			}
			if err := s.syncHistory(ctx, cid, h, stamp); err != nil {
				return err
			}
		}
	}
	return nil
}

func finiteChapterNumber(v float32) float64 {
	if f := mihon.Decimal(v); !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f
	}
	return -1
}

func (s SyncTx) syncMembership(ctx context.Context, mid model.MangaID, m mihon.Manga, stamp int64) error {
	if !m.Favorite {
		_, err := s.tx.ExecContext(ctx, `DELETE FROM library_entry WHERE user_id = ? AND manga_id = ?`, s.userID, mid)
		return err
	}
	addedAt := m.DateAdded
	if addedAt < 0 || addedAt > maxMillis {
		addedAt = stamp // keep unknown joins out of the chapter updates feed
	}
	// Collect outside-library shelves that category_external_to_internal will
	// promote when this manga enters library_entry so they survive the cleanup below.
	var promoted []int64
	rows, err := s.tx.QueryContext(ctx, `SELECT category_id FROM category_external_manga
		WHERE user_id = ?1 AND manga_id = ?2
		AND NOT EXISTS (SELECT 1 FROM library_entry WHERE user_id = ?1 AND manga_id = ?2)`, s.userID, mid)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int64
		if err := rows.Scan(&cid); err != nil {
			_ = rows.Close()
			return err
		}
		promoted = append(promoted, cid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO library_entry(user_id, manga_id, added_at) VALUES(?, ?, ?)
		ON CONFLICT (user_id, manga_id) DO UPDATE SET added_at = excluded.added_at`, s.userID, mid, addedAt); err != nil {
		return err
	}
	keepIDs := nonNil(m.Categories)
	if len(promoted) > 0 {
		keepIDs = make([]int64, 0, len(m.Categories)+len(promoted))
		keepIDs = append(keepIDs, m.Categories...)
		keepIDs = append(keepIDs, promoted...)
	}
	keep, err := json.Marshal(keepIDs)
	if err != nil {
		return err
	}
	// Keep the memberships that stay so their join times survive the round.
	if _, err := s.tx.ExecContext(ctx, `DELETE FROM category_manga WHERE user_id = ? AND manga_id = ?
		AND category_id NOT IN (SELECT value FROM json_each(?))`, s.userID, mid, string(keep)); err != nil {
		return err
	}
	for _, id := range m.Categories {
		if _, err := s.tx.ExecContext(ctx, `INSERT INTO category_manga(user_id, category_id, manga_id, added_at) VALUES(?, ?, ?, ?) ON CONFLICT DO NOTHING`, s.userID, id, mid, addedAt); err != nil {
			return err
		}
	}
	return nil
}

func (s SyncTx) syncHistory(ctx context.Context, cid model.ChapterID, h mihon.History, stamp int64) error {
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO chapter_state(user_id, chapter_id, last_read_at, updated_at)
		VALUES(?, ?, ?, ?) ON CONFLICT (user_id, chapter_id) DO UPDATE SET last_read_at = excluded.last_read_at,
		updated_at = excluded.updated_at WHERE last_read_at IS NOT excluded.last_read_at`, s.userID, cid, h.LastRead, stamp); err != nil {
		return err
	}
	_, err := s.tx.ExecContext(ctx, `INSERT INTO read_event(user_id, chapter_id, read_at, duration_ms, imported)
		VALUES(?, ?, ?, ?, 1) ON CONFLICT (user_id, chapter_id) WHERE imported = 1
		DO UPDATE SET read_at = excluded.read_at, duration_ms = max(read_event.duration_ms, excluded.duration_ms)`, s.userID, cid, h.LastRead, max(0, h.ReadDuration))
	return err
}

// Resolve import dialects before applying remote changes. A device
// may use a different source id and chapter spelling for the same row.
// Dirty chapters whose canonical server key is live in this response are spared
// from tombstone pruning so accept() inherits the canonical version floor
// without overwriting local DB or mixing versions across distinct server keys.
func (s SyncTx) canonicalSyncKeys(ctx context.Context, b *mihon.SyncBackup, dirty map[string]bool) error {
	type alias struct {
		id   int64
		rule string
	}
	aliases := map[int64]alias{}
	rows, err := s.tx.QueryContext(ctx, `SELECT a.mihon_id,min(c.mihon_id),a.chapter_url_rule
 FROM source_alias a JOIN source_alias c ON c.source_id=a.source_id AND c.chapter_url_rule=''
 GROUP BY a.mihon_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var from int64
		var a alias
		if err := rows.Scan(&from, &a.id, &a.rule); err != nil {
			return err
		}
		if a.id != from {
			aliases[from] = a
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hasChapterDeletion := false
	for _, d := range b.Deletions {
		if d.Kind == "chapter" {
			hasChapterDeletion = true
			break
		}
	}
	type canonChapterStamp struct {
		ver int64
		mod int64
	}
	rawSeen := map[string]bool{}
	canonIndex := map[string]int{}
	var canonChapters map[string]canonChapterStamp
	merged := make([]mihon.Manga, 0, len(b.Manga))
	mergedCanon := make([]bool, 0, len(b.Manga))
	var mergedChapters map[int]*aliasChapterGroup
	for i := range b.Manga {
		m := b.Manga[i]
		rawKey := mangaKey(m)
		if rawSeen[rawKey] || !validSyncKey(rawKey) || strings.Contains(m.URL, "\x1f") {
			return fmt.Errorf("ambiguous sync identity")
		}
		rawSeen[rawKey] = true

		a, aliased := aliases[m.Source]
		if aliased {
			m.Source = a.id
			m.Chapters = slices.Clone(m.Chapters)
			for j, c := range m.Chapters {
				m.Chapters[j].URL = chapteralias.Canonical(a.rule, m.URL, c.URL)
			}
			m.History = slices.Clone(m.History)
			for j, h := range m.History {
				m.History[j].URL = chapteralias.Canonical(a.rule, m.URL, h.URL)
			}
		}
		// Each kind has its own key space. Distinct wire paths within a single
		// manga entry may normalize to the same local chapter through an import alias.
		urls := make(map[string]bool, len(m.Chapters))
		for _, c := range m.Chapters {
			if urls[c.URL] {
				return fmt.Errorf("ambiguous sync chapter")
			}
			urls[c.URL] = true
		}
		clear(urls)
		for _, h := range m.History {
			if urls[h.URL] {
				return fmt.Errorf("ambiguous sync history")
			}
			urls[h.URL] = true
		}

		k := mangaKey(m)
		if !validSyncKey(k) {
			return fmt.Errorf("ambiguous sync identity")
		}
		if hasChapterDeletion && !aliased && len(m.Chapters) > 0 {
			if canonChapters == nil {
				canonChapters = make(map[string]canonChapterStamp, len(m.Chapters))
			}
			for _, c := range m.Chapters {
				cv, ct, _ := mihon.SyncVersion(c.Unknown, "chapter")
				canonChapters[childKey(k, c.URL)] = canonChapterStamp{ver: cv, mod: ct}
			}
		}
		if idx, ok := canonIndex[k]; ok {
			g := mergedChapters[idx]
			if g == nil {
				if mergedChapters == nil {
					mergedChapters = map[int]*aliasChapterGroup{}
				}
				g = &aliasChapterGroup{}
				g.add(merged[idx].Chapters, mergedCanon[idx])
				mergedChapters[idx] = g
			}
			g.add(m.Chapters, !aliased)
			mergedCanon[idx] = mergeAliasManga(&merged[idx], mergedCanon[idx], m, !aliased)
			continue
		}
		canonIndex[k] = len(merged)
		merged = append(merged, m)
		mergedCanon = append(mergedCanon, !aliased)
	}
	for idx, g := range mergedChapters {
		merged[idx].Chapters = g.merge()
	}
	b.Manga = merged

	liveFavorites := make(map[string]bool, len(b.Manga))
	for _, m := range b.Manga {
		if m.Favorite {
			liveFavorites[mangaKey(m)] = true
		}
	}

	type delKey struct {
		kind string
		key  string
	}
	delIdx := make(map[delKey]int, len(b.Deletions))
	deduped := make([]mihon.Deletion, 0, len(b.Deletions))
	for _, d := range b.Deletions {
		if d.Kind == "manga" || d.Kind == "chapter" || d.Kind == "history" {
			src, rest, _ := strings.Cut(d.Key, "|")
			id, err := strconv.ParseInt(src, 10, 64)
			if err != nil {
				return err
			}
			if a, ok := aliases[id]; ok {
				m, c, child := strings.Cut(rest, "\x1f")
				k := mangaKey(mihon.Manga{Source: a.id, URL: m})
				if child {
					k = childKey(k, chapteralias.Canonical(a.rule, m, c))
				}
				d.Key = k
			}
			if d.Kind == "manga" && liveFavorites[d.Key] {
				continue
			}
		}
		dk := delKey{kind: d.Kind, key: d.Key}
		if i, ok := delIdx[dk]; ok {
			if d.At > deduped[i].At {
				deduped[i].At = d.At
			}
			continue
		}
		delIdx[dk] = len(deduped)
		deduped = append(deduped, d)
	}
	b.Deletions = deduped

	var chapterDel, historyDel map[string]int64
	for _, d := range b.Deletions {
		switch d.Kind {
		case "chapter":
			if chapterDel == nil {
				chapterDel = map[string]int64{}
			}
			chapterDel[d.Key] = d.At
		case "history":
			if historyDel == nil {
				historyDel = map[string]int64{}
			}
			historyDel[d.Key] = d.At
		}
	}
	if len(chapterDel) > 0 || len(historyDel) > 0 {
		for i := range b.Manga {
			m := &b.Manga[i]
			mk := mangaKey(*m)
			if len(chapterDel) > 0 && len(m.Chapters) > 0 {
				kept := m.Chapters[:0]
				for _, c := range m.Chapters {
					ck := childKey(mk, c.URL)
					at, ok := chapterDel[ck]
					if ok {
						_, mod, _ := mihon.SyncVersion(c.Unknown, "chapter")
						if at >= mod {
							// Only spare a dirty chapter when the canonical server key
							// itself was present and live in this response; never inherit
							// a version floor or value from a stale alias key.
							cs, hasCanon := canonChapters[ck]
							if !dirty["c"+ck] || !hasCanon {
								continue
							}
							if cs.ver != 0 || cs.mod != 0 {
								c.Unknown = mihon.SetSyncVersion(nil, "chapter", cs.ver, cs.mod, "")
							}
						}
					}
					kept = append(kept, c)
				}
				clear(m.Chapters[len(kept):])
				m.Chapters = kept
			}
			if len(historyDel) > 0 && len(m.History) > 0 {
				// SyncYomi v1.9.1 history carries no wire Version (always 0) and resolves
				// purely by LastRead timestamp. For dirty history, remove() skips clearing
				// local state and preserves preflight r.sent, so the next delta always sends
				// the concurrent local LastRead; pruning stale entries avoids overwriting
				// r.sent with an alias value that could suppress convergence.
				m.History = slices.DeleteFunc(m.History, func(h mihon.History) bool {
					at, ok := historyDel[childKey(mk, h.URL)]
					return ok && at >= h.LastRead/1000
				})
			}
		}
	}
	return nil
}

func unionInt64(a, b []int64) []int64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make([]int64, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	slices.Sort(out)
	return slices.Compact(out)
}

func earliestValidDateAdded(a, b int64) int64 {
	aValid := a > 0 && a <= maxMillis
	bValid := b > 0 && b <= maxMillis
	switch {
	case aValid && bValid:
		return min(a, b)
	case aValid:
		return a
	case bValid:
		return b
	default:
		return a
	}
}

func fillMangaCatalogDefaults(dst *mihon.Manga, src mihon.Manga) {
	if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.Artist == "" {
		dst.Artist = src.Artist
	}
	if dst.Author == "" {
		dst.Author = src.Author
	}
	if dst.Description == "" {
		dst.Description = src.Description
	}
	if len(dst.Genres) == 0 && len(src.Genres) > 0 {
		dst.Genres = slices.Clone(src.Genres)
	}
	if dst.Status == 0 {
		dst.Status = src.Status
	}
	if dst.ThumbnailURL == "" {
		dst.ThumbnailURL = src.ThumbnailURL
	}
	if !dst.Initialized && src.Initialized {
		dst.Initialized = true
	}
}

type aliasChapterGroup struct {
	order   []string
	seen    map[string]bool
	canon   map[string]mihon.Chapter
	aliases map[string][]mihon.Chapter
}

func (g *aliasChapterGroup) add(chapters []mihon.Chapter, isCanon bool) {
	if len(chapters) == 0 {
		return
	}
	if g.seen == nil {
		g.seen = make(map[string]bool, len(chapters))
	}
	for _, c := range chapters {
		if !g.seen[c.URL] {
			g.seen[c.URL] = true
			g.order = append(g.order, c.URL)
		}
		if isCanon {
			if g.canon == nil {
				g.canon = make(map[string]mihon.Chapter, len(chapters))
			}
			g.canon[c.URL] = c
		} else {
			if g.aliases == nil {
				g.aliases = make(map[string][]mihon.Chapter, len(chapters))
			}
			g.aliases[c.URL] = append(g.aliases[c.URL], c)
		}
	}
}

func fillChapterCatalogDefaults(dst *mihon.Chapter, src mihon.Chapter) {
	if dst.Name == "" {
		dst.Name = src.Name
	}
	if dst.Scanlator == "" {
		dst.Scanlator = src.Scanlator
	}
	if dst.DateFetch == 0 {
		dst.DateFetch = src.DateFetch
	}
	if dst.DateUpload == 0 {
		dst.DateUpload = src.DateUpload
	}
}

func (g *aliasChapterGroup) merge() []mihon.Chapter {
	if len(g.order) == 0 {
		return nil
	}
	out := make([]mihon.Chapter, 0, len(g.order))
	for _, url := range g.order {
		aliases := g.aliases[url]
		if canon, ok := g.canon[url]; ok {
			merged := canon
			// Version is a per-key monotonic counter and is not comparable across
			// distinct mihon_id keys; judge each non-canonical alias independently
			// against the immutable original canonical chapter Modified timestamp so
			// arrival order cannot resurrect revoked canonical state or drop a newer alias.
			cv, canonMod, _ := mihon.SyncVersion(canon.Unknown, "chapter")
			ct := canonMod
			unioned := false
			for _, ac := range aliases {
				acv, act, _ := mihon.SyncVersion(ac.Unknown, "chapter")
				if act >= canonMod {
					unioned = true
					merged.Read = merged.Read || ac.Read
					merged.Bookmark = merged.Bookmark || ac.Bookmark
					merged.LastPageRead = max(merged.LastPageRead, ac.LastPageRead)
					cv = max(cv, acv)
					ct = max(ct, act)
				}
				fillChapterCatalogDefaults(&merged, ac)
			}
			if unioned && (cv != 0 || ct != 0) {
				merged.Unknown = mihon.SetSyncVersion(nil, "chapter", cv, ct, "")
			}
			out = append(out, merged)
			continue
		}
		merged := aliases[0]
		cv, ct, _ := mihon.SyncVersion(merged.Unknown, "chapter")
		for _, ac := range aliases[1:] {
			acv, act, _ := mihon.SyncVersion(ac.Unknown, "chapter")
			merged.Read = merged.Read || ac.Read
			merged.Bookmark = merged.Bookmark || ac.Bookmark
			merged.LastPageRead = max(merged.LastPageRead, ac.LastPageRead)
			cv = max(cv, acv)
			ct = max(ct, act)
			fillChapterCatalogDefaults(&merged, ac)
		}
		if len(aliases) > 1 && (cv != 0 || ct != 0) {
			merged.Unknown = mihon.SetSyncVersion(nil, "chapter", cv, ct, "")
		}
		out = append(out, merged)
	}
	return out
}

func mergeAliasManga(dst *mihon.Manga, dstCanon bool, src mihon.Manga, srcCanon bool) bool {
	// Always anchor catalog metadata on the canonical source copy so the
	// merged result does not depend on remote array arrival order.
	if srcCanon && !dstCanon {
		*dst, src = src, *dst
		dstCanon, srcCanon = srcCanon, dstCanon
	}

	dv, dt, _ := mihon.SyncVersion(dst.Unknown, "manga")
	sv, st, _ := mihon.SyncVersion(src.Unknown, "manga")
	mv, mt := max(dv, sv), max(dt, st)

	var outCanon bool
	switch {
	case dst.Favorite && src.Favorite:
		dst.Categories = unionInt64(dst.Categories, src.Categories)
		dst.DateAdded = earliestValidDateAdded(dst.DateAdded, src.DateAdded)
		fillMangaCatalogDefaults(dst, src)
		outCanon = dstCanon || srcCanon
	case dst.Favorite && !src.Favorite:
		// After anchoring on the canonical copy, src is non-canonical; never
		// let a non-canonical unfavorite override a surviving favorite.
		dst.Categories = unionInt64(dst.Categories, nil)
		fillMangaCatalogDefaults(dst, src)
		outCanon = dstCanon || srcCanon
	case !dst.Favorite && src.Favorite:
		// Version is a per-key monotonic counter and is not comparable across
		// distinct mihon_id keys; adopt a canonical unfavorite only when its
		// Modified timestamp is strictly newer than the alias favorite.
		if dstCanon && dt > st {
			dst.Categories = nil
			fillMangaCatalogDefaults(dst, src)
			outCanon = true
		} else {
			dst.Favorite = true
			dst.Categories = unionInt64(nil, src.Categories)
			dst.DateAdded = src.DateAdded
			fillMangaCatalogDefaults(dst, src)
			outCanon = dstCanon || srcCanon
		}
	default:
		dst.Categories = nil
		fillMangaCatalogDefaults(dst, src)
		outCanon = dstCanon || srcCanon
	}
	if mv != 0 || mt != 0 {
		dst.Unknown = mihon.SetSyncVersion(nil, "manga", mv, mt, "")
	}

	if len(src.History) > 0 {
		hIdx := make(map[string]int, len(dst.History))
		for i, h := range dst.History {
			hIdx[h.URL] = i
		}
		for _, sh := range src.History {
			i, ok := hIdx[sh.URL]
			if !ok {
				hIdx[sh.URL] = len(dst.History)
				dst.History = append(dst.History, sh)
				continue
			}
			dh := &dst.History[i]
			dh.LastRead = max(dh.LastRead, sh.LastRead)
			dh.ReadDuration = max(dh.ReadDuration, sh.ReadDuration)
		}
	}
	return outCanon
}
