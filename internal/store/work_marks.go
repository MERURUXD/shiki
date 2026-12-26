package store

import (
	"context"
	"database/sql"
	"encoding/json"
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

type scopedWorkMarks struct {
	rawWorks      map[model.WorkID]string
	presetTimes   map[model.MangaID]map[string]int64
	legacyByManga map[model.MangaID]map[string]string
}

func (s *scopedWorkMarks) setLegacyEntry(mid model.MangaID, key, value string) {
	if s.legacyByManga == nil {
		s.legacyByManga = make(map[model.MangaID]map[string]string)
	}
	m := s.legacyByManga[mid]
	if m == nil {
		m = make(map[string]string)
		s.legacyByManga[mid] = m
	}
	m[key] = value
}

func (s *scopedWorkMarks) fuseLegacy(mangaIDs []model.MangaID) workMarkValues {
	if len(mangaIDs) == 0 || len(s.legacyByManga) == 0 {
		return make(workMarkValues)
	}
	if len(mangaIDs) == 1 {
		return fuseLegacyWorkMarks(mangaIDs, s.legacyByManga[mangaIDs[0]])
	}
	subset := make(map[string]string)
	for _, mid := range mangaIDs {
		for k, v := range s.legacyByManga[mid] {
			subset[k] = v
		}
	}
	return fuseLegacyWorkMarks(mangaIDs, subset)
}

func (s *scopedWorkMarks) ensureWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, work Work) (workMarkValues, error) {
	if raw, ok := s.rawWorks[work.ID]; ok {
		values, err := decodeWorkMarks(raw)
		if err != nil {
			return nil, err
		}
		overlayWorkPresetMarks(values, work.MangaIDs, s.presetTimes)
		return values, nil
	}
	marks := s.fuseLegacy(work.MangaIDs)
	return marks, putWorkMarkValues(ctx, tx, uid, work.ID, marks)
}

func (s *scopedWorkMarks) setLegacyWorkMark(ctx context.Context, tx *sql.Tx, uid model.UserID, mid model.MangaID, feature, value string) error {
	if s.legacyByManga == nil {
		s.legacyByManga = make(map[model.MangaID]map[string]string)
	}
	m := s.legacyByManga[mid]
	if m == nil {
		m = make(map[string]string)
		s.legacyByManga[mid] = m
	}
	return setLegacyWorkMark(ctx, tx, uid, mid, feature, value, m)
}

