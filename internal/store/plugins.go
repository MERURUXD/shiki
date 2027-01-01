package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

const sourceColumns = `id, key, kind, name, lang, nsfw, content_rating, coalesce(plugin_id, ''),
	coalesce((SELECT substr(p.sha256, 1, 12) FROM plugin p WHERE p.id = source.plugin_id AND length(p.icon) > 0), '')`

func sourceDest(s *model.Source) []any {
	return []any{&s.ID, &s.Key, &s.Kind, &s.Name, &s.Lang, &s.NSFW, &s.ContentRating, &s.PluginID, &s.IconVersion}
}

// Source returns a source by id.
func (db *DB) Source(ctx context.Context, id model.SourceID) (model.Source, error) {
	return getSource(ctx, db.r, id)
}

// Sources lists every source, plugin-backed or foreign, by name.
func (db *DB) Sources(ctx context.Context) ([]model.Source, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+sourceColumns+` FROM source ORDER BY name, key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Source
	for rows.Next() {
		var s model.Source
		if err := rows.Scan(sourceDest(&s)...); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// MihonIDs maps each source to the canonical Mihon source ids it directly
// answers to (excluding import-only aliases that carry a chapter URL rewrite
// rule), in ascending order; sources answering to none are left out.
func (db *DB) MihonIDs(ctx context.Context) (map[model.SourceID][]int64, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT source_id, mihon_id FROM source_alias WHERE chapter_url_rule = '' ORDER BY source_id, mihon_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.SourceID][]int64{}
	for rows.Next() {
		var src model.SourceID
		var id int64
		if err := rows.Scan(&src, &id); err != nil {
			return nil, err
		}
		out[src] = append(out[src], id)
	}
	return out, rows.Err()
}

// PluginRecord is an installed plugin. RepoID is 0 for a plugin installed
// from a file.
type PluginRecord struct {
	ID       string
	RepoID   int64
	Version  string
	SHA256   string
	Manifest []byte // JSON, as the plugin reported it, without the icon
	// Icon is written at install, empty when the plugin ships none; reads
	// leave it out and set HasIcon. Plugins installed before Shiki kept
	// icons have none recorded until BackfillIcon.
	Icon        []byte
	HasIcon     bool
	InstalledAt time.Time
	UpdatedAt   time.Time
}

// PluginSource is a source as an installing plugin declares it.
type PluginSource struct {
	Key                string
	Name               string
	Lang               string
	NSFW               bool
	ContentRating      string
	MihonIDs           []int64
	MihonImportAliases []MihonImportAlias
	// PreferenceKeys lists the preference keys the source declares. When
	// non-nil, InstallPlugin deletes stored source_setting rows whose key
	// is not in this list, and an empty non-nil slice clears all stored
	// settings. A nil slice leaves existing settings untouched.
	PreferenceKeys []string
	// SecretPreferenceKeys lists the preference keys declared as FieldSecret
	// on the installing source. During an upgrade, any key listed in
	// InstallPluginOption.PriorSecretPreferences for a prior source of the
	// same plugin that is not listed here is deleted before settings are
	// remapped or retained.
	SecretPreferenceKeys []string
}

// InstallPluginOption configures optional InstallPlugin behavior.
type InstallPluginOption struct {
	// PriorSecretPreferences maps each prior source key of the plugin being
	// upgraded to the preference keys that were previously declared as
	// FieldSecret. Any stored setting for one of those keys is deleted if
	// the source retaining or receiving it via remap no longer declares that
	// key in PluginSource.SecretPreferenceKeys.
	PriorSecretPreferences map[string][]string
}

type MihonImportAlias struct {
	ID             int64
	ChapterURLRule string
}

// InstallResult reports what an install or update did to existing data.
type InstallResult struct {
	Record            PluginRecord
	MovedManga        int                               // manga moved with their original ids
	MergedManga       int                               // manga merged into one the source already had
	Released          []string                          // source keys the plugin no longer serves
	AffectedSources   []model.SourceID                  // source ids created, updated, released or remapped
	AffectedDownloads []model.ChapterID                 // chapter ids whose active downloads were merged or remapped
	SourceRemaps      map[model.SourceID]model.SourceID // remapped source ids (old -> new)
}

// maxStoredManifestSize bounds the JSON that source listings repeatedly read.
const maxStoredManifestSize = 1 << 20

// CheckManifestSize rejects a manifest that would exceed the stored JSON
// budget, including any defaults filled by the host.
func (rec PluginRecord) CheckManifestSize() error {
	if len(rec.Manifest) > maxStoredManifestSize {
		return fmt.Errorf("%w: stored plugin manifest exceeds %d bytes", model.ErrInvalid, maxStoredManifestSize)
	}
	return nil
}

// InstallPlugin records a plugin and the sources it serves, in one
// transaction. It refuses a plugin bound to another repository, a source key
// served by another installed plugin, and a Mihon id answered by a source
// another installed plugin serves. Manga of foreign sources whose Mihon id
// the plugin claims move to its source, keeping their ids; so do the manga
// and settings of a source the update renames. A source the update drops
// is released, and a Mihon id it no longer declares is given up. When a
// dropped source's ids go to several sources, the one claiming its smallest
// id takes its manga.
func (db *DB) InstallPlugin(ctx context.Context, rec PluginRecord, sources []PluginSource, opts ...InstallPluginOption) (InstallResult, error) {
	if err := rec.CheckManifestSize(); err != nil {
		return InstallResult{}, err
	}
	var priorSecrets map[string][]string
	for _, opt := range opts {
		for srcKey, keys := range opt.PriorSecretPreferences {
			if len(keys) == 0 {
				continue
			}
			if priorSecrets == nil {
				priorSecrets = map[string][]string{}
			}
			priorSecrets[srcKey] = append(priorSecrets[srcKey], keys...)
		}
	}
	var res InstallResult
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res = InstallResult{}
		var repo sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT repo_id FROM plugin WHERE id = ?`, rec.ID).Scan(&repo)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case repo.Int64 != rec.RepoID:
			return fmt.Errorf("%w: plugin %s is installed from another repository", model.ErrConflict, rec.ID)
		}
		t := now()
		// An empty icon, not NULL: NULL means the module was never asked.
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin (id, repo_id, version, sha256, manifest, icon, installed_at, updated_at)
			VALUES (?1, ?2, ?3, ?4, ?5, coalesce(?7, x''), ?6, ?6)
			ON CONFLICT (id) DO UPDATE SET version = excluded.version, sha256 = excluded.sha256,
				manifest = excluded.manifest, icon = excluded.icon, updated_at = excluded.updated_at`,
			rec.ID, sql.NullInt64{Int64: rec.RepoID, Valid: rec.RepoID != 0}, rec.Version, rec.SHA256, string(rec.Manifest), t, rec.Icon); err != nil {
			return err
		}
		// claimed maps each Mihon id the plugin declares to its source key.
		claimed, keep := map[int64]string{}, map[string]bool{}
		rules := map[int64]string{}
		newSecrets := make(map[string]map[string]struct{}, len(sources))
		for _, s := range sources {
			keep[s.Key] = true
			if len(s.SecretPreferenceKeys) > 0 {
				sec := make(map[string]struct{}, len(s.SecretPreferenceKeys))
				for _, k := range s.SecretPreferenceKeys {
					sec[k] = struct{}{}
				}
				newSecrets[s.Key] = sec
			}
			for _, mihon := range s.MihonIDs {
				if other, dup := claimed[mihon]; dup {
					return fmt.Errorf("%w: plugin %s claims Mihon source %d for both %s and %s", model.ErrConflict, rec.ID, mihon, other, s.Key)
				}
				claimed[mihon] = s.Key
			}
			for _, alias := range s.MihonImportAliases {
				if _, dup := claimed[alias.ID]; dup || len(s.MihonIDs) == 0 || alias.ChapterURLRule != chapteralias.ComicUUIDPath {
					return fmt.Errorf("%w: invalid Mihon import alias %d for source %s", model.ErrConflict, alias.ID, s.Key)
				}
				claimed[alias.ID], rules[alias.ID] = s.Key, alias.ChapterURLRule
			}
		}
		// Released names every key the update drops, renamed ones included.
		gone, err := droppedSources(ctx, tx, rec.ID, keep)
		if err != nil {
			return err
		}
		affected := map[model.SourceID]struct{}{}
		for id, key := range gone {
			res.Released = append(res.Released, key)
			affected[model.SourceID(id)] = struct{}{}
		}
		slices.Sort(res.Released)
		ids := map[string]int64{}
		for _, s := range sources {
			if ids[s.Key], err = claimSource(ctx, tx, rec.ID, s); err != nil {
				return err
			}
			affected[model.SourceID(ids[s.Key])] = struct{}{}
			// Delete downgraded secret rows belonging to this retained source
			// before any dropped source remaps settings into it.
			if downgraded := downgradedSecretKeys(priorSecrets[s.Key], newSecrets[s.Key]); len(downgraded) > 0 {
				if err := deleteSourceSettings(ctx, tx, ids[s.Key], downgraded); err != nil {
					return err
				}
			}
		}
		// In the order of the ids, not of the manifest: when a dropped
		// source's ids go to several sources, the first to claim one takes
		// its manga, and that must not depend on how the plugin lists them.
		remaps := map[model.SourceID]model.SourceID{}
		var affectedDownloads []model.ChapterID
		for _, mihon := range slices.Sorted(maps.Keys(claimed)) {
			targetKey := claimed[mihon]
			target := ids[targetKey]
			moved, merged, remappedFrom, dlAffected, err := claimMihonID(ctx, tx, rec.ID, keep, target, mihon, priorSecrets, newSecrets[targetKey])
			if err != nil {
				return err
			}
			res.MovedManga += moved
			res.MergedManga += merged
			if remappedFrom != 0 {
				affected[remappedFrom] = struct{}{}
				remaps[remappedFrom] = model.SourceID(target)
			}
			affectedDownloads = append(affectedDownloads, dlAffected...)
			if _, err := tx.ExecContext(ctx, `UPDATE source_alias SET chapter_url_rule = ? WHERE mihon_id = ? AND chapter_url_rule != ?`, rules[mihon], mihon, rules[mihon]); err != nil {
				return err
			}
		}
		for _, s := range sources {
			// Normalize after all source moves (including export aliases).
			for _, alias := range s.MihonImportAliases {
				dlAffected, err := normalizeLegacyChapterURLs(ctx, tx, ids[s.Key], alias.ChapterURLRule)
				if err != nil {
					return err
				}
				affectedDownloads = append(affectedDownloads, dlAffected...)
				break // declarations currently support one layout only
			}
		}
		// What is left of the dropped sources is released only now: one
		// merged into a renamed source is gone, and its id may since have
		// gone to a source this update added. A released source keeps its
		// Mihon ids, as on uninstall, so a plugin claiming one later takes
		// its manga.
		left, err := droppedSources(ctx, tx, rec.ID, keep)
		if err != nil {
			return err
		}
		for id := range left {
			if err := releaseSource(ctx, tx, id); err != nil {
				return err
			}
		}
		droppedAliases, err := dropUnclaimedAliases(ctx, tx, rec.ID, claimed)
		if err != nil {
			return err
		}
		// Normalize SyncYomi state and removal tombstones once across all
		// affected sources after all claims, chapter_url_rule updates, legacy
		// chapter URL normalization, and alias drops have completed, so
		// min(mihon_id) WHERE chapter_url_rule = '' reflects each source's
		// final canonical ID.
		normSources := make([]int64, 0, len(ids))
		for _, srcID := range ids {
			normSources = append(normSources, srcID)
		}
		slices.Sort(normSources)
		if err := normalizeSyncStateForSources(ctx, tx, slices.Compact(normSources), droppedAliases); err != nil {
			return err
		}
		for _, s := range sources {
			if err := pruneSourceSettings(ctx, tx, ids[s.Key], s.PreferenceKeys); err != nil {
				return err
			}
		}
		res.AffectedSources = slices.Sorted(maps.Keys(affected))
		res.AffectedDownloads = uniqueChapterIDs(affectedDownloads)
		if len(remaps) > 0 {
			res.SourceRemaps = remaps
		}
		res.Record, err = getPlugin(ctx, tx, rec.ID)
		return err
	})
	if err != nil {
		return InstallResult{}, err
	}
	return res, nil
}

// pruneSourceSettings deletes stored settings of source whose key is no
// longer declared. A nil keys slice skips pruning; an empty non-nil slice
// clears every stored setting of source.
func pruneSourceSettings(ctx context.Context, tx *sql.Tx, source int64, keys []string) error {
	if keys == nil {
		return nil
	}
	if len(keys) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id = ?`, source)
		return err
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id = ? AND key NOT IN (SELECT value FROM json_each(?))`, source, string(raw))
	return err
}

func deleteSourceSettings(ctx context.Context, tx *sql.Tx, source int64, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id = ? AND key IN (SELECT value FROM json_each(?))`, source, string(raw))
	return err
}

