package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

const WorkMarkPrefix = "sukimi.work."

type WorkMarkGroup struct {
	Work
	SourceIDs           []model.SourceID
	HiddenCoverMangaIDs []model.MangaID
	Values              workMarkValues
}

type WorkMarkEdit struct {
	MangaID      model.MangaID
	WorkID       model.WorkID
	Feature      string
	Previous     string
	Value        string
	RequireUnset bool
}

func workMarkKey(id model.WorkID) string {
	return WorkMarkPrefix + strconv.FormatInt(int64(id), 10)
}

// globalMarks reads the user's Sukimi global meta with favorite and later
// taken from the presets.
func globalMarks(ctx context.Context, q querier, uid model.UserID) (map[string]string, error) {
	values, err := storedGlobalMarks(ctx, q, uid)
	if err != nil {
		return nil, err
	}
	return values, overlayPresetMarks(ctx, q, uid, values, nil)
}

func storedGlobalMarks(ctx context.Context, q querier, uid model.UserID) (map[string]string, error) {
	rows, err := listMeta(ctx, q, uid, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi."})
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(rows))
	for k, v := range rows {
		values[k.Key] = v
	}
	return values, nil
}

func putGlobalMark(ctx context.Context, tx *sql.Tx, uid model.UserID, key, value string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO user_meta (user_id, scope, target_id, key, value)
		VALUES (?, 'global', 0, ?, ?) ON CONFLICT DO UPDATE SET value = excluded.value`, uid, key, value)
	return err
}

func deleteGlobalMark(ctx context.Context, tx *sql.Tx, uid model.UserID, key string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0 AND key = ?`, uid, key)
	return err
}

func putWorkMarkValues(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.WorkID, values workMarkValues) error {
	data, err := json.Marshal(storedWorkMarks(values))
	if err != nil {
		return err
	}
	return putGlobalMark(ctx, tx, uid, workMarkKey(id), string(data))
}

func decodeWorkMarks(raw string) (workMarkValues, error) {
	values := make(workMarkValues)
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	if values == nil {
		return nil, fmt.Errorf("work marks must be an object")
	}
	return values, nil
}

func ensureWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, work Work, meta map[string]string) (workMarkValues, error) {
	if raw, ok := meta[workMarkKey(work.ID)]; ok {
		return decodeWorkMarks(raw)
	}
	marks := fuseLegacyWorkMarks(work.MangaIDs, meta)
	return marks, putWorkMarkValues(ctx, tx, uid, work.ID, marks)
}

