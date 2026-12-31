package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/workch"
)

type shelfFacts struct {
	Work                                        model.WorkID
	Primary                                     model.MangaID
	Members                                     []model.MangaID
	Categories                                  []model.CategoryID
	Sources                                     []model.SourceID
	Authors, Genres, Tags                       []string
	NSFWMark                                    string
	NSFW, Favorite, Later, Started              bool
	LastRead, Updated                           time.Time
	Unread, DownloadedUnread, Downloaded, Total int
	DownloadedUnreadUncertain                   bool // A withdrawn read may cover a downloaded live version.
	Complete                                    bool // The live chapters form one unambiguous sequence.
	HasDownload, HasWithdrawnDownload           bool
	HasWithdrawnRead                            bool
	unverifiedVersions                          map[int]bool // Server chapter IDs not yet covered by a device copy.
	// Overrides maps a shelf ID to the card's include or exclude.
	Overrides map[int64]string
}

// Expand each library work once, even if several members are in the library.
// Joining the members of one work at a time made SQLite read all of the
// user's works for each of them.
const shelfMemberRows = `
		SELECT wm.work_id, wm.manga_id AS mid, wm.is_primary AS preferred
		FROM work_member wm WHERE wm.user_id = ?1 AND wm.work_id IN (
			SELECT o.work_id FROM library_entry e JOIN work_member o ON o.user_id = e.user_id AND o.manga_id = e.manga_id
			WHERE e.user_id = ?1)
		UNION ALL
		SELECT 0, e.manga_id, 1 FROM library_entry e
		WHERE e.user_id = ?1 AND NOT EXISTS (SELECT 1 FROM work_member wm WHERE wm.user_id = ?1 AND wm.manga_id = e.manga_id)
`

const shelfMembers = `WITH members AS (` + shelfMemberRows + `) `

// LibraryWorks only exposes cards with a visible primary. A hidden alternate
// must not contribute chapters, metadata or overrides to those cards.
const visibleShelfMembers = `WITH visible AS (
		SELECT b.* FROM (` + shelfMemberRows + `) b
		JOIN manga m ON m.id = b.mid WHERE m.source_id <> ?2
	), members AS (
		SELECT * FROM visible WHERE work_id = 0 OR work_id IN (
			SELECT work_id FROM visible WHERE preferred = 1)
	) `

// ShelfScope belongs to one foreground request and is never part of a saved rule.
type ShelfScope struct {
	DeviceChapterIDs []model.ChapterID
	DownloadsMissing bool
	ExcludeSource    model.SourceID
	// CheckFile can only inspect a server file. It must not call back into the DB.
	CheckFile func(string, int64) bool
}

type shelfQuery struct {
	members          string
	args             []any
	download         *DownloadWork
	chapterMode      shelfChapterMode
	deviceChapterIDs []model.ChapterID
	downloadsMissing bool
	checkFile        func(string, int64) bool
}

func loadShelfFacts(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]shelfFacts, error) {
	return loadShelfFactsForShelves(ctx, tx, uid, shelfChaptersCounts)
}

func loadShelfFactsForShelves(ctx context.Context, tx *sql.Tx, uid model.UserID, mode shelfChapterMode) ([]shelfFacts, error) {
	return ShelfScope{}.loadFacts(ctx, tx, uid, mode)
}

func (scope ShelfScope) loadFacts(ctx context.Context, tx *sql.Tx, uid model.UserID, mode shelfChapterMode) ([]shelfFacts, error) {
	q := shelfQuery{members: shelfMembers, args: []any{uid}, chapterMode: mode, deviceChapterIDs: scope.DeviceChapterIDs,
		downloadsMissing: scope.DownloadsMissing, checkFile: scope.CheckFile}
	if scope.ExcludeSource != 0 {
		q.members = visibleShelfMembers
		q.args = append(q.args, scope.ExcludeSource)
	}
	return q.load(ctx, tx, uid)
}

