package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func getSource(ctx context.Context, q querier, id model.SourceID) (model.Source, error) {
	var s model.Source
	err := q.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM source WHERE id = ?`, id).Scan(sourceDest(&s)...)
	if errors.Is(err, sql.ErrNoRows) {
		return s, model.ErrNotFound
	}
	return s, err
}

func (db *DB) readTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// MangaSummary is what a list of manga shows of each one for a user.
// Chapter counts and the latest chapter times leave out chapters the source
// no longer lists. EverRead and LastReadAt include all chapters, while the
// last read chapter is from the current list.
type MangaSummary struct {
	Manga           model.Manga
	InLibrary       bool
	ChapterCount    int
	UnreadCount     int
	DownloadedCount int
	EverRead        bool
	LastReadAt      time.Time // zero without a recorded reading time
	LastReadChapter *ChapterRef
	// FirstUnreadChapter is the unread chapter last in source order, nil
	// when every available chapter is read.
	FirstUnreadChapter *UnreadChapter
	LatestFetchedAt    time.Time // zero without chapters
	LatestUploadedAt   time.Time // zero unless the source dates a chapter
}

// ChapterRef names a chapter without its contents.
type ChapterRef struct {
	ID     model.ChapterID
	Name   string
	Number float64
}

// UnreadChapter is a chapter the user has not read, with the state that
// resuming it needs.
type UnreadChapter struct {
	ChapterRef
	PageCount  int
	Bookmarked bool
	LastPage   int
	LastReadAt time.Time // zero if never opened
}

// LibraryItem is a library entry with what a library view shows of it.
type LibraryItem struct {
	Local bool
	model.LibraryEntry
	MangaSummary
}

const unreadCount = `(SELECT count(*) FROM chapter c
	LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
	WHERE c.manga_id = m.id AND c.missing_since IS NULL AND coalesce(s.read, 0) = 0)`

// downloadedCount counts the finished downloads of manga m's available
// chapters. The CROSS JOIN keeps SQLite walking the manga's chapters; left to
// itself it walks every finished download of the server for every manga.
const downloadedCount = `(SELECT count(*) FROM chapter c CROSS JOIN download d ON d.chapter_id = c.id
	WHERE c.manga_id = m.id AND c.missing_since IS NULL AND d.state = 'done')`

// summaryNarrowThreshold is the maximum explicit-ID batch size for which
// LibraryItemsByIDs and MangaSummaries use the narrow chapter-driven query
// instead of scanning the user's chapter_state and completed downloads globally.
const summaryNarrowThreshold = 32

const summaryEverRead = `count(*) FILTER (WHERE s.read != 0 OR s.last_page > 0 OR s.last_read_at IS NOT NULL) > 0`

// summaryQuery builds a split-aggregate summary query for user ?1. If with is
// non-empty it provides leading CTE definitions (without the WITH keyword).
// targetSQL defines the materialized targets CTE and must select manga_id
// along with any extra columns referenced by cols or orderBy via alias t.
func summaryQuery(with, targetSQL, cols, orderBy string) string {
	cte := `WITH `
	if with != "" {
		cte += with + `, `
	}
	return cte + `targets AS MATERIALIZED (` + targetSQL + `),
		ch_agg AS (
			SELECT c.manga_id,
				count(*) AS chapter_count,
				max(c.fetched_at) AS latest_fetched_at,
				max(c.uploaded_at) AS latest_uploaded_at
			FROM chapter c
			WHERE c.missing_since IS NULL
				AND c.manga_id IN (SELECT manga_id FROM targets)
			GROUP BY c.manga_id
		),
		st_agg AS MATERIALIZED (
			SELECT c.manga_id,
				count(*) FILTER (WHERE c.missing_since IS NULL AND s.read != 0) AS read_count,
				` + summaryEverRead + ` AS ever_read,
				max(s.last_read_at) AS last_read_at,
				max(s.last_read_at) FILTER (WHERE c.missing_since IS NULL) AS lc_read_at
			FROM chapter_state s
			JOIN chapter c ON c.id = s.chapter_id
			WHERE s.user_id = ?1
			GROUP BY c.manga_id
		),
		dl_agg AS (
			SELECT c.manga_id,
				count(*) AS downloaded_count
			FROM download d
			JOIN chapter c ON c.id = d.chapter_id
			WHERE d.state = 'done' AND c.missing_since IS NULL
			GROUP BY c.manga_id
		),
		lc_pick AS (
			SELECT c.manga_id,
				max(c.id) AS lc_id
			FROM (SELECT DISTINCT lc_read_at FROM st_agg WHERE lc_read_at IS NOT NULL) tr
			JOIN chapter_state s ON s.user_id = ?1 AND s.last_read_at = tr.lc_read_at AND s.last_read_at IS NOT NULL
			JOIN chapter c ON c.id = s.chapter_id
			JOIN st_agg sa ON sa.manga_id = c.manga_id AND sa.lc_read_at = s.last_read_at
			WHERE c.missing_since IS NULL
			GROUP BY c.manga_id
		)
		SELECT ` + mangaColumns + `,
			EXISTS (SELECT 1 FROM library_entry le WHERE le.user_id = ?1 AND le.manga_id = m.id),
			coalesce(ca.chapter_count, 0),
			coalesce(ca.chapter_count, 0) - coalesce(sa.read_count, 0),
			coalesce(da.downloaded_count, 0),
			coalesce(sa.ever_read, 0),
			sa.last_read_at,
			lc.id, lc.name, lc.number,
			fu.id, fu.name, fu.number, coalesce(fu.page_count, 0), coalesce(fs.bookmarked, 0), coalesce(fs.last_page, 0), fs.last_read_at,
			ca.latest_fetched_at,
			ca.latest_uploaded_at` + cols + `
		FROM targets t
		JOIN manga m ON m.id = t.manga_id
		LEFT JOIN ch_agg ca ON ca.manga_id = m.id
		LEFT JOIN st_agg sa ON sa.manga_id = m.id
		LEFT JOIN dl_agg da ON da.manga_id = m.id
		LEFT JOIN lc_pick lp ON lp.manga_id = m.id
		LEFT JOIN chapter lc ON lc.id = lp.lc_id
		LEFT JOIN chapter fu ON fu.id = CASE WHEN coalesce(ca.chapter_count, 0) > coalesce(sa.read_count, 0) THEN (
			SELECT c3.id
			FROM chapter c3
			WHERE c3.manga_id = m.id
				AND c3.missing_since IS NULL
				AND NOT EXISTS (
					SELECT 1 FROM chapter_state s3
					WHERE s3.user_id = ?1 AND s3.chapter_id = c3.id AND s3.read != 0
				)
			ORDER BY c3.source_order DESC, c3.id DESC
			LIMIT 1
		) END
		LEFT JOIN chapter_state fs ON fs.user_id = ?1 AND fs.chapter_id = fu.id` + orderBy
}

// narrowSummaryQuery builds a chapter-driven summary query for small explicit
// target batches so they avoid scanning all of the user's chapter_state or
// completed downloads.
func narrowSummaryQuery(with, targetSQL, cols, orderBy string) string {
	cte := `WITH `
	if with != "" {
		cte += with + `, `
	}
	return cte + `targets AS MATERIALIZED (` + targetSQL + `),
		chapter_agg AS (
			SELECT m.id AS manga_id,
				count(c.id) FILTER (WHERE c.missing_since IS NULL) AS chapter_count,
				count(c.id) FILTER (WHERE c.missing_since IS NULL AND coalesce(s.read, 0) = 0) AS unread_count,
				count(d.chapter_id) FILTER (WHERE c.missing_since IS NULL) AS downloaded_count,
				` + summaryEverRead + ` AS ever_read,
				max(s.last_read_at) AS last_read_at,
				max(c.fetched_at) FILTER (WHERE c.missing_since IS NULL) AS latest_fetched_at,
				max(c.uploaded_at) FILTER (WHERE c.missing_since IS NULL) AS latest_uploaded_at,
				max(CASE WHEN c.id IS NOT NULL AND c.missing_since IS NULL AND s.last_read_at IS NOT NULL THEN
					CASE WHEN s.last_read_at >= 0
						THEN '1' || printf('%019d:%020d', s.last_read_at, c.id)
						ELSE '0' || printf('%019d:%020d', s.last_read_at + 9223372036854775807, c.id)
					END
				END) AS lc_key
			FROM manga m
			LEFT JOIN chapter c ON c.manga_id = m.id
			LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
			LEFT JOIN download d ON d.chapter_id = c.id AND d.state = 'done'
			WHERE m.id IN (SELECT manga_id FROM targets)
			GROUP BY m.id
		)
		SELECT ` + mangaColumns + `,
			EXISTS (SELECT 1 FROM library_entry le WHERE le.user_id = ?1 AND le.manga_id = m.id),
			coalesce(agg.chapter_count, 0),
			coalesce(agg.unread_count, 0),
			coalesce(agg.downloaded_count, 0),
			coalesce(agg.ever_read, 0),
			agg.last_read_at,
			lc.id, lc.name, lc.number,
			fu.id, fu.name, fu.number, coalesce(fu.page_count, 0), coalesce(fs.bookmarked, 0), coalesce(fs.last_page, 0), fs.last_read_at,
			agg.latest_fetched_at,
			agg.latest_uploaded_at` + cols + `
		FROM targets t
		JOIN manga m ON m.id = t.manga_id
		LEFT JOIN chapter_agg agg ON agg.manga_id = m.id
		LEFT JOIN chapter lc ON lc.id = CAST(substr(agg.lc_key, 22) AS INTEGER)
		LEFT JOIN chapter fu ON fu.id = CASE WHEN coalesce(agg.unread_count, 0) > 0 THEN (
			SELECT c3.id
			FROM chapter c3
			WHERE c3.manga_id = m.id
				AND c3.missing_since IS NULL
				AND NOT EXISTS (
					SELECT 1 FROM chapter_state s3
					WHERE s3.user_id = ?1 AND s3.chapter_id = c3.id AND s3.read != 0
				)
			ORDER BY c3.source_order DESC, c3.id DESC
			LIMIT 1
		) END
		LEFT JOIN chapter_state fs ON fs.user_id = ?1 AND fs.chapter_id = fu.id` + orderBy
}

var libraryItemsQuery = summaryQuery(``,
	`SELECT e.manga_id, e.added_at FROM library_entry e WHERE e.user_id = ?1`,
	`, t.added_at, m.source_id IN (SELECT id FROM source WHERE key=?2)`,
	` ORDER BY t.added_at DESC, t.manga_id`)

const (
	libraryItemsByIDsTargetSQL = `SELECT e.manga_id, e.added_at FROM json_each(?3) w JOIN library_entry e ON e.user_id = ?1 AND e.manga_id = w.value`
	libraryItemsByIDsCols      = `, t.added_at, m.source_id IN (SELECT id FROM source WHERE key=?2)`
	libraryItemsByIDsOrderBy   = ` ORDER BY t.added_at DESC, t.manga_id`

	mangaSummariesTargetSQL = `SELECT m.id AS manga_id, w.key AS pos FROM json_each(?2) w JOIN manga m ON m.id = w.value`
	mangaSummariesCols      = `, t.pos`
	mangaSummariesOrderBy   = ` ORDER BY t.pos`
)

var (
	libraryItemsByIDsQuery       = summaryQuery(``, libraryItemsByIDsTargetSQL, libraryItemsByIDsCols, libraryItemsByIDsOrderBy)
	libraryItemsByIDsNarrowQuery = narrowSummaryQuery(``, libraryItemsByIDsTargetSQL, libraryItemsByIDsCols, libraryItemsByIDsOrderBy)

	mangaSummariesQuery       = summaryQuery(``, mangaSummariesTargetSQL, mangaSummariesCols, mangaSummariesOrderBy)
	mangaSummariesNarrowQuery = narrowSummaryQuery(``, mangaSummariesTargetSQL, mangaSummariesCols, mangaSummariesOrderBy)
)

func scanSummary(row interface{ Scan(...any) error }, sum *MangaSummary, extra ...any) error {
	var lastRead, fetched, uploaded, lastID, firstID, firstReadAt sql.NullInt64
	var lastName, firstName sql.NullString
	var lastNumber, firstNumber sql.NullFloat64
	var first UnreadChapter
	dest := append([]any{&sum.InLibrary, &sum.ChapterCount, &sum.UnreadCount, &sum.DownloadedCount, &sum.EverRead, &lastRead,
		&lastID, &lastName, &lastNumber,
		&firstID, &firstName, &firstNumber, &first.PageCount, &first.Bookmarked, &first.LastPage, &firstReadAt,
		&fetched, &uploaded}, extra...)
	if err := scanManga(row, &sum.Manga, dest...); err != nil {
		return err
	}
	sum.LastReadAt, sum.LatestFetchedAt, sum.LatestUploadedAt = fromNullMillis(lastRead), fromNullMillis(fetched), fromNullMillis(uploaded)
	if lastID.Valid {
		sum.LastReadChapter = &ChapterRef{ID: model.ChapterID(lastID.Int64), Name: lastName.String, Number: lastNumber.Float64}
	}
	if firstID.Valid {
		first.ChapterRef = ChapterRef{ID: model.ChapterID(firstID.Int64), Name: firstName.String, Number: firstNumber.Float64}
		first.LastReadAt = fromNullMillis(firstReadAt)
		sum.FirstUnreadChapter = &first
	}
	return nil
}

func queryLibraryItems(ctx context.Context, tx *sql.Tx, itemQuery string, itemArgs []any, linkQuery string, linkArgs []any) ([]LibraryItem, error) {
	rows, err := tx.QueryContext(ctx, itemQuery, itemArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LibraryItem
	index := map[model.MangaID]int{}
	for rows.Next() {
		var it LibraryItem
		var added int64
		if err := scanSummary(rows, &it.MangaSummary, &added, &it.Local); err != nil {
			return nil, err
		}
		it.MangaID, it.AddedAt = it.Manga.ID, fromMillis(added)
		if _, exists := index[it.MangaID]; exists {
			continue
		}
		index[it.MangaID] = len(out)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	links, err := tx.QueryContext(ctx, linkQuery, linkArgs...)
	if err != nil {
		return nil, err
	}
	defer links.Close()
	for links.Next() {
		var mid model.MangaID
		var cid model.CategoryID
		if err := links.Scan(&mid, &cid); err != nil {
			return nil, err
		}
		if i, ok := index[mid]; ok {
			out[i].Categories = append(out[i].Categories, cid)
		}
	}
	return out, links.Err()
}

// LibraryItems lists the user's library, newest first.
func (db *DB) LibraryItems(ctx context.Context, uid model.UserID) ([]LibraryItem, error) {
	var out []LibraryItem
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var hasEntry bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM library_entry WHERE user_id = ?1)`, uid).Scan(&hasEntry); err != nil {
			return err
		}
		if !hasEntry {
			return nil
		}
		var err error
		out, err = queryLibraryItems(ctx, tx,
			libraryItemsQuery, []any{uid, model.LocalSourceKey},
			`SELECT cm.manga_id, cm.category_id
				FROM category_manga cm JOIN category c ON c.id = cm.category_id
				WHERE cm.user_id = ?1 ORDER BY c.sort, c.id`, []any{uid})
		return err
	})
	return out, err
}