func readWorkMarkGroups(ctx context.Context, q querier, uid model.UserID) ([]WorkMarkGroup, error) {
	rows, err := q.QueryContext(ctx, `SELECT w.id, w.revision, wm.manga_id, m.source_id, wm.is_primary
		FROM work w JOIN work_member wm ON wm.user_id = w.user_id AND wm.work_id = w.id
		JOIN manga m ON m.id = wm.manga_id WHERE w.user_id = ? ORDER BY w.id, wm.manga_id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []WorkMarkGroup
	for rows.Next() {
		var id model.WorkID
		var rev int64
		var mid model.MangaID
		var source model.SourceID
		var primary bool
		if err := rows.Scan(&id, &rev, &mid, &source, &primary); err != nil {
			return nil, err
		}
		if len(groups) == 0 || groups[len(groups)-1].ID != id {
			groups = append(groups, WorkMarkGroup{Work: Work{ID: id, Revision: rev}})
		}
		group := &groups[len(groups)-1]
		group.MangaIDs = append(group.MangaIDs, mid)
		group.SourceIDs = append(group.SourceIDs, source)
		if primary {
			group.PrimaryMangaID = mid
		}
	}
	return groups, rows.Err()
}

// WorkMarks normally uses a read transaction. A legacy work without a record
// is initialized under the writer lock before any state is returned.
func (db *DB) WorkMarks(ctx context.Context, uid model.UserID) ([]WorkMarkGroup, map[string]string, error) {
	var groups []WorkMarkGroup
	var meta map[string]string
	var needsInit bool
	read := func(tx *sql.Tx, init bool) error {
		var err error
		groups, err = readWorkMarkGroups(ctx, tx, uid)
		if err != nil {
			return err
		}
		meta, err = globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		for i := range groups {
			g := &groups[i]
			if raw, ok := meta[workMarkKey(g.ID)]; ok {
				g.Values, err = decodeWorkMarks(raw)
			} else if init {
				g.Values, err = ensureWorkMarks(ctx, tx, uid, g.Work, meta)
			} else {
				needsInit = true
				return nil
			}
			if err != nil {
				return err
			}
			for _, id := range g.MangaIDs {
				if meta[legacyWorkMarkKey("nsfw", id)] == "1" {
					g.HiddenCoverMangaIDs = append(g.HiddenCoverMangaIDs, id)
				}
			}
		}
		legacy := make(map[model.MangaID]map[string]string)
		for key, value := range meta {
			if _, id, ok := parseLegacyWorkMarkKey(key); ok {
				if legacy[id] == nil {
					legacy[id] = make(map[string]string)
				}
				legacy[id][key] = value
				delete(meta, key)
			} else if strings.HasPrefix(key, WorkMarkPrefix) {
				delete(meta, key)
			}
		}
		for id, keys := range legacy {
			for feature, value := range fuseLegacyWorkMarks([]model.MangaID{id}, keys) {
				meta[legacyWorkMarkKey(feature, id)] = value
			}
		}
		return nil
	}
	err := db.readTx(ctx, func(tx *sql.Tx) error { return read(tx, false) })
	if err == nil && needsInit {
		err = db.tx(ctx, func(tx *sql.Tx) error { return read(tx, true) })
	}
	return groups, meta, err
}

func setLegacyWorkMark(ctx context.Context, tx *sql.Tx, uid model.UserID, mid model.MangaID, feature, value string, meta map[string]string) error {
	key := legacyWorkMarkKey(feature, mid)
	if isPresetMark(feature) {
		if err := setPresetMark(ctx, tx, uid, feature, []model.MangaID{mid}, value); err != nil {
			return err
		}
		delete(meta, key)
		if value != "" {
			at, _ := presetMarkTime(value)
			meta[key] = strconv.FormatInt(at, 10)
		}
		return nil
	}
	for k := range meta {
		f, id, ok := parseLegacyWorkMarkKey(k)
		if ok && f == feature && id == mid && (k != key || value == "") {
			if err := deleteGlobalMark(ctx, tx, uid, k); err != nil {
				return err
			}
			delete(meta, k)
		}
	}
	if value != "" {
		if err := putGlobalMark(ctx, tx, uid, key, value); err != nil {
			return err
		}
		meta[key] = value
	}
	return nil
}

func (db *DB) SetWorkMarks(ctx context.Context, uid model.UserID, edits []WorkMarkEdit) (bool, error) {
	changed := false
	err := db.tx(ctx, func(tx *sql.Tx) error {
		meta, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		workValues := make(map[model.WorkID]workMarkValues)
		dirty := make(map[model.WorkID]bool)
		for _, edit := range edits {
			if edit.MangaID <= 0 || edit.WorkID < 0 || !slices.Contains(workMarkFeatures, edit.Feature) ||
				len(edit.Value) > 64<<10 || !validWorkMarkValue(edit.Feature, edit.Value) {
				return fmt.Errorf("%w: invalid work mark", model.ErrInvalid)
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM manga WHERE id = ?)`, edit.MangaID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return model.ErrNotFound
			}
			work, err := workForManga(ctx, tx, uid, edit.MangaID)
			if err != nil && !errors.Is(err, model.ErrNotFound) {
				return err
			}
			if work.ID != edit.WorkID {
				return fmt.Errorf("%w: manga changed works", model.ErrConflict)
			}
			if isPresetMark(edit.Feature) {
				dismissed, err := presetDismissed(ctx, tx, uid, edit.Feature)
				if err != nil {
					return err
				}
				if dismissed {
					continue
				}
			}
			var values workMarkValues
			if work.ID == 0 {
				values = fuseLegacyWorkMarks([]model.MangaID{edit.MangaID}, meta)
			} else {
				values = workValues[work.ID]
				if values == nil {
					values, err = ensureWorkMarks(ctx, tx, uid, work, meta)
					if err != nil {
						return err
					}
					workValues[work.ID] = values
				}
			}
			current, explicit := values[edit.Feature]
			if current == edit.Value && (explicit || work.ID == 0) {
				continue
			}
			if current != edit.Previous || edit.RequireUnset && explicit {
				return fmt.Errorf("%w: work mark changed", model.ErrConflict)
			}
			if work.ID != 0 {
				value := edit.Value
				if isPresetMark(edit.Feature) {
					if err := setPresetMark(ctx, tx, uid, edit.Feature, work.MangaIDs, value); err != nil {
						return err
					}
					if value != "" {
						at, _ := presetMarkTime(value)
						value = strconv.FormatInt(at, 10)
					}
				}
				values[edit.Feature] = value
				dirty[work.ID] = true
			} else if err := setLegacyWorkMark(ctx, tx, uid, edit.MangaID, edit.Feature, edit.Value, meta); err != nil {
				return err
			}
			changed = true
		}
		for id := range dirty {
			if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(id)); err != nil {
				return err
			}
			if err := putWorkMarkValues(ctx, tx, uid, id, workValues[id]); err != nil {
				return err
			}
		}
		return nil
	})
	return err == nil && changed, err
}

func detachWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, current Work, remaining []model.MangaID, meta map[string]string, values workMarkValues) error {
	for _, mid := range current.MangaIDs {
		if slices.Contains(remaining, mid) {
			continue
		}
		for _, feature := range workMarkFeatures {
			if err := setLegacyWorkMark(ctx, tx, uid, mid, feature, values[feature], meta); err != nil {
				return err
			}
		}
	}
	return nil
}

// An old client can leave stale source marks for a grouped manga. They
// cannot represent the current work state in a portable backup.
func excludeGroupedLegacyMarks(ctx context.Context, q querier, uid model.UserID, meta map[string]string) error {
	if len(meta) == 0 {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT manga_id FROM work_member WHERE user_id = ?`, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	members := make(map[model.MangaID]bool)
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		members[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key := range meta {
		if _, id, ok := parseLegacyWorkMarkKey(key); ok && members[id] {
			delete(meta, key)
		}
	}
	return nil
}
