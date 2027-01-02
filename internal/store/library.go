package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

// shelfCategoryKey is the category meta the Sukimi clients use to mark their
// discard ("shelved") category.
const shelfCategoryKey = "sukimi.shelf"

// promoteShelfCategory turns a category marked by a client as its discard
// shelf into the account's discarded preset, unless the account already has
// one. The preset keeps the marker so older clients still recognize it, and
// it is excluded from library updates and automatic downloads.
func promoteShelfCategory(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.CategoryID) error {
	_, err := tx.ExecContext(ctx, `UPDATE category SET preset_key = 'discarded', icon = 'archive', in_update = 'exclude', in_download = 'exclude',
			revision = revision + 1
		WHERE user_id = ?1 AND id = ?2 AND preset_key = ''
		  AND NOT EXISTS (SELECT 1 FROM preset_dismissed WHERE user_id = ?1 AND preset_key = 'discarded')
		  AND NOT EXISTS (SELECT 1 FROM category WHERE user_id = ?1 AND preset_key = 'discarded')`, uid, id)
	return err
}

func categoryFromRow(c *model.Category, preset string, show, outside bool, raw string, revision int64) {
	c.Preset = preset
	c.ShowInBar = show
	c.AllowOutsideLibrary = outside
	c.ShelfPolicy = raw
	c.Revision = revision
}

// AddToLibrary puts a manga in the user's library; adding it again is a no-op.
func (db *DB) AddToLibrary(ctx context.Context, uid model.UserID, manga model.MangaID) error {
	_, err := db.w.ExecContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, uid, manga, now())
	if isForeignKeyViolation(err) {
		return fmt.Errorf("%w: user %d or manga %d", model.ErrNotFound, uid, manga)
	}
	return err
}

// RemoveFromLibrary drops library entries and their category links. Reading
// state is kept, so re-adding a manga restores its progress.
func (db *DB) RemoveFromLibrary(ctx context.Context, uid model.UserID, manga ...model.MangaID) error {
	if len(manga) == 0 {
		return nil
	}
	_, err := db.w.ExecContext(ctx, `DELETE FROM library_entry WHERE user_id = ? AND manga_id IN (`+placeholders(len(manga))+`)`,
		append([]any{uid}, anySlice(manga)...)...)
	return err
}