// LibraryItemsByIDs lists the user's library entries matching ids, newest first.
func (db *DB) LibraryItemsByIDs(ctx context.Context, uid model.UserID, ids []model.MangaID) ([]LibraryItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	raw := string(list)
	q := libraryItemsByIDsQuery
	if len(ids) <= summaryNarrowThreshold {
		q = libraryItemsByIDsNarrowQuery
	}
	var out []LibraryItem
	err = db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = queryLibraryItems(ctx, tx,
			q, []any{uid, model.LocalSourceKey, raw},
			`SELECT cm.manga_id, cm.category_id
				FROM category_manga cm JOIN category c ON c.id = cm.category_id
				WHERE cm.user_id = ?1 AND cm.manga_id IN (SELECT value FROM json_each(?2))
				ORDER BY c.sort, c.id`, []any{uid, raw})
		return err
	})
	return out, err
}

// MangaSummaries summarizes the given manga for the user, in the order
// asked, skipping ids that name no manga.
func (db *DB) MangaSummaries(ctx context.Context, uid model.UserID, ids []model.MangaID) ([]MangaSummary, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	q := mangaSummariesQuery
	if len(ids) <= summaryNarrowThreshold {
		q = mangaSummariesNarrowQuery
	}
	rows, err := db.r.QueryContext(ctx, q, uid, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MangaSummary, 0, len(ids))
	seen := map[model.MangaID]bool{}
	for rows.Next() {
		var sum MangaSummary
		var pos int
		if err := scanSummary(rows, &sum, &pos); err != nil {
			return nil, err
		}
		if !seen[sum.Manga.ID] {
			seen[sum.Manga.ID] = true
			out = append(out, sum)
		}
	}
	return out, rows.Err()
}

