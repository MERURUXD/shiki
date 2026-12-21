package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/workch"
)

type DownloadWork struct {
	Standalone                      bool
	Reading                         model.MangaID
	Categories                      []model.CategoryID
	InLibrary, Favorite, ShelfMatch bool
	Unified                         workch.Unified
	Numbers                         map[model.ChapterID]float64
	Read                            map[model.ChapterID]bool
}

func (db *DB) DownloadFollowers(ctx context.Context, mid model.MangaID) ([]model.UserID, error) {
	return db.userIDs(ctx, `SELECT user_id FROM library_entry WHERE manga_id=?1
	UNION SELECT a.user_id FROM work_member a
	JOIN work_member b ON b.user_id=a.user_id AND b.work_id=a.work_id
	JOIN library_entry e ON e.user_id=b.user_id AND e.manga_id=b.manga_id
	WHERE a.manga_id=?1 ORDER BY 1`, mid)
}

const downloadMembers = `WITH target AS (
	SELECT work_id FROM work_member WHERE user_id=?1 AND manga_id=?2
	), members(work_id,mid,preferred) AS (
	SELECT work_id,manga_id,is_primary FROM work_member WHERE user_id=?1 AND work_id=(SELECT work_id FROM target)
	UNION ALL SELECT 0,?2,1 WHERE NOT EXISTS (SELECT 1 FROM target)
) `

func (db *DB) DownloadWork(ctx context.Context, uid model.UserID, mid model.MangaID, shelfID int64) (DownloadWork, error) {
	w := DownloadWork{Numbers: make(map[model.ChapterID]float64), Read: make(map[model.ChapterID]bool)}
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		q := shelfQuery{members: downloadMembers, args: []any{uid, mid}, download: &w}
		facts, err := q.load(ctx, tx, uid)
		if err != nil {
			return err
		}
		if len(facts) == 0 {
			return model.ErrNotFound
		}
		f := &facts[0]
		w.Standalone = f.Work == 0
		w.Categories, w.Favorite = f.Categories, f.Favorite
		if err := tx.QueryRowContext(ctx, downloadMembers+`SELECT EXISTS(SELECT 1 FROM library_entry WHERE user_id=?1 AND manga_id IN (SELECT mid FROM members))`, uid, mid).Scan(&w.InLibrary); err != nil {
			return err
		}
		if shelfID != 0 {
			shelves, err := listShelves(ctx, tx, uid)
			if err != nil {
				return err
			}
			for _, s := range shelves {
				if s.ID == shelfID && s.BackgroundBlock() == "" {
					w.ShelfMatch = s.decide(f, time.Now()) == shelfYes
					break
				}
			}
		}
		return nil
	})
	return w, err
}

func downloadMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, f shelfFacts) (map[string]string, error) {
	keys := []string{workMarkKey(f.Work)}
	for _, id := range f.Categories {
		keys = append(keys, nsfwKey("c", int64(id)))
	}
	for _, id := range f.Sources {
		keys = append(keys, nsfwKey("s", int64(id)))
	}
	for _, mid := range f.Members {
		for _, feature := range workMarkFeatures {
			keys = append(keys, legacyWorkMarkKey(feature, mid))
		}
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM user_meta WHERE user_id=? AND scope='global' AND target_id=0 AND key IN (SELECT value FROM json_each(?))`, uid, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	meta := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		meta[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return meta, overlayPresetMarks(ctx, tx, uid, meta, f.Members)
}