func (q shelfQuery) load(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]shelfFacts, error) {
	rows, err := tx.QueryContext(ctx, q.members+`
		SELECT b.work_id, b.mid, b.preferred, m.source_id, m.title, m.author, m.genres, s.content_rating = 'adult'
		FROM members b JOIN manga m ON m.id = b.mid JOIN source s ON s.id = m.source_id
		ORDER BY b.work_id, b.mid`, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	adult := map[model.SourceID]bool{}
	var facts []shelfFacts
	byMember := map[model.MangaID]int{}
	needTitles := q.download != nil || q.chapterMode >= shelfChaptersStarted
	var titles map[model.MangaID]string
	if needTitles {
		titles = map[model.MangaID]string{}
	}
	for rows.Next() {
		var wid model.WorkID
		var mid model.MangaID
		var preferred, isAdult bool
		var source model.SourceID
		var title, author, raw string
		if err := rows.Scan(&wid, &mid, &preferred, &source, &title, &author, &raw, &isAdult); err != nil {
			return nil, err
		}
		adult[source] = isAdult
		if wid == 0 || len(facts) == 0 || facts[len(facts)-1].Work != wid {
			facts = append(facts, shelfFacts{Work: wid})
		}
		i := len(facts) - 1
		f := &facts[i]
		byMember[mid] = i
		if needTitles {
			titles[mid] = title
		}
		if preferred {
			f.Primary = mid
		}
		f.Members = append(f.Members, mid)
		if !slices.Contains(f.Sources, source) {
			f.Sources = append(f.Sources, source)
		}
		if author != "" && !slices.Contains(f.Authors, author) {
			f.Authors = append(f.Authors, author)
		}
		var genres []string
		if err := json.Unmarshal([]byte(raw), &genres); err != nil {
			return nil, err
		}
		for _, g := range genres {
			if !slices.Contains(f.Genres, g) {
				f.Genres = append(f.Genres, g)
			}
		}
	}
	if err := rows.Err(); err != nil || len(facts) == 0 {
		return nil, err
	}

	links, err := tx.QueryContext(ctx, q.members+allCategoryLinksSQL(` AND manga_id IN (SELECT mid FROM members)`)+` ORDER BY category_id`, q.args...)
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
		if i, ok := byMember[mid]; ok {
			f := &facts[i]
			if n := len(f.Categories); n == 0 || f.Categories[n-1] != cid {
				f.Categories = append(f.Categories, cid)
			}
		}
	}
	if err := links.Err(); err != nil {
		return nil, err
	}
	var meta map[string]string
	if q.download != nil {
		meta, err = downloadMarks(ctx, tx, uid, facts[0])
	} else {
		meta, err = globalMarks(ctx, tx, uid)
	}
	if err != nil {
		return nil, err
	}
	if err := applyShelfMarks(facts, byMember, meta, adult); err != nil {
		return nil, err
	}
	if err := q.loadShelfOverrides(ctx, tx, uid, facts, byMember); err != nil {
		return nil, err
	}
	if q.download != nil {
		if err := q.loadShelfChapters(ctx, tx, facts, byMember, titles); err != nil {
			return nil, err
		}
		return facts, nil
	}
	switch q.chapterMode {
	case shelfChaptersNone:
	case shelfChaptersActivity:
		if _, err := loadShelfReadStates(ctx, tx, uid, facts, byMember, false); err != nil {
			return nil, err
		}
		if _, err := q.loadShelfChapterActivity(ctx, tx, facts, byMember, false); err != nil {
			return nil, err
		}
	case shelfChaptersStarted:
		if _, err := loadShelfReadStates(ctx, tx, uid, facts, byMember, false); err != nil {
			return nil, err
		}
		liveMembers, err := q.loadShelfChapterActivity(ctx, tx, facts, byMember, true)
		if err != nil {
			return nil, err
		}
		if err := loadShelfStartedComplete(ctx, tx, facts, liveMembers, titles); err != nil {
			return nil, err
		}
	default:
		versions, err := loadShelfReadStates(ctx, tx, uid, facts, byMember, true)
		if err != nil {
			return nil, err
		}
		if err := q.loadShelfDoneDownloads(ctx, tx, facts, byMember, versions); err != nil {
			return nil, err
		}
		if err := q.loadShelfChapterCounts(ctx, tx, facts, byMember, titles, versions); err != nil {
			return nil, err
		}
	}
	return facts, nil
}