// MangaView is one manga as a user sees it.
type MangaView struct {
	Manga      model.Manga
	Source     model.Source
	InLibrary  bool
	Categories []model.CategoryID
	Chapters   []model.Chapter // in source order
	States     map[model.ChapterID]model.ChapterState
	// ChapterMeta is the user's meta of each chapter that has any.
	ChapterMeta map[model.ChapterID]map[string]string
}

func (db *DB) MangaView(ctx context.Context, uid model.UserID, id model.MangaID) (MangaView, error) {
	var v MangaView
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		if v.Manga, err = getManga(ctx, tx, id); err != nil {
			return err
		}
		if v.Source, err = getSource(ctx, tx, v.Manga.SourceID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM library_entry WHERE user_id = ? AND manga_id = ?)`,
			uid, id).Scan(&v.InLibrary); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT cm.category_id
			FROM (`+allCategoryLinksSQL(` AND manga_id = ?2`)+`) cm
			JOIN category c ON c.user_id = ?1 AND c.id = cm.category_id
			ORDER BY c.sort, c.id`, uid, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c model.CategoryID
			if err := rows.Scan(&c); err != nil {
				return err
			}
			v.Categories = append(v.Categories, c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if v.Chapters, err = listChapters(ctx, tx, id, true); err != nil {
			return err
		}
		if v.States, err = chapterStates(ctx, tx, uid, id); err != nil {
			return err
		}
		meta, err := listMeta(ctx, tx, uid, MetaFilter{Scope: model.MetaChapter, Manga: &id})
		if err != nil {
			return err
		}
		v.ChapterMeta = map[model.ChapterID]map[string]string{}
		for k, val := range meta {
			c := model.ChapterID(k.TargetID)
			if v.ChapterMeta[c] == nil {
				v.ChapterMeta[c] = map[string]string{}
			}
			v.ChapterMeta[c][k.Key] = val
		}
		return nil
	})
	return v, err
}