// Library lists the user's library entries, newest first.
func (db *DB) Library(ctx context.Context, uid model.UserID) ([]model.LibraryEntry, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT e.manga_id, e.added_at, cm.category_id
		FROM library_entry e
		LEFT JOIN category_manga cm ON cm.user_id = e.user_id AND cm.manga_id = e.manga_id
		LEFT JOIN category c ON c.id = cm.category_id
		WHERE e.user_id = ?
		ORDER BY e.added_at DESC, e.manga_id, c.sort`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.LibraryEntry
	for rows.Next() {
		var mid model.MangaID
		var added int64
		var cat sql.NullInt64
		if err := rows.Scan(&mid, &added, &cat); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].MangaID != mid {
			out = append(out, model.LibraryEntry{MangaID: mid, AddedAt: fromMillis(added)})
		}
		if cat.Valid {
			e := &out[len(out)-1]
			e.Categories = append(e.Categories, model.CategoryID(cat.Int64))
		}
	}
	return out, rows.Err()
}

// CreateCategory appends a category after the user's existing ones.
func (db *DB) CreateCategory(ctx context.Context, uid model.UserID, name string) (model.Category, error) {
	return db.CreateCategoryWithIcon(ctx, uid, name, "")
}

func (db *DB) CreateCategoryWithIcon(ctx context.Context, uid model.UserID, name, icon string) (model.Category, error) {
	if err := validateShelfIcon(icon); err != nil {
		return model.Category{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return model.Category{}, fmt.Errorf("%w: category name is required", model.ErrInvalid)
	}
	c := model.Category{Icon: icon, Name: name, ShowInBar: true, Revision: 1, ShelfPolicy: "{}", InUpdate: model.InclusionUnset, InDownload: model.InclusionUnset}
	err := db.w.QueryRowContext(ctx, `INSERT INTO category (user_id, name, icon, sort)
		VALUES (?1, ?2, ?3, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1))
		RETURNING id, sort`, uid, name, icon).Scan(&c.ID, &c.Sort)
	switch {
	case isUniqueViolation(err):
		return model.Category{}, fmt.Errorf("%w: category %q exists", model.ErrConflict, name)
	case isForeignKeyViolation(err):
		return model.Category{}, fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
	}
	return c, err
}

func (db *DB) Categories(ctx context.Context, uid model.UserID) ([]model.Category, error) {
	return listCategories(ctx, db.r, uid)
}

func listCategories(ctx context.Context, q querier, uid model.UserID) ([]model.Category, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, icon, sort, flags, in_update, in_download,
		preset_key, show_in_bar, allow_outside_library, shelf_policy, revision
		FROM category WHERE user_id = ? ORDER BY sort, id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Category
	for rows.Next() {
		var c model.Category
		var preset, raw string
		var show, outside int
		if err := rows.Scan(&c.ID, &c.Name, &c.Icon, &c.Sort, &c.Flags, &c.InUpdate, &c.InDownload,
			&preset, &show, &outside, &raw, &c.Revision); err != nil {
			return nil, err
		}
		categoryFromRow(&c, preset, show != 0, outside != 0, raw, c.Revision)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCategory removes one of the user's categories, its manga links and
// its meta. The manga stay in the library.
func (db *DB) DeleteCategory(ctx context.Context, uid model.UserID, id model.CategoryID) error {
	_, err := db.DeleteCategoryWithMeta(ctx, uid, id)
	return err
}

// DeleteCategoryWithMeta also reports whether the deletion affected preset
// marks or category metadata visible through meta/work-marks views.
func (db *DB) DeleteCategoryWithMeta(ctx context.Context, uid model.UserID, id model.CategoryID) (bool, error) {
	var metaChanged bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var err error
		metaChanged, err = deleteCategoryTx(ctx, tx, uid, id)
		return err
	})
	return err == nil && metaChanged, err
}

func deleteCategoryTx(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.CategoryID) (bool, error) {
	var preset string
	err := tx.QueryRowContext(ctx, `DELETE FROM category WHERE user_id = ? AND id = ? RETURNING preset_key`, uid, id).Scan(&preset)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: category %d", model.ErrNotFound, id)
	}
	if err != nil {
		return false, err
	}
	if preset != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO preset_dismissed (user_id, preset_key) VALUES (?, ?) ON CONFLICT DO NOTHING`, uid, preset); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = 'category' AND target_id = ?`, uid, id)
	if err != nil {
		return false, err
	}
	metaDeleted, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return preset != "" || metaDeleted > 0, nil
}

// SetMangaCategories replaces the categories of a manga in the user's
// library. An empty list moves it to the default category.
func (db *DB) SetMangaCategories(ctx context.Context, uid model.UserID, manga model.MangaID, cats []model.CategoryID) error {
	_, err := db.SetMangaCategoriesWithMeta(ctx, uid, manga, cats)
	return err
}

// SetMangaCategoriesWithMeta also reports whether any favorite/later preset
// membership changed.
func (db *DB) SetMangaCategoriesWithMeta(ctx context.Context, uid model.UserID, manga model.MangaID, cats []model.CategoryID) (bool, error) {
	return db.SetMangaCategoriesWithMetaExcludingSource(ctx, uid, manga, cats, 0)
}

// SetMangaCategoriesWithMetaExcludingSource behaves like
// SetMangaCategoriesWithMeta while excluding manga from excludeSource during
// library membership checks and work member expansion.
func (db *DB) SetMangaCategoriesWithMetaExcludingSource(ctx context.Context, uid model.UserID, manga model.MangaID, cats []model.CategoryID, excludeSource model.SourceID) (bool, error) {
	var metaChanged bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var inLibrary bool
		if excludeSource == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entry WHERE user_id=? AND manga_id=?)`, uid, manga).Scan(&inLibrary); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM library_entry l
				JOIN manga m ON m.id = l.manga_id
				WHERE l.user_id = ?1 AND l.manga_id = ?2 AND m.source_id != ?3
			)`, uid, manga, excludeSource).Scan(&inLibrary); err != nil {
				return err
			}
		}
		if !inLibrary {
			return fmt.Errorf("%w: manga %d is not in the library", model.ErrNotFound, manga)
		}
		members, err := expandWorkMembersExcludingSource(ctx, tx, uid, []model.MangaID{manga}, excludeSource)
		if err != nil {
			return err
		}
		metaChanged, err = replaceCategoryMembers(ctx, tx, uid, members, cats)
		return err
	})
	return err == nil && metaChanged, err
}

// maxExpandedMembers bounds one category write after expanding works, so a
// single request cannot hold the writer for long.
const maxExpandedMembers = 50_000

// expandWorkMembers resolves the given manga to every member of their works in
// one query, keeping ungrouped manga as they are.
func expandWorkMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, manga []model.MangaID) ([]model.MangaID, error) {
	return expandWorkMembersExcludingSource(ctx, tx, uid, manga, 0)
}

func expandWorkMembersExcludingSource(ctx context.Context, tx *sql.Tx, uid model.UserID, manga []model.MangaID, excludeSource model.SourceID) ([]model.MangaID, error) {
	list, err := json.Marshal(nonNil(manga))
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	if excludeSource == 0 {
		rows, err = tx.QueryContext(ctx, `SELECT DISTINCT coalesce(o.manga_id, x.value)
			FROM json_each(?2) x
			LEFT JOIN work_member w ON w.user_id = ?1 AND w.manga_id = x.value
			LEFT JOIN work_member o ON o.user_id = ?1 AND o.work_id = w.work_id
			ORDER BY 1 LIMIT ?3`, uid, string(list), maxExpandedMembers+1)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT DISTINCT m.id
			FROM json_each(?2) x
			LEFT JOIN work_member w ON w.user_id = ?1 AND w.manga_id = x.value
			LEFT JOIN work_member o ON o.user_id = ?1 AND o.work_id = w.work_id
			JOIN manga m ON m.id = coalesce(o.manga_id, x.value) AND m.source_id != ?4
			ORDER BY 1 LIMIT ?3`, uid, string(list), maxExpandedMembers+1, excludeSource)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MangaID
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > maxExpandedMembers {
		return nil, fmt.Errorf("%w: too many work members in one edit", model.ErrInvalid)
	}
	return out, nil
}

func replaceCategoryMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, members []model.MangaID, cats []model.CategoryID) (bool, error) {
	if len(members) == 0 {
		return false, model.ErrNotFound
	}
	list, err := json.Marshal(members)
	if err != nil {
		return false, err
	}
	catList, err := json.Marshal(nonNil(cats))
	if err != nil {
		return false, err
	}
	var missing int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT value FROM json_each(?2))
		WHERE value NOT IN (SELECT id FROM category WHERE user_id=?1)`, uid, string(catList)).Scan(&missing); err != nil {
		return false, err
	}
	if missing != 0 {
		return false, fmt.Errorf("%w: category is not owned by the user", model.ErrNotFound)
	}
	metaChanged, err := hasPresetMembersToDelete(ctx, tx, uid, string(list), string(catList), true)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM category_manga WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
		AND category_id NOT IN (SELECT value FROM json_each(?3))`, uid, string(list), string(catList)); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM category_external_manga WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
		AND category_id NOT IN (SELECT value FROM json_each(?3))`, uid, string(list), string(catList)); err != nil {
		return false, err
	}
	if !metaChanged && len(cats) > 0 {
		if metaChanged, err = willAddPresetMembers(ctx, tx, uid, string(list), string(catList)); err != nil {
			return false, err
		}
	}
	if err := addCategoryMembers(ctx, tx, uid, string(list), string(catList)); err != nil {
		return false, err
	}
	return metaChanged, nil
}

// addCategoryMembers adds the manga to the categories: library entries to
// category_manga, the rest to category_external_manga where it is allowed.
// Existing memberships keep their join time.
func addCategoryMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, manga, cats string) error {
	at := now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO category_manga(user_id,category_id,manga_id,added_at)
		SELECT ?1,c.value,m.value,?4 FROM json_each(?3) c CROSS JOIN json_each(?2) m
		WHERE EXISTS(SELECT 1 FROM library_entry l WHERE l.user_id=?1 AND l.manga_id=m.value)
		ON CONFLICT DO NOTHING`, uid, manga, cats, at); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at)
		SELECT ?1,k.id,m.value,?4 FROM category k CROSS JOIN json_each(?2) m
		WHERE k.user_id=?1 AND k.allow_outside_library=1 AND k.id IN (SELECT value FROM json_each(?3))
		  AND NOT EXISTS(SELECT 1 FROM library_entry l WHERE l.user_id=?1 AND l.manga_id=m.value)
		ON CONFLICT DO NOTHING`, uid, manga, cats, at)
	return err
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func anySlice[T any](s []T) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// CategoryPatch changes the given fields of a category; nil fields stay.
type CategoryPatch struct {
	Icon                *string
	Name                *string
	Flags               *int64
	InUpdate            *model.Inclusion
	InDownload          *model.Inclusion
	ShowInBar           *bool
	AllowOutsideLibrary *bool
	ShelfPolicy         map[string]bool
	Revision            *int64
}

func (db *DB) UpdateCategory(ctx context.Context, uid model.UserID, id model.CategoryID, p CategoryPatch) (model.Category, error) {
	if p.Icon != nil {
		if err := validateShelfIcon(*p.Icon); err != nil {
			return model.Category{}, err
		}
	}
	var name any
	if p.Name != nil {
		n := strings.TrimSpace(*p.Name)
		if n == "" {
			return model.Category{}, fmt.Errorf("%w: category name is required", model.ErrInvalid)
		}
		name = n
	}
	var flags any
	if p.Flags != nil {
		flags = *p.Flags
	}
	inUpdate, err := inclusion("includeInUpdate", p.InUpdate)
	if err != nil {
		return model.Category{}, err
	}
	inDownload, err := inclusion("includeInDownload", p.InDownload)
	if err != nil {
		return model.Category{}, err
	}
	hasShelfFields := p.ShowInBar != nil || p.AllowOutsideLibrary != nil || p.ShelfPolicy != nil
	if hasShelfFields && p.Revision == nil {
		return model.Category{}, fmt.Errorf("%w: shelf fields require revision", model.ErrInvalid)
	}
	policy, err := marshalShelfPolicy(p.ShelfPolicy)
	if p.ShelfPolicy == nil {
		policy = nil
	}
	if err != nil {
		return model.Category{}, err
	}
	var policyValue any
	if policy != nil {
		policyValue = string(policy)
	}
	if p.ShelfPolicy != nil {
		if allow, ok := p.ShelfPolicy["allowOutsideLibrary"]; ok {
			if p.AllowOutsideLibrary != nil && *p.AllowOutsideLibrary != allow {
				return model.Category{}, fmt.Errorf("%w: allowOutsideLibrary conflicts with shelfPolicy.allowOutsideLibrary", model.ErrInvalid)
			}
			p.AllowOutsideLibrary = &allow
		}
	}
	c := model.Category{ID: id}
	var preset, raw string
	var show, outside int
	err = db.tx(ctx, func(tx *sql.Tx) error {
		var current int64
		var presetKey string
		if err := tx.QueryRowContext(ctx, `SELECT revision, preset_key FROM category WHERE user_id=? AND id=?`, uid, id).Scan(&current, &presetKey); err != nil {
			return err
		}
		if p.Revision != nil && *p.Revision != current {
			return model.ErrConflict
		}
		if isPresetMark(presetKey) && p.AllowOutsideLibrary != nil && !*p.AllowOutsideLibrary {
			return fmt.Errorf("%w: the %s shelf keeps manga outside the library", model.ErrInvalid, presetKey)
		}
		if p.AllowOutsideLibrary != nil && !*p.AllowOutsideLibrary {
			if _, err := tx.ExecContext(ctx, `DELETE FROM category_external_manga WHERE user_id=? AND category_id=?`, uid, id); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, `UPDATE category SET name=coalesce(?,name), icon=coalesce(?,icon), flags=coalesce(?,flags),
			in_update=coalesce(?,in_update), in_download=coalesce(?,in_download),
			show_in_bar=coalesce(?,show_in_bar), allow_outside_library=coalesce(?,allow_outside_library),
			shelf_policy=coalesce(?,shelf_policy), revision=revision+1
			WHERE user_id=? AND id=? RETURNING name,icon,sort,flags,in_update,in_download,preset_key,show_in_bar,allow_outside_library,shelf_policy,revision`,
			name, p.Icon, flags, inUpdate, inDownload, boolArg(p.ShowInBar), boolArg(p.AllowOutsideLibrary), policyValue,
			uid, id).Scan(&c.Name, &c.Icon, &c.Sort, &c.Flags, &c.InUpdate, &c.InDownload, &preset, &show, &outside, &raw, &c.Revision)
	})
	if err == nil {
		categoryFromRow(&c, preset, show != 0, outside != 0, raw, c.Revision)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return c, fmt.Errorf("%w: category %d", model.ErrNotFound, id)
	case isUniqueViolation(err):
		return c, fmt.Errorf("%w: category %q exists", model.ErrConflict, deref(p.Name))
	}
	return c, err
}

func marshalShelfPolicy(raw map[string]bool) ([]byte, error) {
	if raw == nil {
		return nil, nil
	}
	allowed := map[string]func(*model.ShelfPolicy){
		"quickButton":         func(p *model.ShelfPolicy) { p.QuickButton = raw["quickButton"] },
		"pinFirst":            func(p *model.ShelfPolicy) { p.PinFirst = raw["pinFirst"] },
		"updateNotification":  func(p *model.ShelfPolicy) { p.UpdateNotification = raw["updateNotification"] },
		"showOnHome":          func(p *model.ShelfPolicy) { p.ShowOnHome = raw["showOnHome"] },
		"showContinueReading": func(p *model.ShelfPolicy) { p.ShowContinueReading = raw["showContinueReading"] },
		"showUnreadCount":     func(p *model.ShelfPolicy) { p.ShowUnreadCount = raw["showUnreadCount"] },
		"blurCovers":          func(p *model.ShelfPolicy) { p.BlurCovers = raw["blurCovers"] },
		"hideFromHome":        func(p *model.ShelfPolicy) { p.HideFromHome = raw["hideFromHome"] },
		"removeAfterRead":     func(p *model.ShelfPolicy) { p.RemoveAfterRead = raw["removeAfterRead"] },
		// The allow_outside_library column holds this one; UpdateCategory moves it there.
		"allowOutsideLibrary": func(*model.ShelfPolicy) {},
	}
	p := model.ShelfPolicy{}
	for key := range raw {
		set, ok := allowed[key]
		if !ok {
			return nil, fmt.Errorf("%w: unknown shelf policy key %q", model.ErrInvalid, key)
		}
		set(&p)
	}
	return json.Marshal(p)
}

func boolArg(v *bool) any {
	if v == nil {
		return nil
	}
	if *v {
		return 1
	}
	return 0
}

// inclusion is the column value for an optional inclusion, nil to keep it.
func inclusion(field string, v *model.Inclusion) (any, error) {
	switch {
	case v == nil:
		return nil, nil
	case !v.Valid():
		return nil, fmt.Errorf("%w: %s %q", model.ErrInvalid, field, *v)
	}
	return string(*v), nil
}

// ReorderCategories sets the order of the user's categories. ids must list
// each of them exactly once.
func (db *DB) ReorderCategories(ctx context.Context, uid model.UserID, ids []model.CategoryID) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category WHERE user_id = ?`, uid).Scan(&n); err != nil {
			return err
		}
		seen := make(map[model.CategoryID]bool, len(ids))
		for _, id := range ids {
			seen[id] = true
		}
		if len(ids) != n || len(seen) != n {
			return fmt.Errorf("%w: the order must list each of the %d categories once", model.ErrInvalid, n)
		}
		for i, id := range ids {
			res, err := tx.ExecContext(ctx, `UPDATE category SET sort = ? WHERE user_id = ? AND id = ?`, i, uid, id)
			if err != nil {
				return err
			}
			if err := requireAffected(res); err != nil {
				return fmt.Errorf("%w: category %d", model.ErrInvalid, id)
			}
		}
		return nil
	})
}