func downgradedSecretKeys(prior []string, current map[string]struct{}) []string {
	var out []string
	for _, k := range prior {
		if _, ok := current[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// droppedSources returns the id and key of the plugin's sources whose key
// it no longer serves.
func droppedSources(ctx context.Context, tx *sql.Tx, plugin string, keep map[string]bool) (map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, key FROM source WHERE plugin_id = ?`, plugin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		if !keep[key] {
			out[id] = key
		}
	}
	return out, rows.Err()
}

// dropUnclaimedAliases deletes the Mihon ids the plugin's sources answer to
// but it no longer declares, so another plugin may claim them. Their manga
// stay where they are. It returns the dropped aliases keyed by source id so
// SyncYomi state can still rewrite keys that referenced a dropped canonical id.
func dropUnclaimedAliases(ctx context.Context, tx *sql.Tx, plugin string, claimed map[int64]string) (map[int64]map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.mihon_id, a.source_id, a.chapter_url_rule FROM source_alias a JOIN source s ON s.id = a.source_id
		WHERE s.plugin_id = ?`, plugin)
	if err != nil {
		return nil, err
	}
	type droppedAlias struct {
		mihon    int64
		sourceID int64
		rule     string
	}
	var drop []droppedAlias
	for rows.Next() {
		var d droppedAlias
		if err := rows.Scan(&d.mihon, &d.sourceID, &d.rule); err != nil {
			rows.Close()
			return nil, err
		}
		if _, ok := claimed[d.mihon]; !ok {
			drop = append(drop, d)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	dropped := map[int64]map[int64]string{}
	for _, d := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_alias WHERE mihon_id = ?`, d.mihon); err != nil {
			return nil, err
		}
		if dropped[d.sourceID] == nil {
			dropped[d.sourceID] = map[int64]string{}
		}
		dropped[d.sourceID][d.mihon] = d.rule
	}
	return dropped, nil
}

func claimSource(ctx context.Context, tx *sql.Tx, plugin string, s PluginSource) (int64, error) {
	var owner sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT plugin_id FROM source WHERE key = ?`, s.Key).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if owner.Valid && owner.String != plugin {
		return 0, fmt.Errorf("%w: source %s is served by plugin %s", model.ErrConflict, s.Key, owner.String)
	}
	rating := model.NormalizeRating(s.ContentRating, s.NSFW)
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO source (key, kind, name, lang, nsfw, content_rating, plugin_id) VALUES (?, 'plugin', ?, ?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET kind = 'plugin', name = excluded.name, lang = excluded.lang,
			nsfw = excluded.nsfw, content_rating = excluded.content_rating, plugin_id = excluded.plugin_id
		RETURNING id`, s.Key, s.Name, s.Lang, rating != model.RatingSafe, rating, plugin).Scan(&id)
	return id, err
}

// claimMihonID points mihon at source. keep holds the source keys the
// plugin serves after this install. When a prior source is remapped into
// source, remappedFrom reports that source's id and affectedDownloads lists
// any active download chapters merged or remapped out of it.
func claimMihonID(ctx context.Context, tx *sql.Tx, plugin string, keep map[string]bool, source, mihon int64, priorSecrets map[string][]string, targetSecrets map[string]struct{}) (moved, merged int, remappedFrom model.SourceID, affectedDownloads []model.ChapterID, err error) {
	var cur int64
	var key string
	var owner sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT a.source_id, s.key, s.plugin_id FROM source_alias a JOIN source s ON s.id = a.source_id
		WHERE a.mihon_id = ?`, mihon).Scan(&cur, &key, &owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO source_alias (mihon_id, source_id) VALUES (?, ?)`, mihon, source)
		return 0, 0, 0, nil, err
	case err != nil:
		return 0, 0, 0, nil, err
	case cur == source:
		return 0, 0, 0, nil, nil
	case owner.Valid && owner.String != plugin:
		return 0, 0, 0, nil, fmt.Errorf("%w: Mihon source %d is taken by plugin %s", model.ErrConflict, mihon, owner.String)
	case owner.Valid && keep[key]:
		// The plugin moves the id between two sources it keeps. Their
		// manga stay put: nothing tells which Mihon id brought them.
		_, err = tx.ExecContext(ctx, `UPDATE source_alias SET source_id = ? WHERE mihon_id = ?`, source, mihon)
		return 0, 0, 0, nil, err
	}
	// If cur is a dropped source of the plugin being upgraded, strip any
	// previously secret preference that is no longer secret on the target
	// source before remapSource moves rows into target. Doing so on cur
	// avoids migrating downgraded secrets while never touching the target
	// source's own non-secret preferences with the same key.
	if owner.Valid && owner.String == plugin {
		if downgraded := downgradedSecretKeys(priorSecrets[key], targetSecrets); len(downgraded) > 0 {
			if err := deleteSourceSettings(ctx, tx, cur, downgraded); err != nil {
				return 0, 0, 0, nil, err
			}
		}
	}
	// A foreign source, a plugin source left behind by an uninstalled
	// plugin, or one this plugin renamed: its manga carry the Mihon
	// extension's URLs, which a claiming source promises to understand.
	moved, merged, affectedDownloads, err = remapSource(ctx, tx, cur, source)
	return moved, merged, model.SourceID(cur), affectedDownloads, err
}

// releaseSource detaches a source from its plugin. Its manga stay readable.
func releaseSource(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE source SET plugin_id = NULL WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id = ?`, id)
	return err
}

// UninstallPlugin removes a plugin. Its sources and manga stay, readable but
// no longer refreshable, and their settings are deleted.
func (db *DB) UninstallPlugin(ctx context.Context, id string) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id IN
			(SELECT id FROM source WHERE plugin_id = ?)`, id); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `DELETE FROM plugin WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: plugin %s", model.ErrNotFound, id)
		}
		return nil
	})
}