// HistoryEntry is a read chapter, with the user's meta of it.
type HistoryEntry struct {
	Manga   model.Manga
	Chapter model.Chapter
	State   model.ChapterState
	Meta    map[string]string
}

// HistoryCursor marks where a history page ended; the zero value starts
// from the newest entry.
type HistoryCursor struct {
	ReadAt  time.Time
	Chapter model.ChapterID
}

// HistoryQuery asks for one page of history.
type HistoryQuery struct {
	After HistoryCursor
	Limit int
	Work  model.WorkID
	// PerChapter lists every read chapter; otherwise only the last read
	// chapter of each manga.
	PerChapter    bool
	ExcludeSource model.SourceID
}

// History lists, newest first, what the user has read, whether or not it
// is in the library. next is zero after the last page.
func (db *DB) History(ctx context.Context, uid model.UserID, hq HistoryQuery) (entries []HistoryEntry, next HistoryCursor, err error) {
	if hq.Limit <= 0 {
		return nil, next, fmt.Errorf("%w: limit must be positive", model.ErrInvalid)
	}
	if hq.Work == 0 {
		if hq.PerChapter {
			return history(ctx, db.r, uid, hq)
		}
		err = db.readTx(ctx, func(tx *sql.Tx) error {
			var err error
			entries, next, err = historyByManga(ctx, tx, uid, hq.Limit, hq.ExcludeSource, hq.After)
			return err
		})
		return entries, next, err
	}
	err = db.readTx(ctx, func(tx *sql.Tx) error {
		if err := requireOwnedWork(ctx, tx, uid, hq.Work); err != nil {
			return err
		}
		var err error
		entries, next, err = history(ctx, tx, uid, hq)
		return err
	})
	return entries, next, err
}

