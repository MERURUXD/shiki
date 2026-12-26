package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

// Favorite and later are memberships of the account's preset shelves; the
// join time is the mark's time. The work mark records and the legacy
// per-manga keys that clients still read and write are views of that
// membership: overlayPresetMarks rewrites them on every read, and the
// writers turn mark edits into membership edits. A stored work record keeps
// only an explicit clear ("") of these features, so RequireUnset can still
// tell a cleared work from one that never had the mark.
var presetMarkFeatures = []string{"favorite", "later"}

func isPresetMark(feature string) bool { return feature == "favorite" || feature == "later" }

func isCanonicalLegacyWorkMarkID(raw string) bool {
	n, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && n > 0 && n <= maxLegacyWorkMarkID && strconv.FormatInt(n, 10) == raw
}

// MetaKeyAffectsLibrary reports whether writing (write == true) or deleting
// (write == false) k can affect library categories, preset memberships, or
// smart shelf evaluation results.
func MetaKeyAffectsLibrary(k model.MetaKey, write bool) bool {
	switch k.Scope {
	case model.MetaGlobal:
		if _, _, ok := parseLegacyWorkMarkKey(k.Key); ok {
			return true
		}
		if rest, ok := strings.CutPrefix(k.Key, "sukimi.nsfw."); ok {
			if raw, ok := strings.CutPrefix(rest, "c."); ok {
				return isCanonicalLegacyWorkMarkID(raw)
			}
			if raw, ok := strings.CutPrefix(rest, "s."); ok {
				return isCanonicalLegacyWorkMarkID(raw)
			}
		}
		return false
	case model.MetaCategory:
		return write && k.Key == shelfCategoryKey
	default:
		return false
	}
}

func presetMarkCategoryIDs(ctx context.Context, q querier, uid model.UserID) (map[model.CategoryID]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM category WHERE user_id = ? AND preset_key IN ('favorite', 'later')`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[model.CategoryID]bool, 2)
	for rows.Next() {
		var id model.CategoryID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// hasPresetMembersToDelete reports whether deleting memberships for membersJSON
// where category_id is IN (exclude == false) or NOT IN (exclude == true)
// catsJSON would remove at least one favorite/later preset membership.
func hasPresetMembersToDelete(ctx context.Context, q querier, uid model.UserID, membersJSON, catsJSON string, exclude bool) (bool, error) {
	op := "IN"
	if exclude {
		op = "NOT IN"
	}
	var affected bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM category_manga cm
			JOIN category c ON c.user_id = cm.user_id AND c.id = cm.category_id
			WHERE cm.user_id = ?1 AND c.preset_key IN ('favorite', 'later')
			  AND cm.manga_id IN (SELECT value FROM json_each(?2))
			  AND cm.category_id `+op+` (SELECT value FROM json_each(?3))
		) OR EXISTS (
			SELECT 1 FROM category_external_manga cm
			JOIN category c ON c.user_id = cm.user_id AND c.id = cm.category_id
			WHERE cm.user_id = ?1 AND c.preset_key IN ('favorite', 'later')
			  AND cm.manga_id IN (SELECT value FROM json_each(?2))
			  AND cm.category_id `+op+` (SELECT value FROM json_each(?3))
		)`, uid, membersJSON, catsJSON).Scan(&affected)
	return affected, err
}

