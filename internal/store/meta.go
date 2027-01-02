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

func validMetaKey(k model.MetaKey) error {
	switch {
	case !k.Scope.Valid():
		return fmt.Errorf("%w: meta scope %q", model.ErrInvalid, k.Scope)
	case k.Scope == model.MetaGlobal && strings.HasPrefix(k.Key, WorkMarkPrefix):
		return fmt.Errorf("%w: reserved work mark key", model.ErrInvalid)
	case k.Key == "":
		return fmt.Errorf("%w: empty meta key", model.ErrInvalid)
	case k.Scope == model.MetaCategory && k.Key == presetCategoryKey:
		return fmt.Errorf("%w: reserved preset key", model.ErrInvalid)
	case (k.Scope == model.MetaGlobal) != (k.TargetID == 0):
		return fmt.Errorf("%w: global meta has no target and scoped meta needs one", model.ErrInvalid)
	}
	return nil
}

// SetMeta writes the user's meta entries in one transaction.
func (db *DB) SetMeta(ctx context.Context, uid model.UserID, entries map[model.MetaKey]string) error {
	for k := range entries {
		if err := validMetaKey(k); err != nil {
			return err
		}
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		var marked []model.CategoryID
		for k, v := range entries {
			if handled, err := writeLegacyPresetMark(ctx, tx, uid, k, v); handled || err != nil {
				if err != nil {
					return err
				}
				continue
			}
			_, err := tx.ExecContext(ctx, upsertMetaSQL, uid, k.Scope, k.TargetID, k.Key, v)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			if k.Scope == model.MetaChapter && k.Key == pageBookmarkMetaKey {
				if err := replaceBookmarkPages(ctx, tx, uid, k.TargetID, v); err != nil {
					return err
				}
			}
			if k.Scope == model.MetaCategory && k.Key == shelfCategoryKey {
				marked = append(marked, model.CategoryID(k.TargetID))
			}
		}
		// Promote the lowest marked category, as the migration does, rather
		// than whichever one the map yields first.
		if len(marked) > 0 {
			if err := promoteShelfCategory(ctx, tx, uid, slices.Min(marked)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) DeleteMeta(ctx context.Context, uid model.UserID, keys ...model.MetaKey) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		for _, k := range keys {
			if k.Scope == model.MetaGlobal && strings.HasPrefix(k.Key, WorkMarkPrefix) {
				return fmt.Errorf("%w: reserved work mark key", model.ErrInvalid)
			}
			if handled, err := writeLegacyPresetMark(ctx, tx, uid, k, ""); handled || err != nil {
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = ? AND target_id = ? AND key = ?`,
				uid, k.Scope, k.TargetID, k.Key); err != nil {
				return err
			}
			if k.Scope == model.MetaChapter && k.Key == pageBookmarkMetaKey {
				if err := replaceBookmarkPages(ctx, tx, uid, k.TargetID, ""); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// MetaFilter selects meta entries of one scope. A nil Target matches every
// target; Manga, for chapter meta, matches the chapters of that manga;
// Prefix matches keys that start with it; Keys, when not nil, lists the
// only keys that match.
type MetaFilter struct {
	Scope         model.MetaScope
	Target        *int64
	Manga         *model.MangaID
	Prefix        string
	Keys          []string
	ExcludeSource model.SourceID
}

// ListMeta lists meta entries. In global meta, legacy favorite and later
// keys and work records show the preset membership they stand for.
func (db *DB) ListMeta(ctx context.Context, uid model.UserID, f MetaFilter) (map[model.MetaKey]string, error) {
	if f.Scope != model.MetaGlobal || (f.Target != nil && *f.Target != 0) || !f.mayMatchPresetMarks() {
		out, err := listMeta(ctx, db.r, uid, f)
		if err != nil || f.Scope != model.MetaGlobal || f.ExcludeSource == 0 {
			return out, err
		}
		if err := filterExcludedGlobalMeta(ctx, db.r, uid, f.ExcludeSource, out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var out map[model.MetaKey]string
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		if out, err = listMeta(ctx, tx, uid, f); err != nil {
			return err
		}
		if f.Keys != nil {
			if err := overlayTargetedGlobalMeta(ctx, tx, uid, f, out); err != nil {
				return err
			}
			return filterExcludedGlobalMeta(ctx, tx, uid, f.ExcludeSource, out)
		}
		view, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		for k := range out {
			if presetMarkKey(k.Key) {
				delete(out, k)
			}
		}
		for key, value := range view {
			if presetMarkKey(key) && f.matchesGlobal(key) {
				out[model.MetaKey{Scope: model.MetaGlobal, Key: key}] = value
			}
		}
		return filterExcludedGlobalMeta(ctx, tx, uid, f.ExcludeSource, out)
	})
	return out, err
}

func overlayTargetedGlobalMeta(ctx context.Context, tx *sql.Tx, uid model.UserID, f MetaFilter, out map[model.MetaKey]string) error {
	type legacyTarget struct {
		key     string
		feature string
		mid     model.MangaID
	}
	var workIDs []model.WorkID
	var rawWorks map[model.WorkID]string
	var legacyTargets []legacyTarget
	var mangaIDs []model.MangaID
	seenManga := make(map[model.MangaID]bool)
	seenKey := make(map[string]bool, len(f.Keys))
	for _, key := range f.Keys {
		if seenKey[key] || !strings.HasPrefix(key, f.Prefix) {
			continue
		}
		seenKey[key] = true
		if wid, ok := parseWorkMarkKey(key); ok {
			mk := model.MetaKey{Scope: model.MetaGlobal, Key: key}
			if raw, exists := out[mk]; exists {
				if rawWorks == nil {
					rawWorks = make(map[model.WorkID]string)
				}
				rawWorks[wid] = raw
				workIDs = append(workIDs, wid)
			}
			continue
		}
		if feature, mid, ok := parseLegacyWorkMarkKey(key); ok && isPresetMark(feature) && key == legacyWorkMarkKey(feature, mid) {
			legacyTargets = append(legacyTargets, legacyTarget{key: key, feature: feature, mid: mid})
			if !seenManga[mid] {
				seenManga[mid] = true
				mangaIDs = append(mangaIDs, mid)
			}
		}
	}
	for k := range out {
		if presetMarkKey(k.Key) {
			delete(out, k)
		}
	}
	if len(workIDs) == 0 && len(legacyTargets) == 0 {
		return nil
	}
	var membersByWork map[model.WorkID][]model.MangaID
	if len(workIDs) > 0 {
		var err error
		membersByWork, err = workMemberListsByWorkIDs(ctx, tx, uid, workIDs)
		if err != nil {
			return err
		}
		for _, members := range membersByWork {
			for _, mid := range members {
				if !seenManga[mid] {
					seenManga[mid] = true
					mangaIDs = append(mangaIDs, mid)
				}
			}
		}
	}
	var times map[model.MangaID]map[string]int64
	if len(mangaIDs) > 0 {
		var err error
		times, err = presetMarkTimes(ctx, tx, uid, mangaIDs)
		if err != nil {
			return err
		}
	}
	for _, lt := range legacyTargets {
		if at, ok := times[lt.mid][lt.feature]; ok {
			out[model.MetaKey{Scope: model.MetaGlobal, Key: lt.key}] = strconv.FormatInt(at, 10)
		}
	}
	for _, wid := range workIDs {
		key := workMarkKey(wid)
		raw := rawWorks[wid]
		values, err := decodeWorkMarks(raw)
		if err != nil {
			// A broken record stays for its readers to report.
			out[model.MetaKey{Scope: model.MetaGlobal, Key: key}] = raw
			continue
		}
		overlayWorkPresetMarks(values, membersByWork[wid], times)
		data, err := json.Marshal(values)
		if err != nil {
			return err
		}
		out[model.MetaKey{Scope: model.MetaGlobal, Key: key}] = string(data)
	}
	return nil
}

// mayMatchPresetMarks reports whether the filter can select a legacy
// favorite or later key or a work record, so other reads skip the overlay.
func (f MetaFilter) mayMatchPresetMarks() bool {
	if f.Keys != nil {
		return slices.ContainsFunc(f.Keys, presetMarkKey)
	}
	for _, p := range []string{"sukimi.favorite.", "sukimi.later.", WorkMarkPrefix} {
		if strings.HasPrefix(p, f.Prefix) || strings.HasPrefix(f.Prefix, p) {
			return true
		}
	}
	return false
}

func (f MetaFilter) matchesGlobal(key string) bool {
	return (f.Target == nil || *f.Target == 0) && strings.HasPrefix(key, f.Prefix) &&
		(f.Keys == nil || slices.Contains(f.Keys, key))
}

func listMeta(ctx context.Context, db querier, uid model.UserID, f MetaFilter) (map[model.MetaKey]string, error) {
	if !f.Scope.Valid() {
		return nil, fmt.Errorf("%w: meta scope %q", model.ErrInvalid, f.Scope)
	}
	if f.Manga != nil && f.Scope != model.MetaChapter {
		return nil, fmt.Errorf("%w: only chapter meta is filtered by manga", model.ErrInvalid)
	}
	if f.Keys != nil && len(f.Keys) == 0 {
		return map[model.MetaKey]string{}, nil
	}
	q := `SELECT target_id, key, value FROM user_meta WHERE user_id = ? AND scope = ?`
	args := make([]any, 0, 4+min(len(f.Keys), smallInListLimit))
	args = append(args, uid, f.Scope)
	if f.Target != nil {
		q += ` AND target_id = ?`
		args = append(args, *f.Target)
	} else if f.Scope == model.MetaGlobal {
		q += ` AND target_id = 0`
	}
	if f.Prefix != "" {
		q += ` AND substr(key, 1, length(?)) = ?`
		args = append(args, f.Prefix, f.Prefix)
	}
	if f.Manga != nil {
		q += ` AND target_id IN (SELECT id FROM chapter WHERE manga_id = ?)`
		args = append(args, *f.Manga)
	}
	if f.ExcludeSource != 0 {
		switch f.Scope {
		case model.MetaManga:
			q += ` AND target_id NOT IN (SELECT id FROM manga WHERE source_id = ?)`
			args = append(args, f.ExcludeSource)
		case model.MetaChapter:
			q += ` AND target_id NOT IN (SELECT c.id FROM chapter c JOIN manga m ON m.id = c.manga_id WHERE m.source_id = ?)`
			args = append(args, f.ExcludeSource)
		}
	}
	if f.Keys != nil {
		if len(f.Keys) == 1 {
			q += ` AND key = ?`
			args = append(args, f.Keys[0])
		} else if len(f.Keys) <= smallInListLimit {
			q += ` AND key IN (` + sqlPlaceholders(len(f.Keys)) + `)`
			for _, k := range f.Keys {
				args = append(args, k)
			}
		} else {
			keys, err := json.Marshal(f.Keys)
			if err != nil {
				return nil, err
			}
			q += ` AND key IN (SELECT value FROM json_each(?))`
			args = append(args, string(keys))
		}
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.MetaKey]string{}
	for rows.Next() {
		k := model.MetaKey{Scope: f.Scope}
		var v string
		if err := rows.Scan(&k.TargetID, &k.Key, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// filterExcludedGlobalMeta removes global meta keys that reference manga in
// excludeSource (legacy work mark keys), works whose members all belong to
// excludeSource, or work link undo records that reference any manga in
// excludeSource (directly in their JSON or via the work's current members) or
// cannot be decoded safely.
func filterExcludedGlobalMeta(ctx context.Context, q querier, uid model.UserID, excludeSource model.SourceID, out map[model.MetaKey]string) error {
	if excludeSource == 0 || len(out) == 0 {
		return nil
	}
	type legacyEntry struct {
		key model.MetaKey
		mid model.MangaID
	}
	type workEntry struct {
		key model.MetaKey
		wid model.WorkID
	}
	type linkEntry struct {
		key      model.MetaKey
		wid      model.WorkID
		mangaIDs []model.MangaID
	}
	var legacy []legacyEntry
	var mangaIDs []model.MangaID
	seenManga := map[model.MangaID]bool{}
	var works []workEntry
	var links []linkEntry
	var workIDs []model.WorkID
	seenWork := map[model.WorkID]bool{}

	addManga := func(id model.MangaID) {
		if id > 0 && !seenManga[id] {
			seenManga[id] = true
			mangaIDs = append(mangaIDs, id)
		}
	}
	addWork := func(id model.WorkID) {
		if id > 0 && !seenWork[id] {
			seenWork[id] = true
			workIDs = append(workIDs, id)
		}
	}

	for k, raw := range out {
		if mid, ok := LegacyWorkMarkMangaID(k); ok {
			legacy = append(legacy, legacyEntry{key: k, mid: mid})
			addManga(mid)
			continue
		}
		if wid, ok := parseWorkMarkKey(k.Key); ok {
			works = append(works, workEntry{key: k, wid: wid})
			addWork(wid)
			continue
		}
		if wid, ok := parseWorkLinkKey(k.Key); ok {
			var rec workLinkUndo
			if err := json.Unmarshal([]byte(raw), &rec); err != nil {
				// Fail closed on corrupt undo payloads so hidden local IDs cannot leak.
				delete(out, k)
				continue
			}
			var refs []model.MangaID
			collect := func(w Work) {
				if w.PrimaryMangaID > 0 {
					refs = append(refs, w.PrimaryMangaID)
					addManga(w.PrimaryMangaID)
				}
				for _, mid := range w.MangaIDs {
					if mid > 0 {
						refs = append(refs, mid)
						addManga(mid)
					}
				}
			}
			collect(rec.Previous)
			collect(rec.Other)
			links = append(links, linkEntry{key: k, wid: wid, mangaIDs: refs})
			addWork(wid)
		}
	}

	if len(mangaIDs) > 0 {
		query := `SELECT id FROM manga WHERE source_id = ?`
		args := make([]any, 0, 1+min(len(mangaIDs), smallInListLimit))
		args = append(args, excludeSource)
		if len(mangaIDs) == 1 {
			query += ` AND id = ?`
			args = append(args, mangaIDs[0])
		} else if len(mangaIDs) <= smallInListLimit {
			query += ` AND id IN (` + sqlPlaceholders(len(mangaIDs)) + `)`
			for _, id := range mangaIDs {
				args = append(args, id)
			}
		} else {
			list, err := json.Marshal(mangaIDs)
			if err != nil {
				return err
			}
			query += ` AND id IN (SELECT value FROM json_each(?))`
			args = append(args, string(list))
		}
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		excluded := map[model.MangaID]bool{}
		for rows.Next() {
			var id model.MangaID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			excluded[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range legacy {
			if excluded[e.mid] {
				delete(out, e.key)
			}
		}
		for _, l := range links {
			for _, mid := range l.mangaIDs {
				if excluded[mid] {
					delete(out, l.key)
					break
				}
			}
		}
	}

	if len(workIDs) > 0 {
		query := `SELECT wm.work_id, count(*), count(*) FILTER (WHERE m.source_id != ?)
			FROM work_member wm JOIN manga m ON m.id = wm.manga_id
			WHERE wm.user_id = ?`
		args := make([]any, 0, 2+min(len(workIDs), smallInListLimit))
		args = append(args, excludeSource, uid)
		if len(workIDs) == 1 {
			query += ` AND wm.work_id = ?`
			args = append(args, workIDs[0])
		} else if len(workIDs) <= smallInListLimit {
			query += ` AND wm.work_id IN (` + sqlPlaceholders(len(workIDs)) + `)`
			for _, id := range workIDs {
				args = append(args, id)
			}
		} else {
			list, err := json.Marshal(workIDs)
			if err != nil {
				return err
			}
			query += ` AND wm.work_id IN (SELECT value FROM json_each(?))`
			args = append(args, string(list))
		}
		query += ` GROUP BY wm.work_id`
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		hiddenWorks := map[model.WorkID]bool{}
		worksWithExcluded := map[model.WorkID]bool{}
		for rows.Next() {
			var wid model.WorkID
			var total, visible int
			if err := rows.Scan(&wid, &total, &visible); err != nil {
				rows.Close()
				return err
			}
			if total > 0 && visible == 0 {
				hiddenWorks[wid] = true
			}
			if total > visible {
				worksWithExcluded[wid] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, w := range works {
			if hiddenWorks[w.wid] {
				delete(out, w.key)
			}
		}
		for _, l := range links {
			if worksWithExcluded[l.wid] {
				delete(out, l.key)
			}
		}
	}
	return nil
}