// historyByManga lists one page of the user's reading history with one entry
// per manga (work == 0, !perChapter). Phase 1 walks chapter_state_history
// as a covering index to collect at most limit+1 winning chapter IDs after
// deduplicating by manga in Go; Phase 2 hydrates only those <= limit winning
// chapters by primary key within the same read transaction.
func historyByManga(ctx context.Context, db querier, uid model.UserID, limit int, excludeSource model.SourceID, after HistoryCursor) (entries []HistoryEntry, next HistoryCursor, err error) {
	q, args := historyIDsQuery(uid, excludeSource, after)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, next, err
	}
	defer rows.Close()

	var ids []model.ChapterID
	listed := make(map[model.MangaID]struct{})
	var cid model.ChapterID
	var mid model.MangaID
	for len(ids) <= limit && rows.Next() {
		if err := rows.Scan(&cid, &mid); err != nil {
			return nil, next, err
		}
		if _, ok := listed[mid]; ok {
			continue
		}
		listed[mid] = struct{}{}
		ids = append(ids, cid)
	}
	if err := rows.Err(); err != nil {
		return nil, next, err
	}
	if err := rows.Close(); err != nil {
		return nil, next, err
	}
	if len(ids) == 0 {
		return nil, next, nil
	}
	hasMore := len(ids) > limit
	if hasMore {
		ids = ids[:limit]
	}

	entries, err = hydrateHistoryEntries(ctx, db, uid, ids)
	if err != nil {
		return nil, next, err
	}
	if hasMore && len(entries) > 0 {
		last := entries[len(entries)-1]
		next = HistoryCursor{ReadAt: last.State.LastReadAt, Chapter: last.Chapter.ID}
	}
	meta, err := chapterMeta(ctx, db, uid, ids)
	if err != nil {
		return nil, next, err
	}
	for i := range entries {
		entries[i].Meta = meta[entries[i].Chapter.ID]
	}
	return entries, next, nil
}

// historyIDsQuery selects (chapter_id, manga_id) in history order using the
// chapter_state_history covering index without reading manga or download
// columns unless excludeSource requires filtering on manga.source_id.
func historyIDsQuery(uid model.UserID, excludeSource model.SourceID, after HistoryCursor) (string, []any) {
	q := `SELECT h.chapter_id, c.manga_id
		FROM chapter_state h JOIN chapter c ON c.id = h.chapter_id`
	if excludeSource != 0 {
		q += ` JOIN manga m ON m.id = c.manga_id`
	}
	whereOrder, args := historyFilterOrder([]any{uid}, ``, excludeSource, after, true)
	return q + whereOrder, args
}

// historyFilterOrder builds the shared WHERE predicates and ORDER BY clause
// used by both historyIDsQuery and historyQuery. args must start with uid (?1).
func historyFilterOrder(args []any, scope string, excludeSource model.SourceID, after HistoryCursor, excludeEarlierManga bool) (string, []any) {
	q := ` WHERE h.user_id = ?1 AND h.last_read_at IS NOT NULL` + scope
	if excludeSource != 0 {
		args = append(args, excludeSource)
		q += fmt.Sprintf(` AND m.source_id <> ?%d`, len(args))
	}
	if !after.ReadAt.IsZero() {
		args = append(args, after.ReadAt.UnixMilli(), after.Chapter)
		at, ch := len(args)-1, len(args)
		q += fmt.Sprintf(` AND (h.last_read_at, h.chapter_id) < (?%d, ?%d)`, at, ch)
		if excludeEarlierManga {
			q += fmt.Sprintf(` AND c.manga_id NOT IN (SELECT lc.manga_id FROM chapter_state ls JOIN chapter lc ON lc.id = ls.chapter_id
				WHERE ls.user_id = ?1 AND ls.last_read_at IS NOT NULL AND (ls.last_read_at, ls.chapter_id) >= (?%d, ?%d))`, at, ch)
		}
	}
	q += ` ORDER BY h.last_read_at DESC, h.chapter_id DESC`
	return q, args
}