// willAddPresetMembers reports whether adding membersJSON to catsJSON would
// insert at least one new favorite/later preset membership.
func willAddPresetMembers(ctx context.Context, q querier, uid model.UserID, membersJSON, catsJSON string) (bool, error) {
	var affected bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM category c CROSS JOIN json_each(?2) m
			WHERE c.user_id = ?1 AND c.preset_key IN ('favorite', 'later')
			  AND c.id IN (SELECT value FROM json_each(?3))
			  AND EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = ?1 AND l.manga_id = m.value)
			  AND NOT EXISTS (SELECT 1 FROM category_manga cm WHERE cm.user_id = ?1 AND cm.category_id = c.id AND cm.manga_id = m.value)
		) OR EXISTS (
			SELECT 1 FROM category c CROSS JOIN json_each(?2) m
			WHERE c.user_id = ?1 AND c.preset_key IN ('favorite', 'later')
			  AND c.allow_outside_library = 1
			  AND c.id IN (SELECT value FROM json_each(?3))
			  AND NOT EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = ?1 AND l.manga_id = m.value)
			  AND NOT EXISTS (SELECT 1 FROM category_external_manga cm WHERE cm.user_id = ?1 AND cm.category_id = c.id AND cm.manga_id = m.value)
		)`, uid, membersJSON, catsJSON).Scan(&affected)
	return affected, err
}

// presetMarkKey reports whether a global meta key is a view the preset
// membership is the truth of: a legacy favorite or later key, or a work
// record.
func presetMarkKey(key string) bool {
	if f, _, ok := parseLegacyWorkMarkKey(key); ok {
		return isPresetMark(f)
	}
	_, ok := parseWorkMarkKey(key)
	return ok
}

func parseWorkMarkKey(key string) (model.WorkID, bool) {
	raw, ok := strings.CutPrefix(key, WorkMarkPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0, false
	}
	return model.WorkID(n), true
}

// presetMarkTime is the join time a mark value stands for. Clients write
// JavaScript millisecond times, possibly fractional.
func presetMarkTime(value string) (int64, error) {
	at, ok := legacyWorkMarkNumber(value)
	if !ok || at < 0 {
		return 0, fmt.Errorf("%w: invalid mark time", model.ErrInvalid)
	}
	return int64(min(math.Floor(at), maxLegacyWorkMarkID)), nil
}

func markPreset(ctx context.Context, q querier, uid model.UserID, feature string) (model.CategoryID, bool, error) {
	var id model.CategoryID
	err := q.QueryRowContext(ctx, `SELECT id FROM category WHERE user_id = ? AND preset_key = ?`, uid, feature).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// Migration 39 also needs numbered names, before icons and dismissals exist.
func insertNamedPreset(ctx context.Context, tx *sql.Tx, uid model.UserID, feature, base, statement string) (model.CategoryID, error) {
	var id model.CategoryID
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s %d", base, n)
		}
		err := tx.QueryRowContext(ctx, statement, uid, name, feature).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if isForeignKeyViolation(err) {
			return 0, fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
		}
		return id, err
	}
}

// setPresetMark sets or, with an empty value, clears a mark on the manga.
// Setting it makes the value the join time, in the library table or outside
// it as each manga is in the library or not. Manga that no longer exist
// are skipped, as legacy keys may name them.
func setPresetMark(ctx context.Context, tx *sql.Tx, uid model.UserID, feature string, manga []model.MangaID, value string) error {
	var id model.CategoryID
	var err error
	if value == "" {
		id, _, err = markPreset(ctx, tx, uid, feature)
	} else {
		id, err = ensureMarkPreset(ctx, tx, uid, feature)
	}
	if err != nil || id == 0 {
		return err
	}
	return writePresetMembers(ctx, tx, uid, id, manga, value)
}

func writePresetMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.CategoryID, manga []model.MangaID, value string) error {
	raw, err := json.Marshal(manga)
	if err != nil {
		return err
	}
	list := string(raw)
	if value == "" {
		return deletePresetMembers(ctx, tx, uid, id, list)
	}
	at, err := presetMarkTime(value)
	if err != nil {
		return err
	}
	// A stray row in the other table must not outlive the new time.
	if err := deletePresetMembers(ctx, tx, uid, id, list); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id, added_at)
		SELECT ?1, ?2, m.value, ?4 FROM json_each(?3) m
		WHERE EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = ?1 AND l.manga_id = m.value)
		ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = excluded.added_at`,
		uid, id, list, at); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO category_external_manga (user_id, category_id, manga_id, added_at)
		SELECT ?1, ?2, m.value, ?4 FROM json_each(?3) m
		WHERE EXISTS (SELECT 1 FROM manga WHERE id = m.value)
		  AND NOT EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = ?1 AND l.manga_id = m.value)
		ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = excluded.added_at`,
		uid, id, list, at)
	return err
}

func deletePresetMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.CategoryID, manga string) error {
	for _, table := range []string{"category_manga", "category_external_manga"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE user_id = ?1 AND category_id = ?2
			AND manga_id IN (SELECT value FROM json_each(?3))`, uid, id, manga); err != nil {
			return err
		}
	}
	return nil
}