func applyShelfMarks(facts []shelfFacts, byMember map[model.MangaID]int, meta map[string]string, adult map[model.SourceID]bool) error {
	// Index legacy keys once so singleton cards don't each scan all user metadata.
	legacy := make([]map[string]string, len(facts))
	for k, v := range meta {
		_, mid, ok := parseLegacyWorkMarkKey(k)
		if !ok {
			continue
		}
		if i, found := byMember[mid]; found {
			if legacy[i] == nil {
				legacy[i] = map[string]string{}
			}
			legacy[i][k] = v
		}
	}
	for i := range facts {
		f := &facts[i]
		marks, err := shelfMarkValues(f.Work, f.Members, meta, legacy[i])
		if err != nil {
			return err
		}
		f.NSFWMark = marks["nsfw"]
		f.NSFW = f.isNSFW(meta, adult)
		f.Favorite = marks["favorite"] != "" && validWorkMarkValue("favorite", marks["favorite"])
		f.Later = marks["later"] != "" && validWorkMarkValue("later", marks["later"])
		edit := decodeLegacyWorkMarkTags(marks["tags"])
		hidden := map[string]bool{}
		appendLegacyWorkMarkTags(nil, hidden, edit["hide"])
		seen := map[string]bool{}
		genres := make([]any, len(f.Genres))
		for i, g := range f.Genres {
			genres[i] = g
		}
		f.Tags = appendLegacyWorkMarkTags(nil, seen, genres)
		f.Tags = slices.DeleteFunc(f.Tags, func(g string) bool {
			key := strings.ToLower(g)
			if hidden[key] {
				delete(seen, key)
				return true
			}
			return false
		})
		f.Tags = appendLegacyWorkMarkTags(f.Tags, seen, edit["add"])
	}
	return nil
}

func shelfMarkValues(id model.WorkID, members []model.MangaID, meta, legacy map[string]string) (workMarkValues, error) {
	if raw, ok := meta[workMarkKey(id)]; id != 0 && ok {
		return decodeWorkMarks(raw)
	}
	return fuseLegacyWorkMarks(members, legacy), nil
}

func nsfwKey(kind string, id int64) string {
	if id <= 0 || id > maxLegacyWorkMarkID {
		return ""
	}
	return "sukimi.nsfw." + kind + "." + strconv.FormatInt(id, 10)
}

func (f *shelfFacts) isNSFW(meta map[string]string, adult map[model.SourceID]bool) bool {
	switch f.NSFWMark {
	case "1":
		return true
	case "0":
		return false
	}
	for _, id := range f.Categories {
		if meta[nsfwKey("c", int64(id))] == "1" {
			return true
		}
	}
	for _, id := range f.Sources {
		switch meta[nsfwKey("s", int64(id))] {
		case "1":
			return true
		case "0":
			continue
		}
		if adult[id] {
			return true
		}
	}
	return false
}

type shelfVersion struct{ read, downloaded bool }