const historyHydrateQuery = `SELECT ` + mangaColumns + `, ` + chapterColumns + `, h.read, h.bookmarked, h.last_page, h.last_read_at, h.updated_at
	FROM json_each(?1) j
	CROSS JOIN chapter c ON c.id = CAST(j.value AS INTEGER)
	JOIN manga m ON m.id = c.manga_id
	JOIN chapter_state h ON h.user_id = ?2 AND h.chapter_id = c.id
	ORDER BY j.key`

func hydrateHistoryEntries(ctx context.Context, db querier, uid model.UserID, ids []model.ChapterID) ([]HistoryEntry, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, historyHydrateQuery, string(list), uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]HistoryEntry, 0, len(ids))
	scan := newHistoryScanner(rows)
	for rows.Next() {
		e, err := scan()
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, rows.Close()
}

func newHistoryScanner(rows *sql.Rows) func() (HistoryEntry, error) {
	var e HistoryEntry
	var readAt, updated int64
	ms, cs := mangaScan{m: &e.Manga}, chapterScan{c: &e.Chapter}
	dest := slices.Concat(ms.dest(), cs.dest(), []any{&e.State.Read, &e.State.Bookmarked, &e.State.LastPage, &readAt, &updated})
	return func() (HistoryEntry, error) {
		// Reuse the scan destinations, but never decode into a previous row's genres slice.
		e = HistoryEntry{}
		if err := rows.Scan(dest...); err != nil {
			return e, err
		}
		if err := ms.finish(); err != nil {
			return e, err
		}
		cs.finish()
		e.State.ChapterID, e.State.LastReadAt, e.State.UpdatedAt = e.Chapter.ID, fromMillis(readAt), fromMillis(updated)
		return e, nil
	}
}

// history lists one page of the user's reading history. Listing one entry
// per manga, it keeps the first chapter it meets of each manga, which is the
// manga's last read one; on a later page the query leaves out the manga that
// have a chapter read at or after the cursor, since an earlier page listed
// them. Picking the last read chapter of every manga before sorting took half
// a second for each page of a library of a few thousand manga.
func history(ctx context.Context, db querier, uid model.UserID, hq HistoryQuery) (entries []HistoryEntry, next HistoryCursor, err error) {
	q, args := historyQuery(uid, hq)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, next, err
	}
	defer rows.Close()
	listed := map[model.MangaID]bool{}
	scan := newHistoryScanner(rows)
	for len(entries) <= hq.Limit && rows.Next() {
		e, err := scan()
		if err != nil {
			return nil, next, err
		}
		if !hq.PerChapter {
			if listed[e.Manga.ID] {
				continue
			}
			listed[e.Manga.ID] = true
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, next, err
	}
	if err := rows.Close(); err != nil {
		return nil, next, err
	}
	if len(entries) > hq.Limit {
		entries = entries[:hq.Limit]
		last := entries[hq.Limit-1]
		next = HistoryCursor{ReadAt: last.State.LastReadAt, Chapter: last.Chapter.ID}
	}
	ids := make([]model.ChapterID, len(entries))
	for i, e := range entries {
		ids[i] = e.Chapter.ID
	}
	meta, err := chapterMeta(ctx, db, uid, ids)
	if err != nil {
		return nil, next, err
	}
	for i := range entries {
		entries[i].Meta = meta[entries[i].Chapter.ID]
	}
	return entries, next, nil
}

// historyQuery selects the history after hq.After newest first. Without a
// work it reads the user's whole history by index and leaves the page limit
// to history when listing one entry per manga. A work's history is small, so
// its query picks each manga's last read chapter before sorting; walking the
// whole history for a few manga took a quarter of a second.
func historyQuery(uid model.UserID, hq HistoryQuery) (string, []any) {
	scope, args := workChapterScope(hq.Work, []any{uid})
	from, byWork := `chapter_state h`, !hq.PerChapter && hq.Work != 0
	if byWork {
		from = `(SELECT s.*, row_number() OVER (PARTITION BY c.manga_id ORDER BY s.last_read_at DESC, s.chapter_id DESC) AS rn
			FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
			WHERE s.user_id = ?1 AND s.last_read_at IS NOT NULL` + scope + `) h`
		scope = ` AND h.rn = 1`
	}
	q := `SELECT ` + mangaColumns + `, ` + chapterColumns + `, h.read, h.bookmarked, h.last_page, h.last_read_at, h.updated_at
		FROM ` + from + ` JOIN chapter c ON c.id = h.chapter_id JOIN manga m ON m.id = c.manga_id`
	whereOrder, args := historyFilterOrder(args, scope, hq.ExcludeSource, hq.After, !hq.PerChapter && !byWork)
	q += whereOrder
	if hq.PerChapter || byWork {
		q += fmt.Sprintf(` LIMIT %d`, hq.Limit+1)
	}
	return q, args
}