// writeLegacyPresetMark applies a client's write of a legacy favorite or
// later key, or an empty value for its removal, to that manga's membership.
// A grouped manga's own membership counts towards its work's mark and stays
// with it through undo. It reports false for any other key, which the
// caller stores as meta.
func writeLegacyPresetMark(ctx context.Context, tx *sql.Tx, uid model.UserID, k model.MetaKey, value string) (bool, error) {
	if k.Scope != model.MetaGlobal {
		return false, nil
	}
	feature, mid, ok := parseLegacyWorkMarkKey(k.Key)
	if !ok || !isPresetMark(feature) {
		return false, nil
	}
	// Keys written before the move may still be stored under any alias.
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0 AND key = ?`,
		uid, k.Key); err != nil {
		return true, err
	}
	return true, setPresetMark(ctx, tx, uid, feature, []model.MangaID{mid}, value)
}

const smallInListLimit = 64

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(2*n - 1)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	return b.String()
}

func sqlNumberedPlaceholders(start, n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(4 * n)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		b.WriteString(strconv.Itoa(start + i))
	}
	return b.String()
}

// presetMarkTimes reads the join times of the mark presets, of the given
// manga or, for nil, all of them.
func presetMarkTimes(ctx context.Context, q querier, uid model.UserID, manga []model.MangaID) (map[model.MangaID]map[string]int64, error) {
	if manga != nil && len(manga) == 0 {
		return map[model.MangaID]map[string]int64{}, nil
	}
	args := make([]any, 0, 1+min(len(manga), smallInListLimit))
	args = append(args, uid)
	filter := ""
	if manga != nil {
		if len(manga) == 1 {
			filter = ` AND x.manga_id = ?2`
			args = append(args, manga[0])
		} else if len(manga) <= smallInListLimit {
			filter = ` AND x.manga_id IN (` + sqlNumberedPlaceholders(2, len(manga)) + `)`
			for _, id := range manga {
				args = append(args, id)
			}
		} else {
			list, err := json.Marshal(manga)
			if err != nil {
				return nil, err
			}
			filter = ` AND x.manga_id IN (SELECT value FROM json_each(?2))`
			args = append(args, string(list))
		}
	}
	// Start from the two presets, so only their members are read.
	part := func(table string) string {
		return `SELECT x.manga_id, c.preset_key, x.added_at FROM category c
			CROSS JOIN ` + table + ` x
			WHERE c.user_id = ?1 AND c.preset_key <> '' AND c.preset_key IN ('favorite', 'later')
			  AND x.user_id = ?1 AND x.category_id = c.id` + filter
	}
	query := part("category_manga") + " UNION ALL " + part("category_external_manga")
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.MangaID]map[string]int64{}
	for rows.Next() {
		var mid model.MangaID
		var feature string
		var at int64
		if err := rows.Scan(&mid, &feature, &at); err != nil {
			return nil, err
		}
		if out[mid] == nil {
			out[mid] = map[string]int64{}
		}
		// A stray row in both tables reads as its latest time.
		if prev, ok := out[mid][feature]; !ok || at > prev {
			out[mid][feature] = at
		}
	}
	return out, rows.Err()
}

// overlayPresetMarks rewrites the favorite and later views in global meta
// from the presets: a legacy key for each member manga, and in each work
// record the latest join time among the work's members. A record keeps an
// explicit clear only while no member is in the preset. manga limits the
// rewrite to those manga, which must cover the members of every record in
// meta; nil rewrites all of the user's.
func overlayPresetMarks(ctx context.Context, q querier, uid model.UserID, meta map[string]string, manga []model.MangaID) error {
	times, err := presetMarkTimes(ctx, q, uid, manga)
	if err != nil {
		return err
	}
	for key := range meta {
		if f, _, ok := parseLegacyWorkMarkKey(key); ok && isPresetMark(f) {
			delete(meta, key)
		}
	}
	for mid, features := range times {
		for f, at := range features {
			meta[legacyWorkMarkKey(f, mid)] = strconv.FormatInt(at, 10)
		}
	}
	works := map[model.WorkID]bool{}
	for key := range meta {
		if id, ok := parseWorkMarkKey(key); ok {
			works[id] = true
		}
	}
	if len(works) == 0 {
		return nil
	}
	members, err := workMemberLists(ctx, q, uid, manga)
	if err != nil {
		return err
	}
	for id := range works {
		key := workMarkKey(id)
		// Without every member's times the record cannot be judged.
		if manga != nil && slices.ContainsFunc(members[id], func(m model.MangaID) bool { return !slices.Contains(manga, m) }) {
			continue
		}
		values, err := decodeWorkMarks(meta[key])
		if err != nil {
			// A broken record stays for its readers to report.
			continue
		}
		overlayWorkPresetMarks(values, members[id], times)
		data, err := json.Marshal(values)
		if err != nil {
			return err
		}
		meta[key] = string(data)
	}
	return nil
}

func overlayWorkPresetMarks(values workMarkValues, members []model.MangaID, times map[model.MangaID]map[string]int64) {
	for _, f := range presetMarkFeatures {
		best := int64(-1)
		for _, mid := range members {
			if at, ok := times[mid][f]; ok && at > best {
				best = at
			}
		}
		switch {
		case best >= 0:
			values[f] = strconv.FormatInt(best, 10)
		case values[f] != "":
			delete(values, f)
		}
	}
}

func workMemberLists(ctx context.Context, q querier, uid model.UserID, manga []model.MangaID) (map[model.WorkID][]model.MangaID, error) {
	if manga != nil && len(manga) == 0 {
		return map[model.WorkID][]model.MangaID{}, nil
	}
	query := `SELECT work_id, manga_id FROM work_member WHERE user_id = ?1`
	args := make([]any, 0, 1+min(len(manga), smallInListLimit))
	args = append(args, uid)
	if manga != nil {
		if len(manga) == 1 {
			query += ` AND work_id = (SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id = ?2)`
			args = append(args, manga[0])
		} else if len(manga) <= smallInListLimit {
			query += ` AND work_id IN (SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id IN (` + sqlNumberedPlaceholders(2, len(manga)) + `))`
			for _, id := range manga {
				args = append(args, id)
			}
		} else {
			list, err := json.Marshal(manga)
			if err != nil {
				return nil, err
			}
			query += ` AND work_id IN (SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id IN (SELECT value FROM json_each(?2)))`
			args = append(args, string(list))
		}
	}
	query += ` ORDER BY work_id, manga_id`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.WorkID][]model.MangaID{}
	for rows.Next() {
		var w model.WorkID
		var m model.MangaID
		if err := rows.Scan(&w, &m); err != nil {
			return nil, err
		}
		out[w] = append(out[w], m)
	}
	return out, rows.Err()
}

func workMemberListsByWorkIDs(ctx context.Context, q querier, uid model.UserID, workIDs []model.WorkID) (map[model.WorkID][]model.MangaID, error) {
	if len(workIDs) == 0 {
		return map[model.WorkID][]model.MangaID{}, nil
	}
	query := `SELECT work_id, manga_id FROM work_member WHERE user_id = ?1`
	args := make([]any, 0, 1+min(len(workIDs), smallInListLimit))
	args = append(args, uid)
	if len(workIDs) == 1 {
		query += ` AND work_id = ?2`
		args = append(args, workIDs[0])
	} else if len(workIDs) <= smallInListLimit {
		query += ` AND work_id IN (` + sqlNumberedPlaceholders(2, len(workIDs)) + `)`
		for _, id := range workIDs {
			args = append(args, id)
		}
	} else {
		list, err := json.Marshal(workIDs)
		if err != nil {
			return nil, err
		}
		query += ` AND work_id IN (SELECT value FROM json_each(?2))`
		args = append(args, string(list))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.WorkID][]model.MangaID{}
	for rows.Next() {
		var w model.WorkID
		var m model.MangaID
		if err := rows.Scan(&w, &m); err != nil {
			return nil, err
		}
		out[w] = append(out[w], m)
	}
	return out, rows.Err()
}

// Shiki backups identify presets independently of their editable names.
const presetCategoryKey = "shiki.preset"

func importPresetCategory(ctx context.Context, tx *sql.Tx, uid model.UserID, key string, legacyDiscard bool) (model.CategoryID, error) {
	if isPresetMark(key) || key == "discarded" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM preset_dismissed WHERE user_id = ? AND preset_key = ?`, uid, key); err != nil {
			return 0, err
		}
		return ensureMarkPreset(ctx, tx, uid, key)
	}
	if legacyDiscard {
		id, _, err := markPreset(ctx, tx, uid, "discarded")
		return id, err
	}
	return 0, nil
}

