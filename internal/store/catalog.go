package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

// UpsertSource registers a source by key and returns its id. Name, language
// and kind are updated when the key already exists.
func (db *DB) UpsertSource(ctx context.Context, s model.Source) (model.SourceID, error) {
	if s.Key == "" || (s.Kind != model.SourcePlugin && s.Kind != model.SourceForeign) {
		return 0, fmt.Errorf("%w: source key and kind are required", model.ErrInvalid)
	}
	var id model.SourceID
	err := db.w.QueryRowContext(ctx, `INSERT INTO source (key, kind, name, lang) VALUES (?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET kind = excluded.kind, name = excluded.name, lang = excluded.lang
		RETURNING id`, s.Key, s.Kind, s.Name, s.Lang).Scan(&id)
	return id, err
}

// UpsertManga stores source-provided manga data keyed by (source, URL) and
// returns the manga id, which stays stable across updates.
func (db *DB) UpsertManga(ctx context.Context, src model.SourceID, m model.MangaInfo) (model.MangaID, error) {
	if m.URL == "" {
		return 0, fmt.Errorf("%w: manga URL is required", model.ErrInvalid)
	}
	genres, err := json.Marshal(nonNil(m.Genres))
	if err != nil {
		return 0, err
	}
	var id model.MangaID
	err = db.w.QueryRowContext(ctx, `INSERT INTO manga
		(source_id, url, title, author, artist, description, genres, status, thumbnail_url, initialized, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (source_id, url) DO UPDATE SET
			title = excluded.title, author = excluded.author, artist = excluded.artist,
			description = excluded.description, genres = excluded.genres, status = excluded.status,
			thumbnail_url = excluded.thumbnail_url, initialized = excluded.initialized
		RETURNING id`,
		src, m.URL, m.Title, m.Author, m.Artist, m.Description, string(genres), m.Status, m.ThumbnailURL, m.Initialized, now(),
	).Scan(&id)
	if isForeignKeyViolation(err) {
		return 0, fmt.Errorf("%w: source %d", model.ErrNotFound, src)
	}
	return id, err
}

func (db *DB) Manga(ctx context.Context, id model.MangaID) (model.Manga, error) {
	return getManga(ctx, db.r, id)
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getManga(ctx context.Context, q querier, id model.MangaID) (model.Manga, error) {
	var m model.Manga
	var genres string
	var created int64
	var fetched sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT id, source_id, url, title, author, artist, description, genres,
		status, thumbnail_url, initialized, created_at, fetched_at FROM manga WHERE id = ?`, id).Scan(
		&m.ID, &m.SourceID, &m.URL, &m.Title, &m.Author, &m.Artist, &m.Description, &genres,
		&m.Status, &m.ThumbnailURL, &m.Initialized, &created, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return m, model.ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.CreatedAt, m.FetchedAt = fromMillis(created), fromNullMillis(fetched)
	return m, json.Unmarshal([]byte(genres), &m.Genres)
}

// UpsertChapters stores chapters keyed by (manga, URL) and returns their ids
// in input order. Existing rows keep their id, so reading state survives.
func (db *DB) UpsertChapters(ctx context.Context, manga model.MangaID, chapters []model.ChapterInfo) ([]model.ChapterID, error) {
	ids := make([]model.ChapterID, 0, len(chapters))
	fetched := now()
	err := db.tx(ctx, func(tx *sql.Tx) error {
		st, err := tx.PrepareContext(ctx, `INSERT INTO chapter
			(manga_id, url, name, scanlator, number, source_order, uploaded_at, fetched_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (manga_id, url) DO UPDATE SET
				name = excluded.name, scanlator = excluded.scanlator, number = excluded.number,
				source_order = excluded.source_order, uploaded_at = excluded.uploaded_at, missing_since = NULL
			RETURNING id`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, c := range chapters {
			if c.URL == "" {
				return fmt.Errorf("%w: chapter URL is required", model.ErrInvalid)
			}
			var id model.ChapterID
			err := st.QueryRowContext(ctx, manga, c.URL, c.Name, c.Scanlator, c.Number, c.SourceOrder,
				nullMillis(c.UploadedAt), fetched).Scan(&id)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: manga %d", model.ErrNotFound, manga)
			}
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// Chapters lists a manga's chapters in source order.
func (db *DB) Chapters(ctx context.Context, manga model.MangaID) ([]model.Chapter, error) {
	return listChapters(ctx, db.r, manga)
}

func listChapters(ctx context.Context, q querier, manga model.MangaID) ([]model.Chapter, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, manga_id, url, name, scanlator, number, source_order,
		uploaded_at, fetched_at, missing_since, coalesce(page_count, 0)
		FROM chapter WHERE manga_id = ? ORDER BY source_order, id`, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Chapter
	for rows.Next() {
		var c model.Chapter
		var uploaded, missing sql.NullInt64
		var fetched int64
		if err := rows.Scan(&c.ID, &c.MangaID, &c.URL, &c.Name, &c.Scanlator, &c.Number, &c.SourceOrder,
			&uploaded, &fetched, &missing, &c.PageCount); err != nil {
			return nil, err
		}
		c.UploadedAt, c.FetchedAt, c.MissingSince = fromNullMillis(uploaded), fromMillis(fetched), fromNullMillis(missing)
		out = append(out, c)
	}
	return out, rows.Err()
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