// chapterMeta returns the user's meta of each of the chapters that has any.
func chapterMeta(ctx context.Context, db querier, uid model.UserID, ids []model.ChapterID) (map[model.ChapterID]map[string]string, error) {
	out := map[model.ChapterID]map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT target_id, key, value FROM user_meta
		WHERE user_id = ? AND scope = ? AND target_id IN (SELECT value FROM json_each(?))`, uid, model.MetaChapter, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c model.ChapterID
		var k, v string
		if err := rows.Scan(&c, &k, &v); err != nil {
			return nil, err
		}
		if out[c] == nil {
			out[c] = map[string]string{}
		}
		out[c][k] = v
	}
	return out, rows.Err()
}

// HistoryClear names what history to clear: chapters, every chapter of
// manga, or with All everything the user read.
type HistoryClear struct {
	Chapters []model.ChapterID
	Manga    []model.MangaID
	All      bool
}

// ClearHistory forgets when the user read the chapters, which takes them
// out of history and of the reading time and day counts of stats. Whether they are read,
// the page reached and bookmarks stay. It returns how many chapters left
// history.
func (db *DB) ClearHistory(ctx context.Context, uid model.UserID, c HistoryClear) (int, error) {
	n, _, err := db.ClearHistoryWithActivity(ctx, uid, c)
	return n, err
}

// ClearHistoryWithActivity also reports whether visible history or reading
// statistics changed, including sessions that had no visible history entry.
func (db *DB) ClearHistoryWithActivity(ctx context.Context, uid model.UserID, c HistoryClear) (int, bool, error) {
	var chapters, orphans string
	args := []any{sql.Named("user", uid)}
	switch {
	case c.All:
	case c.Chapters != nil:
		list, err := json.Marshal(c.Chapters)
		if err != nil {
			return 0, false, err
		}
		chapters = ` AND chapter_id IN (SELECT value FROM json_each(:ids))`
		orphans = ` AND (manga_id, url) IN (SELECT manga_id, url FROM chapter WHERE id IN (SELECT value FROM json_each(:ids)))`
		args = append(args, sql.Named("ids", string(list)))
	case c.Manga != nil:
		list, err := json.Marshal(c.Manga)
		if err != nil {
			return 0, false, err
		}
		chapters = ` AND chapter_id IN (SELECT id FROM chapter WHERE manga_id IN (SELECT value FROM json_each(:ids)))`
		orphans = ` AND manga_id IN (SELECT value FROM json_each(:ids))`
		args = append(args, sql.Named("ids", string(list)))
	default:
		return 0, false, nil
	}
	var n, activity int64
	err := db.tx(ctx, func(tx *sql.Tx) error {
		updateArgs := append(args, sql.Named("updated", now()))
		res, err := tx.ExecContext(ctx, `UPDATE chapter_state SET last_read_at = NULL, history_residue = NULL, updated_at = :updated
			WHERE user_id = :user AND last_read_at IS NOT NULL`+chapters, updateArgs...)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		// Unknown-only entries can exist without a recorded read time. They
		// are cleared too, but were never counted in visible history.
		if _, err := tx.ExecContext(ctx, `UPDATE chapter_state SET history_residue = NULL, updated_at = :updated
			WHERE user_id = :user AND last_read_at IS NULL AND history_residue IS NOT NULL`+chapters, updateArgs...); err != nil {
			return err
		}
		events, err := tx.ExecContext(ctx, `DELETE FROM read_event WHERE user_id = :user`+chapters, args...)
		if err != nil {
			return err
		}
		if activity, err = events.RowsAffected(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM mihon_orphan_history WHERE user_id = :user`+orphans, args...)
		return err
	})
	return int(n), n > 0 || activity > 0, err
}

const (
	chaptersOfSingleQuery = `SELECT ` + chapterColumns + ` FROM chapter c
		WHERE c.manga_id = ? AND c.missing_since IS NULL
		ORDER BY c.source_order, c.id`

	chaptersOfSingleExcludingSourceQuery = `SELECT ` + chapterColumns + ` FROM manga m
		JOIN chapter c ON c.manga_id = m.id AND c.missing_since IS NULL
		WHERE m.id = ? AND m.source_id != ?
		ORDER BY c.source_order, c.id`

	chaptersOfSingleStatesQuery = `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page, s.last_read_at, s.updated_at
		FROM chapter c
		CROSS JOIN chapter_state s ON s.user_id = ? AND s.chapter_id = c.id
		WHERE c.manga_id = ? AND c.missing_since IS NULL`

	chaptersOfBatchQuery = `SELECT ` + chapterColumns + ` FROM json_each(?) w
		JOIN chapter c ON c.manga_id = w.value AND c.missing_since IS NULL
		ORDER BY w.key, c.source_order, c.id`

	chaptersOfBatchExcludingSourceQuery = `SELECT ` + chapterColumns + ` FROM json_each(?) w
		JOIN manga m ON m.id = w.value AND m.source_id != ?
		JOIN chapter c ON c.manga_id = m.id AND c.missing_since IS NULL
		ORDER BY w.key, c.source_order, c.id`

	chaptersOfBatchStatesQuery = `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page, s.last_read_at, s.updated_at
		FROM json_each(?) w
		CROSS JOIN chapter c ON c.manga_id = w.value AND c.missing_since IS NULL
		CROSS JOIN chapter_state s ON s.user_id = ? AND s.chapter_id = c.id`

	chaptersOfBatchStatesExcludingSourceQuery = `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page, s.last_read_at, s.updated_at
		FROM json_each(?) w
		CROSS JOIN manga m ON m.id = w.value AND m.source_id != ?
		CROSS JOIN chapter c ON c.manga_id = m.id AND c.missing_since IS NULL
		CROSS JOIN chapter_state s ON s.user_id = ? AND s.chapter_id = c.id`
)