// keepWorkPresetMarks keeps a work's favorite and later marks on its
// remaining members when the members that held them leave. Remaining members
// that already hold a mark keep their own join times, and a mark one of them
// holds changes nothing.
func keepWorkPresetMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, remaining []model.MangaID, values workMarkValues) error {
	if len(remaining) == 0 {
		return nil
	}
	times, err := presetMarkTimes(ctx, tx, uid, remaining)
	if err != nil {
		return err
	}
	for _, f := range presetMarkFeatures {
		v := values[f]
		if v == "" || slices.ContainsFunc(remaining, func(id model.MangaID) bool { _, ok := times[id][f]; return ok }) {
			continue
		}
		if err := setPresetMark(ctx, tx, uid, f, remaining, v); err != nil {
			return err
		}
	}
	return nil
}

// storedWorkMarks is what a work record keeps of its values: the membership
// holds set favorite and later marks.
func storedWorkMarks(values workMarkValues) workMarkValues {
	stored := maps.Clone(values)
	for _, f := range presetMarkFeatures {
		if stored[f] != "" {
			delete(stored, f)
		}
	}
	return stored
}

// backfillMarkPresets moves the favorite and later marks stored as global
// meta onto the presets, once, after the migration that starts it. A work
// record decides for its work, as it did for readers; legacy keys decide for
// ungrouped manga and for works without a record.
func backfillMarkPresets(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT user_id FROM user_meta WHERE scope = 'global' AND target_id = 0
		AND (key GLOB 'sukimi.favorite.*' OR key GLOB 'sukimi.later.*' OR key GLOB 'sukimi.work.*')`)
	if err != nil {
		return err
	}
	var users []model.UserID
	for rows.Next() {
		var uid model.UserID
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return err
		}
		users = append(users, uid)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, uid := range users {
		if err := backfillUserMarkPresets(ctx, tx, uid); err != nil {
			return fmt.Errorf("user %d: %w", uid, err)
		}
	}
	return nil
}

// Migration 39 must work against its original schema. Migration 43 fills
// in the icons and policy of any presets created here.
func migration39Preset(ctx context.Context, tx *sql.Tx, uid model.UserID, key string) (model.CategoryID, error) {
	if id, ok, err := markPreset(ctx, tx, uid, key); ok || err != nil {
		return id, err
	}
	names := map[string]string{"favorite": "特别关心", "later": "稍后再看"}
	return insertNamedPreset(ctx, tx, uid, key, names[key], `INSERT INTO category (user_id, name, sort, preset_key, allow_outside_library)
		VALUES (?1, ?2, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1), ?3, 1)
		ON CONFLICT (user_id, name) DO NOTHING RETURNING id`)
}

func backfillUserMarkPresets(ctx context.Context, tx *sql.Tx, uid model.UserID) error {
	raw, err := storedGlobalMarks(ctx, tx, uid)
	if err != nil {
		return err
	}
	groups, err := readWorkMarkGroups(ctx, tx, uid)
	if err != nil {
		return err
	}
	grouped := map[model.MangaID]bool{}
	ids := map[string]model.CategoryID{}
	set := func(members []model.MangaID, values workMarkValues) error {
		for _, f := range presetMarkFeatures {
			v := values[f]
			if v == "" || !validWorkMarkValue(f, v) {
				continue
			}
			if ids[f] == 0 {
				id, err := migration39Preset(ctx, tx, uid, f)
				if err != nil {
					return err
				}
				ids[f] = id
			}
			if err := writePresetMembers(ctx, tx, uid, ids[f], members, v); err != nil {
				return err
			}
		}
		return nil
	}
	for _, g := range groups {
		for _, mid := range g.MangaIDs {
			grouped[mid] = true
		}
		record, ok := raw[workMarkKey(g.ID)]
		if !ok {
			if err := set(g.MangaIDs, fuseLegacyWorkMarks(g.MangaIDs, raw)); err != nil {
				return err
			}
			continue
		}
		values, err := decodeWorkMarks(record)
		if err != nil {
			// Readers reject a broken record; keep its members' legacy marks
			// rather than drop them with the keys.
			if err := set(g.MangaIDs, fuseLegacyWorkMarks(g.MangaIDs, raw)); err != nil {
				return err
			}
			continue
		}
		if err := set(g.MangaIDs, values); err != nil {
			return err
		}
		if err := putWorkMarkValues(ctx, tx, uid, g.ID, values); err != nil {
			return err
		}
	}
	legacy := map[model.MangaID]map[string]string{}
	for key, value := range raw {
		f, mid, ok := parseLegacyWorkMarkKey(key)
		if !ok || !isPresetMark(f) {
			continue
		}
		if err := deleteGlobalMark(ctx, tx, uid, key); err != nil {
			return err
		}
		if grouped[mid] {
			continue
		}
		if legacy[mid] == nil {
			legacy[mid] = map[string]string{}
		}
		legacy[mid][key] = value
	}
	for mid, keys := range legacy {
		if err := set([]model.MangaID{mid}, fuseLegacyWorkMarks([]model.MangaID{mid}, keys)); err != nil {
			return err
		}
	}
	return nil
}