const pluginColumns = `id, coalesce(repo_id, 0), version, sha256, manifest, coalesce(length(icon) > 0, 0), installed_at, updated_at`

func scanPlugin(row interface{ Scan(...any) error }) (PluginRecord, error) {
	var p PluginRecord
	var manifest string
	var inst, upd int64
	err := row.Scan(&p.ID, &p.RepoID, &p.Version, &p.SHA256, &manifest, &p.HasIcon, &inst, &upd)
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound
	}
	p.Manifest, p.InstalledAt, p.UpdatedAt = []byte(manifest), fromMillis(inst), fromMillis(upd)
	return p, err
}

func (db *DB) Plugin(ctx context.Context, id string) (PluginRecord, error) {
	return getPlugin(ctx, db.r, id)
}

func getPlugin(ctx context.Context, q querier, id string) (PluginRecord, error) {
	return scanPlugin(q.QueryRowContext(ctx, `SELECT `+pluginColumns+` FROM plugin WHERE id = ?`, id))
}

// SourcePlugin returns the source and its serving plugin.
func (db *DB) SourcePlugin(ctx context.Context, id model.SourceID) (model.Source, PluginRecord, error) {
	return getSourcePlugin(ctx, db.r, id)
}

func getSourcePlugin(ctx context.Context, q querier, id model.SourceID) (model.Source, PluginRecord, error) {
	src, err := getSource(ctx, q, id)
	if err != nil {
		return src, PluginRecord{}, err
	}
	if src.PluginID == "" {
		return src, PluginRecord{}, fmt.Errorf("%w: no installed plugin serves %s", model.ErrUnavailable, src.Name)
	}
	rec, err := getPlugin(ctx, q, src.PluginID)
	return src, rec, err
}

