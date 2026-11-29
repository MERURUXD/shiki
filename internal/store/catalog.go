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

// mangaColumns are the columns scanManga reads, for a query aliasing manga as m.
const mangaColumns = `m.id, m.source_id, m.url, m.title, m.author, m.artist, m.description, m.genres,
	m.status, m.thumbnail_url, m.initialized, m.created_at, m.fetched_at`

// mangaScan collects mangaColumns from a row; call finish after Scan.
type mangaScan struct {
	m       *model.Manga
	genres  string
	created int64
	fetched sql.NullInt64
}

func (s *mangaScan) dest() []any {
	m := s.m
	return []any{&m.ID, &m.SourceID, &m.URL, &m.Title, &m.Author, &m.Artist, &m.Description, &s.genres,
		&m.Status, &m.ThumbnailURL, &m.Initialized, &s.created, &s.fetched}
}

func (s *mangaScan) finish() error {
	s.m.CreatedAt, s.m.FetchedAt = fromMillis(s.created), fromNullMillis(s.fetched)
	return json.Unmarshal([]byte(s.genres), &s.m.Genres)
}

// scanManga scans mangaColumns followed by extra destinations.
func scanManga(row interface{ Scan(...any) error }, m *model.Manga, extra ...any) error {
	s := mangaScan{m: m}
	err := row.Scan(append(s.dest(), extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.finish()
}

func getManga(ctx context.Context, q querier, id model.MangaID) (model.Manga, error) {
	var m model.Manga
	err := scanManga(q.QueryRowContext(ctx, `SELECT `+mangaColumns+` FROM manga m WHERE m.id = ?`, id), &m)
	return m, err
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

// chapterColumns are the columns scanChapter reads, for a query aliasing
// chapter as c.
const chapterColumns = `c.id, c.manga_id, c.url, c.name, c.scanlator, c.number, c.source_order,
	c.uploaded_at, c.fetched_at, c.missing_since, coalesce(c.page_count, 0)`

type chapterScan struct {
	c                 *model.Chapter
	uploaded, missing sql.NullInt64
	fetched           int64
}

func (s *chapterScan) dest() []any {
	c := s.c
	return []any{&c.ID, &c.MangaID, &c.URL, &c.Name, &c.Scanlator, &c.Number, &c.SourceOrder,
		&s.uploaded, &s.fetched, &s.missing, &c.PageCount}
}

func (s *chapterScan) finish() {
	s.c.UploadedAt, s.c.FetchedAt, s.c.MissingSince = fromNullMillis(s.uploaded), fromMillis(s.fetched), fromNullMillis(s.missing)
}

func scanChapter(row interface{ Scan(...any) error }, c *model.Chapter, extra ...any) error {
	s := chapterScan{c: c}
	if err := row.Scan(append(s.dest(), extra...)...); err != nil {
		return err
	}
	s.finish()
	return nil
}

func listChapters(ctx context.Context, q querier, manga model.MangaID) ([]model.Chapter, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+chapterColumns+` FROM chapter c WHERE c.manga_id = ? ORDER BY c.source_order, c.id`, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Chapter
	for rows.Next() {
		var c model.Chapter
		if err := scanChapter(rows, &c); err != nil {
			return nil, err
		}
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
