package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

type Shelf struct {
	ID, Revision    int64
	Name, System    string
	Icon            *string // nil preserves the stored icon on update.
	Position        int
	Match           string
	Rules           []ShelfRule
	Policy          map[string]bool
	InvalidCategory bool
}

type ShelfRule struct {
	Field  string `json:"field"`
	Op     string `json:"op"`
	Number int64  `json:"number"`
	Text   string `json:"text"`
}

// The immediate write transaction holds the revision stable until commit.
func checkShelfRevision(ctx context.Context, tx *sql.Tx, uid model.UserID, id, revision int64) (string, error) {
	if id <= 0 || revision <= 0 {
		return "", fmt.Errorf("%w: expected positive shelf ID and revision", model.ErrInvalid)
	}
	var current int64
	var system string
	err := tx.QueryRowContext(ctx, "SELECT revision, coalesce(system_key, '') FROM smart_shelf WHERE user_id = ? AND id = ?", uid, id).Scan(&current, &system)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: shelf %d", model.ErrNotFound, id)
	}
	if err != nil {
		return "", err
	}
	if current != revision {
		return "", fmt.Errorf("%w: shelf %d changed", model.ErrConflict, id)
	}
	return system, nil
}

func smartShelfPolicy(raw []byte) (map[string]bool, error) {
	var p model.ShelfPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return map[string]bool{
		"quickButton":         p.QuickButton,
		"pinFirst":            p.PinFirst,
		"updateNotification":  p.UpdateNotification,
		"showOnHome":          p.ShowOnHome,
		"showContinueReading": p.ShowContinueReading,
		"showUnreadCount":     p.ShowUnreadCount,
		"blurCovers":          p.BlurCovers,
		"hideFromHome":        p.HideFromHome,
	}, nil
}