// PluginIcon returns the icon of an installed plugin.
func (db *DB) PluginIcon(ctx context.Context, id string) ([]byte, error) {
	var icon []byte
	err := db.r.QueryRowContext(ctx, `SELECT icon FROM plugin WHERE id = ? AND length(icon) > 0`, id).Scan(&icon)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: no icon of plugin %s", model.ErrNotFound, id)
	}
	return icon, err
}

// IconUnknown lists the plugins installed before Shiki kept icons, whose
// modules were never asked for one.
func (db *DB) IconUnknown(ctx context.Context) ([]PluginRecord, error) {
	return db.plugins(ctx, `SELECT `+pluginColumns+` FROM plugin WHERE icon IS NULL ORDER BY id`)
}

// BackfillIcon records the icon the module with the given hash ships,
// empty for none. A plugin updated meanwhile is left alone: its install
// recorded its icon.
func (db *DB) BackfillIcon(ctx context.Context, id, sha256 string, icon []byte) error {
	_, err := db.w.ExecContext(ctx, `UPDATE plugin SET icon = coalesce(?, x'') WHERE id = ? AND sha256 = ? AND icon IS NULL`, icon, id, sha256)
	return err
}

func (db *DB) Plugins(ctx context.Context) ([]PluginRecord, error) {
	return db.plugins(ctx, `SELECT `+pluginColumns+` FROM plugin ORDER BY id`)
}

