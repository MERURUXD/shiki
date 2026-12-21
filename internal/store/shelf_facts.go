package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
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
	Favorite, Later, Started                    bool
	LastRead, Updated                           time.Time
	Unread, DownloadedUnread, Downloaded, Total int
	Complete                                    bool // False means none of the four counts can be used.
	// Overrides maps a shelf ID to the card's include or exclude.
	Overrides map[int64]string
}

// Expand each library work once, even if several members are in the library.
const shelfMembers = `WITH cards AS (
		SELECT DISTINCT wm.work_id, CASE WHEN wm.work_id IS NULL THEN e.manga_id END AS singleton
		FROM library_entry e LEFT JOIN work_member wm ON wm.user_id = e.user_id AND wm.manga_id = e.manga_id
		WHERE e.user_id = ?1
), members AS (
		SELECT coalesce(c.work_id, 0) AS work_id, coalesce(wm.manga_id, c.singleton) AS mid,
		coalesce(wm.is_primary, 1) AS preferred
		FROM cards c LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.work_id = c.work_id
) `

type shelfQuery struct {
	members  string
	args     []any
	download *DownloadWork
}

func loadShelfFacts(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]shelfFacts, error) {
	return (shelfQuery{members: shelfMembers, args: []any{uid}}).load(ctx, tx, uid)
}

func (q shelfQuery) load(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]shelfFacts, error) {
	rows, err := tx.QueryContext(ctx, q.members+`
		SELECT b.work_id, b.mid, b.preferred, m.source_id, m.title, m.author, m.genres
		FROM members b JOIN manga m ON m.id = b.mid ORDER BY b.work_id, b.mid`, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var facts []shelfFacts
	byMember := map[model.MangaID]int{}
	titles := map[model.MangaID]string{}
	for rows.Next() {
		var wid model.WorkID
		var mid model.MangaID
		var preferred bool
		var source model.SourceID
		var title, author, raw string
		if err := rows.Scan(&wid, &mid, &preferred, &source, &title, &author, &raw); err != nil {
			return nil, err
		}
		if wid == 0 || len(facts) == 0 || facts[len(facts)-1].Work != wid {
			facts = append(facts, shelfFacts{Work: wid})
		}
		i := len(facts) - 1
		f := &facts[i]
		byMember[mid], titles[mid] = i, title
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

	links, err := tx.QueryContext(ctx, q.members+`SELECT manga_id, category_id FROM category_manga WHERE user_id = ?1 AND manga_id IN (SELECT mid FROM members) ORDER BY category_id`, q.args...)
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
	if err := applyShelfMarks(facts, byMember, meta); err != nil {
		return nil, err
	}
	if err := q.loadShelfOverrides(ctx, tx, uid, facts, byMember); err != nil {
		return nil, err
	}
	if err := q.loadShelfChapters(ctx, tx, facts, byMember, titles); err != nil {
		return nil, err
	}
	return facts, nil
}

func applyShelfMarks(facts []shelfFacts, byMember map[model.MangaID]int, meta map[string]string) error {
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
		var marks workMarkValues
		if raw, ok := meta[workMarkKey(f.Work)]; f.Work != 0 && ok {
			var err error
			marks, err = decodeWorkMarks(raw)
			if err != nil {
				return err
			}
		} else {
			marks = fuseLegacyWorkMarks(f.Members, legacy[i])
		}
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
		if missing {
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

func (f *shelfFacts) countChapters(sources []workch.Source, versions map[int]shelfVersion, w *DownloadWork) {
	u := workch.Unify(int(f.Primary), sources, nil)
	if w != nil {
		w.Unified = u
	}
	if len(sources) != len(f.Members) {
		return
	}
	if len(u.Sequences) != 1 {
		return
	}
	entries := u.Sequences[0].Entries
	for _, e := range entries {
		if e.Match == workch.Ambiguous || e.Conflict != 0 {
			return
		}
	}
	f.Complete = true
	f.Total = len(entries)
	for _, e := range entries {
		var read, downloaded bool
		for _, ref := range e.Versions {
			v := versions[ref.Chapter]
			read = read || v.read
			downloaded = downloaded || v.downloaded
		}
		if downloaded {
			f.Downloaded++
		}
		if !read {
			f.Unread++
			if downloaded {
				f.DownloadedUnread++
			}
		}
	}
}