// ChangeMangaCategories puts every manga into the categories add and takes
// it out of those in remove, all or nothing. The manga must be in the
// user's library and the categories the user's.
func (db *DB) ChangeMangaCategories(ctx context.Context, uid model.UserID, manga []model.MangaID, add, remove []model.CategoryID) error {
	_, err := db.ChangeMangaCategoriesWithMeta(ctx, uid, manga, add, remove)
	return err
}

// ChangeMangaCategoriesWithMeta also reports whether any favorite/later preset
// membership changed.
func (db *DB) ChangeMangaCategoriesWithMeta(ctx context.Context, uid model.UserID, manga []model.MangaID, add, remove []model.CategoryID) (bool, error) {
	return db.ChangeMangaCategoriesWithMetaExcludingSource(ctx, uid, manga, add, remove, 0)
}

// ChangeMangaCategoriesWithMetaExcludingSource behaves like
// ChangeMangaCategoriesWithMeta while excluding manga from excludeSource during
// library membership checks and work member expansion.
func (db *DB) ChangeMangaCategoriesWithMetaExcludingSource(ctx context.Context, uid model.UserID, manga []model.MangaID, add, remove []model.CategoryID, excludeSource model.SourceID) (bool, error) {
	var metaChanged bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		expanded, err := expandWorkMembersExcludingSource(ctx, tx, uid, manga, excludeSource)
		if err != nil {
			return err
		}
		list, err := json.Marshal(nonNil(expanded))
		if err != nil {
			return err
		}
		var missing int
		original, _ := json.Marshal(nonNil(manga))
		if excludeSource == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT value FROM json_each(?2))
				WHERE value NOT IN (SELECT manga_id FROM library_entry WHERE user_id = ?1)`, uid, string(original)).Scan(&missing); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT value FROM json_each(?2))
				WHERE value NOT IN (
					SELECT l.manga_id FROM library_entry l
					JOIN manga m ON m.id = l.manga_id
					WHERE l.user_id = ?1 AND m.source_id != ?3
				)`, uid, string(original), excludeSource).Scan(&missing); err != nil {
				return err
			}
		}
		if missing > 0 {
			return fmt.Errorf("%w: %d of the manga are not in the library", model.ErrNotFound, missing)
		}
		// Removal from a category not the user's would touch nothing and
		// pass unnoticed; check both lists before changing anything.
		cats, err := json.Marshal(nonNil(append(slices.Clone(add), remove...)))
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT value FROM json_each(?2))
			WHERE value NOT IN (SELECT id FROM category WHERE user_id = ?1)`, uid, string(cats)).Scan(&missing); err != nil {
			return err
		}
		if missing > 0 {
			return fmt.Errorf("%w: %d of the categories are not the user's", model.ErrNotFound, missing)
		}
		presets, err := presetMarkCategoryIDs(ctx, tx, uid)
		if err != nil {
			return err
		}
		for _, c := range remove {
			res1, err := tx.ExecContext(ctx, `DELETE FROM category_manga WHERE user_id = ?1 AND category_id = ?2
				AND manga_id IN (SELECT value FROM json_each(?3))`, uid, c, string(list))
			if err != nil {
				return err
			}
			res2, err := tx.ExecContext(ctx, `DELETE FROM category_external_manga WHERE user_id = ?1 AND category_id = ?2
				AND manga_id IN (SELECT value FROM json_each(?3))`, uid, c, string(list))
			if err != nil {
				return err
			}
			if !metaChanged && presets[c] {
				n1, err := res1.RowsAffected()
				if err != nil {
					return err
				}
				n2, err := res2.RowsAffected()
				if err != nil {
					return err
				}
				metaChanged = n1 > 0 || n2 > 0
			}
		}
		if len(add) == 0 {
			return nil
		}
		adds, err := json.Marshal(add)
		if err != nil {
			return err
		}
		if !metaChanged && slices.ContainsFunc(add, func(c model.CategoryID) bool { return presets[c] }) {
			if metaChanged, err = willAddPresetMembers(ctx, tx, uid, string(list), string(adds)); err != nil {
				return err
			}
		}
		return addCategoryMembers(ctx, tx, uid, string(list), string(adds))
	})
	return err == nil && metaChanged, err
}
