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
	Name            string
	Position        int
	Match           string
	Rules           []ShelfRule
	InvalidCategory bool
}

type ShelfRule struct {
	Field  string `json:"field"`
	Op     string `json:"op"`
	Number int64  `json:"number"`
	Text   string `json:"text"`
}

// The immediate write transaction holds the revision stable until commit.
func checkShelfRevision(ctx context.Context, tx *sql.Tx, uid model.UserID, id, revision int64) error {
	if id <= 0 || revision <= 0 {
		return fmt.Errorf("%w: expected positive shelf ID and revision", model.ErrInvalid)
	}
	var current int64
	err := tx.QueryRowContext(ctx, "SELECT revision FROM smart_shelf WHERE user_id = ? AND id = ?", uid, id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: shelf %d", model.ErrNotFound, id)
	}
	if err != nil {
		return err
	}
	if current != revision {
		return fmt.Errorf("%w: shelf %d changed", model.ErrConflict, id)
	}
	return nil
}

func (db *DB) SaveShelf(ctx context.Context, uid model.UserID, shelf Shelf) (Shelf, error) {
	if err := validateShelf(shelf); err != nil {
		return Shelf{}, err
	}
	rules, err := json.Marshal(shelf.Rules)
	if err != nil {
		return Shelf{}, err
	}
	create := shelf.ID == 0 && shelf.Revision == 0
	err = db.tx(ctx, func(tx *sql.Tx) error {
		if !create {
			if err := checkShelfRevision(ctx, tx, uid, shelf.ID, shelf.Revision); err != nil {
				return err
			}
		}
		var missing bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM json_each(?) WHERE value ->> 'field' = 'category'
			AND value ->> 'number' > 0
			AND value ->> 'number' NOT IN (SELECT id FROM category WHERE user_id = ?)
		)`, string(rules), uid).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return fmt.Errorf("%w: shelf category", model.ErrNotFound)
		}
		if create {
			err := tx.QueryRowContext(ctx, `INSERT INTO smart_shelf (user_id, name, position, match_mode, rules)
				VALUES (?, ?, ?, ?, ?) RETURNING id, revision`, uid, shelf.Name, shelf.Position, shelf.Match, string(rules)).Scan(&shelf.ID, &shelf.Revision)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			return err
		}
		return tx.QueryRowContext(ctx, `UPDATE smart_shelf SET name = ?, position = ?, match_mode = ?, rules = ?,
			invalid_category = 0, revision = revision + 1 WHERE user_id = ? AND id = ? RETURNING revision`,
			shelf.Name, shelf.Position, shelf.Match, string(rules), uid, shelf.ID).Scan(&shelf.Revision)
	})
	if err != nil {
		return Shelf{}, err
	}
	shelf.InvalidCategory = false
	return shelf, nil
}

func (db *DB) DeleteShelf(ctx context.Context, uid model.UserID, id, revision int64) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		if err := checkShelfRevision(ctx, tx, uid, id, revision); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM smart_shelf WHERE user_id = ? AND id = ?", uid, id)
		return err
	})
}

func listShelves(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]Shelf, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, revision, name, position, match_mode, rules, invalid_category
		FROM smart_shelf WHERE user_id = ? ORDER BY position, id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shelves []Shelf
	for rows.Next() {
		var s Shelf
		var rules []byte
		if err := rows.Scan(&s.ID, &s.Revision, &s.Name, &s.Position, &s.Match, &rules, &s.InvalidCategory); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rules, &s.Rules); err != nil {
			return nil, fmt.Errorf("shelf %d rules: %w", s.ID, err)
		}
		shelves = append(shelves, s)
	}
	return shelves, rows.Err()
}
