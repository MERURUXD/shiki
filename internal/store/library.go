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
	name = strings.TrimSpace(name)
	if name == "" {
		return model.Category{}, fmt.Errorf("%w: category name is required", model.ErrInvalid)
	}
	c := model.Category{Name: name, InUpdate: model.InclusionUnset, InDownload: model.InclusionUnset}
	err := db.w.QueryRowContext(ctx, `INSERT INTO category (user_id, name, sort)
		VALUES (?1, ?2, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1))
		RETURNING id, sort`, uid, name).Scan(&c.ID, &c.Sort)
	switch {
	case isUniqueViolation(err):
		return model.Category{}, fmt.Errorf("%w: category %q exists", model.ErrConflict, name)
	case isForeignKeyViolation(err):
		return model.Category{}, fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
	}
	return c, err
}

func (db *DB) Categories(ctx context.Context, uid model.UserID) ([]model.Category, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT id, name, sort, flags, in_update, in_download FROM category WHERE user_id = ? ORDER BY sort, id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Category
	for rows.Next() {
		var c model.Category
		if err := rows.Scan(&c.ID, &c.Name, &c.Sort, &c.Flags, &c.InUpdate, &c.InDownload); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCategory removes one of the user's categories, its manga links and
// its meta. The manga stay in the library.
func (db *DB) DeleteCategory(ctx context.Context, uid model.UserID, id model.CategoryID) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM category WHERE user_id = ? AND id = ?`, uid, id)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = 'category' AND target_id = ?`, uid, id)
		return err
	})
}

// SetMangaCategories replaces the categories of a manga in the user's
// library. An empty list moves it to the default category.
func (db *DB) SetMangaCategories(ctx context.Context, uid model.UserID, manga model.MangaID, cats []model.CategoryID) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		var inLibrary bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM library_entry WHERE user_id = ? AND manga_id = ?)`,
			uid, manga).Scan(&inLibrary); err != nil {
			return err
		}
		if !inLibrary {
			return fmt.Errorf("%w: manga %d is not in the library", model.ErrNotFound, manga)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM category_manga WHERE user_id = ? AND manga_id = ?`, uid, manga); err != nil {
			return err
		}
		for _, c := range cats {
			_, err := tx.ExecContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, ?, ?)
				ON CONFLICT DO NOTHING`, uid, c, manga)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: category %d", model.ErrNotFound, c)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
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
	Name       *string
	Flags      *int64
	InUpdate   *model.Inclusion
	InDownload *model.Inclusion
}

func (db *DB) UpdateCategory(ctx context.Context, uid model.UserID, id model.CategoryID, p CategoryPatch) (model.Category, error) {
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
	c := model.Category{ID: id}
	err = db.w.QueryRowContext(ctx, `UPDATE category SET name = coalesce(?, name), flags = coalesce(?, flags),
		in_update = coalesce(?, in_update), in_download = coalesce(?, in_download)
		WHERE user_id = ? AND id = ? RETURNING name, sort, flags, in_update, in_download`,
		name, flags, inUpdate, inDownload, uid, id).
		Scan(&c.Name, &c.Sort, &c.Flags, &c.InUpdate, &c.InDownload)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return c, fmt.Errorf("%w: category %d", model.ErrNotFound, id)
	case isUniqueViolation(err):
		return c, fmt.Errorf("%w: category %q exists", model.ErrConflict, deref(p.Name))
	}
	return c, err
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
	return db.tx(ctx, func(tx *sql.Tx) error {
		list, err := json.Marshal(manga)
		if err != nil {
			return err
		}
		var missing int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT value FROM json_each(?2))
			WHERE value NOT IN (SELECT manga_id FROM library_entry WHERE user_id = ?1)`, uid, string(list)).Scan(&missing); err != nil {
			return err
		}
		if missing > 0 {
			return fmt.Errorf("%w: %d of the manga are not in the library", model.ErrNotFound, missing)
		}
		// Removal from a category not the user's would touch nothing and
		// pass unnoticed; check both lists before changing anything.
		cats, err := json.Marshal(append(slices.Clone(add), remove...))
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
		for _, c := range remove {
			if _, err := tx.ExecContext(ctx, `DELETE FROM category_manga WHERE user_id = ?1 AND category_id = ?2
				AND manga_id IN (SELECT value FROM json_each(?3))`, uid, c, string(list)); err != nil {
				return err
			}
		}
		for _, c := range add {
			if _, err := tx.ExecContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id)
				SELECT ?1, ?2, value FROM json_each(?3) WHERE true ON CONFLICT DO NOTHING`, uid, c, string(list)); err != nil {
				return err
			}
		}
		return nil
	})
}