// Keep only one work's versions in memory, in oldest-first order for Unify.
func (q shelfQuery) loadShelfChapters(ctx context.Context, tx *sql.Tx, facts []shelfFacts, byMember map[model.MangaID]int, titles map[model.MangaID]string) error {
	rows, err := tx.QueryContext(ctx, q.members+`
		SELECT b.mid, c.id, c.name, c.scanlator, c.number, c.fetched_at, c.missing_since IS NOT NULL,
		coalesce(s.read, 0), coalesce(s.last_page, 0), s.last_read_at, d.chapter_id IS NOT NULL
		FROM members b JOIN chapter c ON c.manga_id = b.mid
		LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
		LEFT JOIN download d ON d.chapter_id = c.id AND d.state = 'done'
		ORDER BY b.work_id, b.mid, c.source_order DESC, c.id DESC`, q.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var current *shelfFacts
	var sources []workch.Source
	var versions map[int]shelfVersion
	for rows.Next() {
		var mid model.MangaID
		var ch workch.Chapter
		var number float64
		var fetched int64
		var missing bool
		var page int
		var last sql.NullInt64
		var v shelfVersion
		if err := rows.Scan(&mid, &ch.ID, &ch.Name, &ch.Scanlator, &number, &fetched, &missing, &v.read, &page, &last, &v.downloaded); err != nil {
			return err
		}
		f := &facts[byMember[mid]]
		if current != f {
			if current != nil {
				current.countChapters(sources, versions, q.download)
			}
			current, sources, versions = f, nil, map[int]shelfVersion{}
		}
		f.Started = f.Started || v.read || page > 0 || last.Valid
		if t := fromNullMillis(last); t.After(f.LastRead) {
			f.LastRead = t
			if q.download != nil {
				q.download.Reading = mid
			}
		}
		if v.downloaded {
			f.noteDownload(missing)
		}
		if missing {
			f.HasWithdrawnRead = f.HasWithdrawnRead || v.read
			continue
		}
		if t := fromMillis(fetched); t.After(f.Updated) {
			f.Updated = t
		}
		if len(sources) == 0 || sources[len(sources)-1].Manga != int(mid) {
			sources = append(sources, workch.Source{Manga: int(mid), Title: titles[mid]})
		}
		src := &sources[len(sources)-1]
		src.Chapters = append(src.Chapters, ch)
		versions[ch.ID] = v
		if q.download != nil {
			id := model.ChapterID(ch.ID)
			q.download.Numbers[id] = number
			q.download.Read[id] = v.read
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if current != nil {
		current.countChapters(sources, versions, q.download)
	}
	return nil
}

const (
	shelfReadStatesSQL = `
		SELECT c.manga_id, s.chapter_id, s.read, s.last_page, s.last_read_at, c.missing_since IS NOT NULL
		FROM chapter_state s
		JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ?1 AND (s.read != 0 OR s.last_page > 0 OR s.last_read_at IS NOT NULL)`

	// Rules without a filesystem check can read just the queue index.
	shelfDownloadedChapter = `SELECT c.id, c.manga_id, c.missing_since IS NOT NULL, `
	shelfDoneRows          = `
		FROM download d JOIN chapter c ON c.id = d.chapter_id
		WHERE d.state = 'done'`
	shelfDoneDownloadsSQL = shelfDownloadedChapter + `NULL, 0` + shelfDoneRows
	shelfDownloadFilesSQL = shelfDownloadedChapter + `d.file, d.size` + shelfDoneRows

	shelfDeviceDownloadsSQL = `
		UNION ALL
		SELECT c.id, c.manga_id, c.missing_since IS NOT NULL, NULL, 0
		FROM json_each(?1) d JOIN chapter c ON c.id = d.value`

	shelfChapterActivitySQL = `
		SELECT b.mid, (
			SELECT MAX(c.fetched_at) FROM chapter c INDEXED BY chapter_manga_live
			WHERE c.manga_id = b.mid AND c.missing_since IS NULL
		)
		FROM members b`

	shelfStartedChaptersSQL = `
		SELECT id, name, scanlator
		FROM chapter
		WHERE manga_id = ?1 AND missing_since IS NULL
		ORDER BY source_order DESC, id DESC`

	shelfChapterCountsSQL = `
		SELECT b.mid, c.id, c.name, c.scanlator, c.fetched_at
		FROM members b
		CROSS JOIN chapter c INDEXED BY chapter_manga_live ON c.manga_id = b.mid AND c.missing_since IS NULL`
)

// loadShelfReadStates scans the user's chapter_state rows by primary key and
// updates Started and LastRead on matching cards (including missing chapters,
// excluding bookmark-only rows). Count rules also need per-version read state.
func loadShelfReadStates(ctx context.Context, tx *sql.Tx, uid model.UserID, facts []shelfFacts, byMember map[model.MangaID]int, collectVersions bool) (map[int]shelfVersion, error) {
	rows, err := tx.QueryContext(ctx, shelfReadStatesSQL, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions map[int]shelfVersion
	if collectVersions {
		versions = map[int]shelfVersion{}
	}
	for rows.Next() {
		var mid model.MangaID
		var cid int
		var read, missing bool
		var page int
		var last sql.NullInt64
		if err := rows.Scan(&mid, &cid, &read, &page, &last, &missing); err != nil {
			return nil, err
		}
		i, ok := byMember[mid]
		if !ok {
			continue
		}
		f := &facts[i]
		f.Started = f.Started || read || page > 0 || last.Valid
		if t := fromNullMillis(last); t.After(f.LastRead) {
			f.LastRead = t
		}
		if collectVersions && read {
			f.HasWithdrawnRead = f.HasWithdrawnRead || missing
			versions[cid] = shelfVersion{read: true}
		}
	}
	return versions, rows.Err()
}

// A retained file proves availability even if the live sequence cannot
// establish how many distinct chapters it adds.
func (f *shelfFacts) noteDownload(withdrawn bool) {
	f.HasDownload = true
	f.HasWithdrawnDownload = f.HasWithdrawnDownload || withdrawn
}

func (q shelfQuery) loadShelfDoneDownloads(ctx context.Context, tx *sql.Tx, facts []shelfFacts, byMember map[model.MangaID]int, versions map[int]shelfVersion) error {
	query := shelfDoneDownloadsSQL
	if q.checkFile != nil {
		query = shelfDownloadFilesSQL
	}
	var args []any
	var device map[int]bool
	if len(q.deviceChapterIDs) > 0 {
		if q.downloadsMissing {
			device = make(map[int]bool, len(q.deviceChapterIDs))
			for _, id := range q.deviceChapterIDs {
				device[int(id)] = true
			}
		}
		list, err := json.Marshal(q.deviceChapterIDs)
		if err != nil {
			return err
		}
		query += shelfDeviceDownloadsSQL
		args = append(args, string(list))
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var mid model.MangaID
		var withdrawn bool
		var file sql.NullString
		var size int64
		if err := rows.Scan(&cid, &mid, &withdrawn, &file, &size); err != nil {
			return err
		}
		i, ok := byMember[mid]
		if !ok {
			continue
		}
		if file.Valid && q.checkFile != nil {
			if q.downloadsMissing {
				// The device row in the union already proves this chapter.
				if !device[cid] {
					f := &facts[i]
					if f.unverifiedVersions == nil {
						f.unverifiedVersions = make(map[int]bool)
					}
					f.unverifiedVersions[cid] = true
				}
				continue
			}
			if !q.checkFile(file.String, size) {
				continue
			}
		}
		facts[i].noteDownload(withdrawn)
		if withdrawn {
			continue
		}
		v := versions[cid]
		v.downloaded = true
		versions[cid] = v
	}
	return rows.Err()
}

// loadShelfChapterActivity aggregates the latest live fetched_at per member
// using the chapter_manga_live covering index without sorting. When trackLive
// is true it also returns the set of members that have at least one live chapter.
func (q shelfQuery) loadShelfChapterActivity(ctx context.Context, tx *sql.Tx, facts []shelfFacts, byMember map[model.MangaID]int, trackLive bool) (map[model.MangaID]struct{}, error) {
	rows, err := tx.QueryContext(ctx, q.members+shelfChapterActivitySQL, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var live map[model.MangaID]struct{}
	if trackLive {
		live = make(map[model.MangaID]struct{}, len(byMember))
	}
	for rows.Next() {
		var mid model.MangaID
		var fetched sql.NullInt64
		if err := rows.Scan(&mid, &fetched); err != nil {
			return nil, err
		}
		if !fetched.Valid {
			continue
		}
		if trackLive {
			live[mid] = struct{}{}
		}
		if i, ok := byMember[mid]; ok {
			f := &facts[i]
			if t := fromMillis(fetched.Int64); t.After(f.Updated) {
				f.Updated = t
			}
		}
	}
	return live, rows.Err()
}

// loadShelfStartedComplete determines Complete for unstarted cards only,
// skipping all started cards and cards missing live chapters on any member.
func loadShelfStartedComplete(ctx context.Context, tx *sql.Tx, facts []shelfFacts, liveMembers map[model.MangaID]struct{}, titles map[model.MangaID]string) error {
	var stmt *sql.Stmt
	defer func() {
		if stmt != nil {
			_ = stmt.Close()
		}
	}()
	var chBuf []workch.Chapter
	var multi []workch.Source
	for i := range facts {
		f := &facts[i]
		if f.Started {
			continue
		}
		allLive := len(f.Members) > 0
		for _, mid := range f.Members {
			if _, ok := liveMembers[mid]; !ok {
				allLive = false
				break
			}
		}
		if !allLive {
			continue
		}
		if stmt == nil {
			var err error
			stmt, err = tx.PrepareContext(ctx, shelfStartedChaptersSQL)
			if err != nil {
				return err
			}
		}
		if len(f.Members) == 1 {
			mid := f.Members[0]
			chBuf = chBuf[:0]
			if err := scanLiveChapters(ctx, stmt, mid, &chBuf); err != nil {
				return err
			}
			f.countSingleSource(workch.Source{Manga: int(mid), Title: titles[mid], Chapters: chBuf}, nil)
			continue
		}
		multi = multi[:0]
		for _, mid := range f.Members {
			var chs []workch.Chapter
			if err := scanLiveChapters(ctx, stmt, mid, &chs); err != nil {
				return err
			}
			if len(chs) == 0 {
				break
			}
			multi = append(multi, workch.Source{Manga: int(mid), Title: titles[mid], Chapters: chs})
		}
		f.countChapters(multi, nil, nil)
	}
	return nil
}

func scanLiveChapters(ctx context.Context, stmt *sql.Stmt, mid model.MangaID, dst *[]workch.Chapter) error {
	rows, err := stmt.QueryContext(ctx, mid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ch workch.Chapter
		if err := rows.Scan(&ch.ID, &ch.Name, &ch.Scanlator); err != nil {
			return err
		}
		*dst = append(*dst, ch)
	}
	return rows.Err()
}

// loadShelfChapterCounts scans live chapters via chapter_manga_live without
// temporary B-tree sorting, updates Updated, and computes logical chapter
// counts using the single-source fast path whenever possible.
func (q shelfQuery) loadShelfChapterCounts(ctx context.Context, tx *sql.Tx, facts []shelfFacts, byMember map[model.MangaID]int, titles map[model.MangaID]string, versions map[int]shelfVersion) error {
	rows, err := tx.QueryContext(ctx, q.members+shelfChapterCountsSQL, q.args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	var curMid model.MangaID
	var curBuf []workch.Chapter
	var multi map[int][]workch.Source

	flushMember := func() {
		if curMid == 0 {
			return
		}
		idx := byMember[curMid]
		f := &facts[idx]
		if len(f.Members) == 1 {
			f.countSingleSource(workch.Source{Manga: int(curMid), Title: titles[curMid], Chapters: curBuf}, versions)
			curBuf = curBuf[:0]
			return
		}
		if multi == nil {
			multi = map[int][]workch.Source{}
		}
		src := workch.Source{Manga: int(curMid), Title: titles[curMid], Chapters: slices.Clone(curBuf)}
		curBuf = curBuf[:0]
		srcs := append(multi[idx], src)
		if len(srcs) == len(f.Members) {
			f.countChapters(srcs, versions, nil)
			delete(multi, idx)
		} else {
			multi[idx] = srcs
		}
	}

	for rows.Next() {
		var mid model.MangaID
		var ch workch.Chapter
		var fetched int64
		if err := rows.Scan(&mid, &ch.ID, &ch.Name, &ch.Scanlator, &fetched); err != nil {
			return err
		}
		if mid != curMid {
			flushMember()
			curMid = mid
		}
		f := &facts[byMember[mid]]
		if t := fromMillis(fetched); t.After(f.Updated) {
			f.Updated = t
		}
		curBuf = append(curBuf, ch)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	flushMember()
	for idx, sources := range multi {
		if facts[idx].HasDownload {
			facts[idx].countChapters(sources, versions, nil)
		}
	}
	return checkShelfWithdrawnReads(ctx, tx, facts, titles, versions)
}

// A withdrawn read can cover a live replacement even if only the new
// version was downloaded. Recheck affected works in one batch.
func checkShelfWithdrawnReads(ctx context.Context, tx *sql.Tx, facts []shelfFacts, titles map[model.MangaID]string, versions map[int]shelfVersion) error {
	var members []model.MangaID
	var affected []*shelfFacts
	for i := range facts {
		f := &facts[i]
		if f.HasWithdrawnRead && f.DownloadedUnread > 0 {
			members = append(members, f.Members...)
			affected = append(affected, f)
		}
	}
	if len(members) == 0 {
		return nil
	}
	list, err := json.Marshal(members)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.manga_id, c.id, c.name, c.scanlator, c.missing_since IS NOT NULL
		FROM json_each(?) m CROSS JOIN chapter c ON c.manga_id = m.value
		ORDER BY c.manga_id, c.source_order DESC, c.id DESC`, string(list))
	if err != nil {
		return err
	}
	defer rows.Close()
	chapters := make(map[model.MangaID][]workch.Chapter, len(members))
	for rows.Next() {
		var mid model.MangaID
		var ch workch.Chapter
		if err := rows.Scan(&mid, &ch.ID, &ch.Name, &ch.Scanlator, &ch.Missing); err != nil {
			return err
		}
		if !ch.Missing || versions[ch.ID].read {
			chapters[mid] = append(chapters[mid], ch)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range affected {
		sources := make([]workch.Source, 0, len(f.Members))
		for _, mid := range f.Members {
			sources = append(sources, workch.Source{Manga: int(mid), Title: titles[mid], Chapters: chapters[mid]})
		}
		withReads := shelfFacts{Primary: f.Primary, Members: f.Members}
		withReads.countChapters(sources, versions, nil)
		if withReads.DownloadedUnread < f.DownloadedUnread {
			f.DownloadedUnread = withReads.DownloadedUnread
			f.DownloadedUnreadUncertain = true
		}
	}
	return nil
}

type shelfCounts struct {
	total, unread, downloaded, downloadedUnread int
}

func (c *shelfCounts) add(refs []workch.Ref, versions map[int]shelfVersion, unverified map[int]bool) {
	if versions == nil {
		return
	}
	c.total++
	if len(versions) == 0 {
		c.unread++
		return
	}
	var read, downloaded bool
	for _, ref := range refs {
		v := versions[ref.Chapter]
		read = read || v.read
		downloaded = downloaded || v.downloaded
	}
	if downloaded {
		c.downloaded++
		// Only aligned live versions reach this point. A device copy settles
		// the entire logical chapter, even if the server has a different ID.
		if len(unverified) != 0 && len(refs) > 1 {
			for _, ref := range refs {
				delete(unverified, ref.Chapter)
			}
		}
	}
	if !read {
		c.unread++
		if downloaded {
			c.downloadedUnread++
		}
	}
}

func (f *shelfFacts) recordCounts(c shelfCounts, complete bool) {
	// Unaligned sequences may describe the same chapters. Only the largest
	// count of certain downloads is a lower bound for the whole work.
	f.Downloaded = max(f.Downloaded, c.downloaded)
	if complete {
		f.Complete = true
		f.Total, f.Unread, f.DownloadedUnread = c.total, c.unread, c.downloadedUnread
	}
}

func (f *shelfFacts) countSingleSource(src workch.Source, versions map[int]shelfVersion) {
	entries := workch.SingleEntries(src)
	complete := len(f.Members) == 1 && len(entries) != 0
	var c shelfCounts
	for _, e := range entries {
		if e.Match == workch.Ambiguous {
			complete = false
			continue
		}
		c.add(e.Versions, versions, f.unverifiedVersions)
	}
	f.recordCounts(c, complete)
}

func (f *shelfFacts) countChapters(sources []workch.Source, versions map[int]shelfVersion, w *DownloadWork) {
	if w == nil && len(sources) == 1 {
		f.countSingleSource(sources[0], versions)
		return
	}
	u := workch.Unify(int(f.Primary), sources, nil)
	if w != nil {
		w.Unified = u
	}
	for _, seq := range u.Sequences {
		complete := len(sources) == len(f.Members) && len(u.Sequences) == 1
		var c shelfCounts
		for _, e := range seq.Entries {
			if e.Match == workch.Ambiguous || e.Conflict != 0 {
				complete = false
				continue
			}
			c.add(e.Versions, versions, f.unverifiedVersions)
		}
		f.recordCounts(c, complete)
	}
}