// ChaptersOf lists the available chapters of each manga with the user's state on
// them, manga in the order given, each manga's chapters in source order.
// Unknown manga are left out.
func (db *DB) ChaptersOf(ctx context.Context, uid model.UserID, manga []model.MangaID) ([]model.Chapter, map[model.ChapterID]model.ChapterState, error) {
	return db.ChaptersOfExcludingSource(ctx, uid, manga, 0)
}

// ChaptersOfExcludingSource behaves like ChaptersOf while silently skipping any
// manga belonging to excludeSource when excludeSource is non-zero.
func (db *DB) ChaptersOfExcludingSource(ctx context.Context, uid model.UserID, manga []model.MangaID, excludeSource model.SourceID) ([]model.Chapter, map[model.ChapterID]model.ChapterState, error) {
	if len(manga) == 0 {
		return []model.Chapter{}, map[model.ChapterID]model.ChapterState{}, nil
	}
	unique := dedupMangaIDs(manga)
	var (
		chs    []model.Chapter
		states map[model.ChapterID]model.ChapterState
	)
	if len(unique) == 1 {
		id := unique[0]
		err := db.readTx(ctx, func(tx *sql.Tx) error {
			var (
				rows *sql.Rows
				err  error
			)
			if excludeSource != 0 {
				rows, err = tx.QueryContext(ctx, chaptersOfSingleExcludingSourceQuery, id, excludeSource)
			} else {
				rows, err = tx.QueryContext(ctx, chaptersOfSingleQuery, id)
			}
			if err != nil {
				return err
			}
			chs, err = scanChapters(rows)
			rows.Close()
			if err != nil {
				return err
			}
			if len(chs) == 0 {
				states = map[model.ChapterID]model.ChapterState{}
				return nil
			}
			stRows, err := tx.QueryContext(ctx, chaptersOfSingleStatesQuery, uid, id)
			if err != nil {
				return err
			}
			states, err = scanChapterStates(stRows)
			stRows.Close()
			return err
		})
		return chs, states, err
	}

	raw, err := json.Marshal(unique)
	if err != nil {
		return nil, nil, err
	}
	list := string(raw)
	err = db.readTx(ctx, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			err  error
		)
		if excludeSource != 0 {
			rows, err = tx.QueryContext(ctx, chaptersOfBatchExcludingSourceQuery, list, excludeSource)
		} else {
			rows, err = tx.QueryContext(ctx, chaptersOfBatchQuery, list)
		}
		if err != nil {
			return err
		}
		chs, err = scanChapters(rows)
		rows.Close()
		if err != nil {
			return err
		}
		if len(chs) == 0 {
			states = map[model.ChapterID]model.ChapterState{}
			return nil
		}
		var stRows *sql.Rows
		if excludeSource != 0 {
			stRows, err = tx.QueryContext(ctx, chaptersOfBatchStatesExcludingSourceQuery, list, excludeSource, uid)
		} else {
			stRows, err = tx.QueryContext(ctx, chaptersOfBatchStatesQuery, list, uid)
		}
		if err != nil {
			return err
		}
		states, err = scanChapterStates(stRows)
		stRows.Close()
		return err
	})
	return chs, states, err
}

func dedupMangaIDs(manga []model.MangaID) []model.MangaID {
	if len(manga) <= 1 {
		return manga
	}
	seen := make(map[model.MangaID]struct{}, len(manga))
	out := make([]model.MangaID, 0, len(manga))
	for _, id := range manga {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func scanChapters(rows *sql.Rows) ([]model.Chapter, error) {
	out := []model.Chapter{}
	for rows.Next() {
		// Scanning into the slice keeps each row from escaping on its own.
		out = append(out, model.Chapter{})
		if err := scanChapter(rows, &out[len(out)-1]); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

func scanChapterStates(rows *sql.Rows) (map[model.ChapterID]model.ChapterState, error) {
	out := map[model.ChapterID]model.ChapterState{}
	for rows.Next() {
		var s model.ChapterState
		var readAt sql.NullInt64
		var updated int64
		if err := rows.Scan(&s.ChapterID, &s.Read, &s.Bookmarked, &s.LastPage, &readAt, &updated); err != nil {
			return nil, err
		}
		s.LastReadAt, s.UpdatedAt = fromNullMillis(readAt), fromMillis(updated)
		out[s.ChapterID] = s
	}
	return out, rows.Err()
}