// PluginHashes returns the SHA-256 digests of all installed plugins without
// loading their manifests or icons.
func (db *DB) PluginHashes(ctx context.Context) ([]string, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT sha256 FROM plugin WHERE sha256 != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sum string
		if err := rows.Scan(&sum); err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, rows.Err()
}

func (db *DB) plugins(ctx context.Context, query string) ([]PluginRecord, error) {
	rows, err := db.r.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PluginRecord
	for rows.Next() {
		p, err := scanPlugin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Repo is a plugin repository. Index is the last index whose signature
// verified against PublicKey, and IndexSequence the highest sequence an
// index of the repository has had: 0 until one has a sequence.
type Repo struct {
	ID            int64
	URL           string
	Name          string
	PublicKey     []byte
	Index         []byte
	IndexSequence int64
	FetchedAt     time.Time
	AddedAt       time.Time
}

const repoColumns = `id, url, name, public_key, index_json, index_sequence, fetched_at, added_at`

func scanRepo(row interface{ Scan(...any) error }) (Repo, error) {
	var r Repo
	var fetched sql.NullInt64
	var added int64
	err := row.Scan(&r.ID, &r.URL, &r.Name, &r.PublicKey, &r.Index, &r.IndexSequence, &fetched, &added)
	if errors.Is(err, sql.ErrNoRows) {
		return r, model.ErrNotFound
	}
	r.FetchedAt, r.AddedAt = fromNullMillis(fetched), fromMillis(added)
	return r, err
}

// AddRepo adds a repository with its first index, of the given sequence.
func (db *DB) AddRepo(ctx context.Context, url, name string, publicKey, index []byte, sequence int64) (Repo, error) {
	t := now()
	r, err := scanRepo(db.w.QueryRowContext(ctx, `INSERT INTO plugin_repo (url, name, public_key, index_json, index_sequence, fetched_at, added_at)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?6) RETURNING `+repoColumns, url, name, publicKey, index, sequence, t))
	if isUniqueViolation(err) {
		return r, fmt.Errorf("%w: repository %s already added", model.ErrConflict, url)
	}
	return r, err
}

func (db *DB) Repo(ctx context.Context, id int64) (Repo, error) {
	return scanRepo(db.r.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM plugin_repo WHERE id = ?`, id))
}

func (db *DB) Repos(ctx context.Context) ([]Repo, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+repoColumns+` FROM plugin_repo ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetRepoIndex stores an index verified against key, unless the pinned key
// is no longer that one or the index is older than one already stored.
func (db *DB) SetRepoIndex(ctx context.Context, id int64, key []byte, name string, index []byte, sequence int64) error {
	_, err := db.SetRepoKey(ctx, id, key, key, name, index, sequence)
	return err
}

// SetRepoKey pins next in place of old together with the index verified
// against it. It conflicts if the repository is no longer pinned to old, so
// that an index never sits beside a key it does not verify against. An
// index whose sequence is lower than the repository's IndexSequence is
// refused, and the stored one kept: it is an older index, which may list
// plugin versions the repository has replaced. An equal one is the same
// index fetched again. A new key starts the sequence afresh from its
// index: whoever held a key that leaked could have signed an index with
// a sequence no later one reaches, and replacing a key is an admin's
// act, with the new key's fingerprint checked by another channel.
func (db *DB) SetRepoKey(ctx context.Context, id int64, old, next []byte, name string, index []byte, sequence int64) (Repo, error) {
	r, err := scanRepo(db.w.QueryRowContext(ctx, `UPDATE plugin_repo SET name = ?, public_key = ?, index_json = ?, index_sequence = ?, fetched_at = ?
		WHERE id = ? AND public_key = ? AND (? OR index_sequence <= ?) RETURNING `+repoColumns,
		name, next, index, sequence, now(), id, old, !bytes.Equal(old, next), sequence))
	if !errors.Is(err, model.ErrNotFound) {
		return r, err
	}
	cur, err := db.Repo(ctx, id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			err = fmt.Errorf("%w: repository %d", model.ErrNotFound, id)
		}
		return Repo{}, err
	}
	if !bytes.Equal(cur.PublicKey, old) {
		return Repo{}, fmt.Errorf("%w: repository %d is pinned to another key", model.ErrConflict, id)
	}
	if sequence == 0 {
		return Repo{}, fmt.Errorf("%w: repository %d served an index with sequence %d, and this one has none; the stored index was kept",
			model.ErrInvalid, id, cur.IndexSequence)
	}
	return Repo{}, fmt.Errorf("%w: repository index sequence %d is older than %d, which repository %d already served; the stored index was kept",
		model.ErrInvalid, sequence, cur.IndexSequence, id)
}

// DeleteRepo removes a repository that no installed plugin came from.
func (db *DB) DeleteRepo(ctx context.Context, id int64) error {
	r, err := db.w.ExecContext(ctx, `DELETE FROM plugin_repo WHERE id = ?`, id)
	if isForeignKeyViolation(err) {
		return fmt.Errorf("%w: plugins from this repository are installed", model.ErrConflict)
	}
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: repository %d", model.ErrNotFound, id)
	}
	return nil
}

// SourceSettings returns the stored preference values of a source.
func (db *DB) SourceSettings(ctx context.Context, src model.SourceID) (map[string]string, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT key, value FROM source_setting WHERE source_id = ?`, src)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// PatchSourceSettings validates against the serving plugin within the write
// transaction so an install or uninstall cannot change the declaration before
// the patch commits. A nil value deletes the corresponding stored preference.
func (db *DB) PatchSourceSettings(ctx context.Context, id model.SourceID, patch map[string]*string, validate func(model.Source, PluginRecord) error) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		src, rec, err := getSourcePlugin(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := validate(src, rec); err != nil {
			return err
		}
		for k, v := range patch {
			if v == nil {
				_, err = tx.ExecContext(ctx, `DELETE FROM source_setting WHERE source_id = ? AND key = ?`, id, k)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)
					ON CONFLICT (source_id, key) DO UPDATE SET value = excluded.value
					WHERE source_setting.value <> excluded.value`, id, k, *v)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