func missingShelfRules(ctx context.Context, tx *sql.Tx, uid model.UserID, rules []byte) (map[int]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.key FROM json_each(?1) r WHERE (r.value ->> 'field' = 'category'
				AND r.value ->> 'number' > 0
				AND r.value ->> 'number' NOT IN (SELECT id FROM category WHERE user_id = ?2))
			OR (r.value ->> 'field' IN ('favorite', 'later')
				AND NOT EXISTS (SELECT 1 FROM category WHERE user_id = ?2 AND preset_key = r.value ->> 'field'))`, string(rules), uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	missing := make(map[int]bool)
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			return nil, err
		}
		missing[i] = true
	}
	return missing, rows.Err()
}

// Category IDs can be reused after deletion (see 0036_smart_shelves.sql), so
// shelves referencing any numeric category ID must remain invalid until saved
// explicitly. Only shelves invalidated solely by favorite/later preset rules
// are revalidated here.
func revalidateInvalidShelves(ctx context.Context, tx *sql.Tx, uid model.UserID) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, rules FROM smart_shelf
		WHERE user_id = ? AND invalid_category = 1
			AND EXISTS (
				SELECT 1 FROM json_each(smart_shelf.rules)
				WHERE value ->> 'field' IN ('favorite', 'later')
			)
			AND NOT EXISTS (
				SELECT 1 FROM json_each(smart_shelf.rules)
				WHERE value ->> 'field' = 'category' AND value ->> 'number' > 0
			)`, uid)
	if err != nil {
		return err
	}
	type candidate struct {
		id    int64
		rules string
	}
	var shelves []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.rules); err != nil {
			rows.Close()
			return err
		}
		shelves = append(shelves, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, c := range shelves {
		missing, err := missingShelfRules(ctx, tx, uid, []byte(c.rules))
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE smart_shelf SET invalid_category = 0, revision = revision + 1
			WHERE user_id = ? AND id = ? AND invalid_category = 1`, uid, c.id); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) SaveShelf(ctx context.Context, uid model.UserID, shelf Shelf) (Shelf, error) {
	if err := validateShelf(shelf); err != nil {
		return Shelf{}, err
	}
	if shelf.Icon != nil {
		if err := validateShelfIcon(*shelf.Icon); err != nil {
			return Shelf{}, err
		}
	}
	rules, err := json.Marshal(shelf.Rules)
	if err != nil {
		return Shelf{}, err
	}
	for key := range shelf.Policy {
		if key == "allowOutsideLibrary" || key == "removeAfterRead" {
			return Shelf{}, fmt.Errorf("%w: invalid smart shelf policy key %q", model.ErrInvalid, key)
		}
	}
	raw, err := marshalShelfPolicy(shelf.Policy)
	if err != nil {
		return Shelf{}, err
	}
	var policy any
	if raw != nil {
		policy = string(raw)
	}
	create := shelf.ID == 0 && shelf.Revision == 0
	if create && shelf.System != "" {
		return Shelf{}, fmt.Errorf("%w: system shelf", model.ErrInvalid)
	}
	err = db.tx(ctx, func(tx *sql.Tx) error {
		scan := func(row *sql.Row) error {
			var stored []byte
			if err := row.Scan(&shelf.ID, &shelf.Revision, &stored, &shelf.Icon); err != nil {
				return err
			}
			p, err := smartShelfPolicy(stored)
			shelf.Policy = p
			return err
		}
		if !create {
			system, err := checkShelfRevision(ctx, tx, uid, shelf.ID, shelf.Revision)
			if err != nil {
				return err
			}
			if shelf.System != "" && shelf.System != system {
				return fmt.Errorf("%w: system shelf", model.ErrInvalid)
			}
			shelf.System = system
			if system != "" {
				if err := validateSystemRules(shelf); err != nil {
					return err
				}
				return scan(tx.QueryRowContext(ctx, `UPDATE smart_shelf SET name = ?, position = ?,
					policy = coalesce(?, policy), icon = coalesce(?, icon), revision = revision + 1
					WHERE user_id = ? AND id = ? RETURNING id, revision, policy, icon`,
					shelf.Name, shelf.Position, policy, shelf.Icon, uid, shelf.ID))
			}
		}
		// A rule on a deleted category or preset would read as "not a member"
		// and could unblock background downloads, so it must not be saved.
		missing, err := missingShelfRules(ctx, tx, uid, rules)
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			return fmt.Errorf("%w: shelf category", model.ErrNotFound)
		}
		if create {
			err := scan(tx.QueryRowContext(ctx, `INSERT INTO smart_shelf (user_id, name, position, match_mode, rules, policy, icon)
				VALUES (?, ?, ?, ?, ?, coalesce(?, '{}'), coalesce(?, '')) RETURNING id, revision, policy, icon`,
				uid, shelf.Name, shelf.Position, shelf.Match, string(rules), policy, shelf.Icon))
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			return err
		}
		return scan(tx.QueryRowContext(ctx, `UPDATE smart_shelf SET name = ?, position = ?, match_mode = ?, rules = ?,
			policy = coalesce(?, policy), icon = coalesce(?, icon), invalid_category = 0, revision = revision + 1
			WHERE user_id = ? AND id = ? RETURNING id, revision, policy, icon`,
			shelf.Name, shelf.Position, shelf.Match, string(rules), policy, shelf.Icon, uid, shelf.ID))
	})
	if err != nil {
		return Shelf{}, err
	}
	shelf.InvalidCategory = false
	return shelf, nil
}

func (db *DB) DeleteShelf(ctx context.Context, uid model.UserID, id, revision int64) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		system, err := checkShelfRevision(ctx, tx, uid, id, revision)
		if err != nil {
			return err
		}
		if system != "" {
			return fmt.Errorf("%w: cannot delete system shelf", model.ErrInvalid)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM smart_shelf WHERE user_id = ? AND id = ?", uid, id)
		return err
	})
}

func listShelves(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]Shelf, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, revision, name, position, match_mode, rules, invalid_category, coalesce(system_key, ''), policy, icon
		FROM smart_shelf WHERE user_id = ? ORDER BY position, id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shelves []Shelf
	for rows.Next() {
		var s Shelf
		var rules, policy []byte
		if err := rows.Scan(&s.ID, &s.Revision, &s.Name, &s.Position, &s.Match, &rules, &s.InvalidCategory, &s.System, &policy, &s.Icon); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rules, &s.Rules); err != nil {
			return nil, fmt.Errorf("shelf %d rules: %w", s.ID, err)
		}
		s.Policy, err = smartShelfPolicy(policy)
		if err != nil {
			return nil, fmt.Errorf("shelf %d policy: %w", s.ID, err)
		}
		shelves = append(shelves, s)
	}
	return shelves, rows.Err()
}