func loadGlobalMetaKeys(ctx context.Context, q querier, uid model.UserID, keys []string) (map[string]string, error) {
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	query := `SELECT key, value FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0`
	args := make([]any, 0, 1+min(len(keys), smallInListLimit))
	args = append(args, uid)
	if len(keys) == 1 {
		query += ` AND key = ?`
		args = append(args, keys[0])
	} else if len(keys) <= smallInListLimit {
		query += ` AND key IN (` + sqlPlaceholders(len(keys)) + `)`
		for _, k := range keys {
			args = append(args, k)
		}
	} else {
		raw, err := json.Marshal(keys)
		if err != nil {
			return nil, err
		}
		query += ` AND key IN (SELECT value FROM json_each(?))`
		args = append(args, string(raw))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, len(keys))
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func loadExistingMangaIDs(ctx context.Context, q querier, mangaIDs []model.MangaID) (map[model.MangaID]bool, error) {
	if len(mangaIDs) == 0 {
		return map[model.MangaID]bool{}, nil
	}
	query := `SELECT id FROM manga WHERE id IN (`
	args := make([]any, 0, min(len(mangaIDs), smallInListLimit))
	if len(mangaIDs) == 1 {
		query = `SELECT id FROM manga WHERE id = ?`
		args = append(args, mangaIDs[0])
	} else if len(mangaIDs) <= smallInListLimit {
		query += sqlPlaceholders(len(mangaIDs)) + `)`
		for _, id := range mangaIDs {
			args = append(args, id)
		}
	} else {
		raw, err := json.Marshal(mangaIDs)
		if err != nil {
			return nil, err
		}
		query += `SELECT value FROM json_each(?))`
		args = append(args, string(raw))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[model.MangaID]bool, len(mangaIDs))
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func loadScopedWorkMarks(
	ctx context.Context,
	q querier,
	uid model.UserID,
	workIDs []model.WorkID,
	workMembers map[model.WorkID][]model.MangaID,
	presetMangaIDs []model.MangaID,
	nsfwMangaIDs []model.MangaID,
	tagsNeeded map[model.MangaID]bool,
) (*scopedWorkMarks, error) {
	s := &scopedWorkMarks{
		rawWorks: make(map[model.WorkID]string, len(workIDs)),
	}

	keys := make([]string, 0, len(workIDs)+len(nsfwMangaIDs))
	for _, wid := range workIDs {
		keys = append(keys, workMarkKey(wid))
	}
	for _, mid := range nsfwMangaIDs {
		keys = append(keys, legacyWorkMarkKey("nsfw", mid))
	}
	if len(keys) > 0 {
		loaded, err := loadGlobalMetaKeys(ctx, q, uid, keys)
		if err != nil {
			return nil, err
		}
		for k, v := range loaded {
			if wid, ok := parseWorkMarkKey(k); ok {
				s.rawWorks[wid] = v
				continue
			}
			if f, mid, ok := parseLegacyWorkMarkKey(k); ok && f == "nsfw" {
				s.setLegacyEntry(mid, k, v)
			}
		}
	}

	var unmatNSFWKeys []string
	for _, wid := range workIDs {
		if _, ok := s.rawWorks[wid]; ok {
			continue
		}
		for _, mid := range workMembers[wid] {
			unmatNSFWKeys = append(unmatNSFWKeys, legacyWorkMarkKey("nsfw", mid))
			if tagsNeeded == nil {
				tagsNeeded = make(map[model.MangaID]bool)
			}
			tagsNeeded[mid] = true
		}
	}
	if len(unmatNSFWKeys) > 0 {
		loaded, err := loadGlobalMetaKeys(ctx, q, uid, unmatNSFWKeys)
		if err != nil {
			return nil, err
		}
		for k, v := range loaded {
			if f, mid, ok := parseLegacyWorkMarkKey(k); ok && f == "nsfw" {
				s.setLegacyEntry(mid, k, v)
			}
		}
	}

	if len(tagsNeeded) > 0 {
		rows, err := q.QueryContext(ctx, `SELECT key, value FROM user_meta
			WHERE user_id = ? AND scope = 'global' AND target_id = 0
			  AND key >= 'sukimi.tags.' AND key < 'sukimi.tags/'`, uid)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return nil, err
			}
			if f, mid, ok := parseLegacyWorkMarkKey(k); ok && f == "tags" && tagsNeeded[mid] {
				s.setLegacyEntry(mid, k, v)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	if len(presetMangaIDs) > 0 {
		times, err := presetMarkTimes(ctx, q, uid, presetMangaIDs)
		if err != nil {
			return nil, err
		}
		s.presetTimes = times
		for mid, features := range times {
			for f, at := range features {
				s.setLegacyEntry(mid, legacyWorkMarkKey(f, mid), strconv.FormatInt(at, 10))
			}
		}
	}

	return s, nil
}

func (db *DB) SetWorkMarks(ctx context.Context, uid model.UserID, edits []WorkMarkEdit) (bool, error) {
	if len(edits) == 0 {
		return false, nil
	}
	changed := false
	err := db.tx(ctx, func(tx *sql.Tx) error {
		seenEditManga := make(map[model.MangaID]bool, len(edits))
		editMangaIDs := make([]model.MangaID, 0, len(edits))
		for _, edit := range edits {
			if edit.MangaID > 0 && !seenEditManga[edit.MangaID] {
				seenEditManga[edit.MangaID] = true
				editMangaIDs = append(editMangaIDs, edit.MangaID)
			}
		}
		existingManga, err := loadExistingMangaIDs(ctx, tx, editMangaIDs)
		if err != nil {
			return err
		}
		workMembers, err := workMemberLists(ctx, tx, uid, editMangaIDs)
		if err != nil {
			return err
		}
		mangaWork := make(map[model.MangaID]model.WorkID)
		for wid, members := range workMembers {
			for _, mid := range members {
				mangaWork[mid] = wid
			}
		}

		var workIDs []model.WorkID
		seenWork := make(map[model.WorkID]bool)
		var presetMangaIDs []model.MangaID
		seenPresetManga := make(map[model.MangaID]bool)
		var nsfwMangaIDs []model.MangaID
		seenNSFWManga := make(map[model.MangaID]bool)
		var tagsNeeded map[model.MangaID]bool

		for _, edit := range edits {
			if edit.MangaID <= 0 || edit.WorkID < 0 || !existingManga[edit.MangaID] {
				continue
			}
			wid := mangaWork[edit.MangaID]
			if wid != edit.WorkID {
				continue
			}
			if wid != 0 {
				if !seenWork[wid] {
					seenWork[wid] = true
					workIDs = append(workIDs, wid)
					for _, mid := range workMembers[wid] {
						if !seenPresetManga[mid] {
							seenPresetManga[mid] = true
							presetMangaIDs = append(presetMangaIDs, mid)
						}
					}
				}
				continue
			}
			switch edit.Feature {
			case "favorite", "later":
				if !seenPresetManga[edit.MangaID] {
					seenPresetManga[edit.MangaID] = true
					presetMangaIDs = append(presetMangaIDs, edit.MangaID)
				}
			case "nsfw":
				if !seenNSFWManga[edit.MangaID] {
					seenNSFWManga[edit.MangaID] = true
					nsfwMangaIDs = append(nsfwMangaIDs, edit.MangaID)
				}
			case "tags":
				if tagsNeeded == nil {
					tagsNeeded = make(map[model.MangaID]bool)
				}
				tagsNeeded[edit.MangaID] = true
			}
		}

		scoped, err := loadScopedWorkMarks(ctx, tx, uid, workIDs, workMembers, presetMangaIDs, nsfwMangaIDs, tagsNeeded)
		if err != nil {
			return err
		}

		dismissedCache := make(map[string]bool, 2)
		workValues := make(map[model.WorkID]workMarkValues)
		dirty := make(map[model.WorkID]bool)
		for _, edit := range edits {
			if edit.MangaID <= 0 || edit.WorkID < 0 || !slices.Contains(workMarkFeatures, edit.Feature) ||
				len(edit.Value) > 64<<10 || !validWorkMarkValue(edit.Feature, edit.Value) {
				return fmt.Errorf("%w: invalid work mark", model.ErrInvalid)
			}
			if !existingManga[edit.MangaID] {
				return model.ErrNotFound
			}
			wid := mangaWork[edit.MangaID]
			if wid != edit.WorkID {
				return fmt.Errorf("%w: manga changed works", model.ErrConflict)
			}
			if isPresetMark(edit.Feature) {
				dismissed, ok := dismissedCache[edit.Feature]
				if !ok {
					dismissed, err = presetDismissed(ctx, tx, uid, edit.Feature)
					if err != nil {
						return err
					}
					dismissedCache[edit.Feature] = dismissed
				}
				if dismissed {
					continue
				}
			}
			var values workMarkValues
			if wid == 0 {
				values = scoped.fuseLegacy([]model.MangaID{edit.MangaID})
			} else {
				values = workValues[wid]
				if values == nil {
					work := Work{ID: wid, MangaIDs: workMembers[wid]}
					values, err = scoped.ensureWorkMarks(ctx, tx, uid, work)
					if err != nil {
						return err
					}
					workValues[wid] = values
				}
			}
			current, explicit := values[edit.Feature]
			if current == edit.Value && (explicit || wid == 0) {
				continue
			}
			if current != edit.Previous || edit.RequireUnset && explicit {
				return fmt.Errorf("%w: work mark changed", model.ErrConflict)
			}
			if wid != 0 {
				value := edit.Value
				if isPresetMark(edit.Feature) {
					if err := setPresetMark(ctx, tx, uid, edit.Feature, workMembers[wid], value); err != nil {
						return err
					}
					if value != "" {
						at, _ := presetMarkTime(value)
						value = strconv.FormatInt(at, 10)
					}
				}
				values[edit.Feature] = value
				dirty[wid] = true
			} else if err := scoped.setLegacyWorkMark(ctx, tx, uid, edit.MangaID, edit.Feature, edit.Value); err != nil {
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
