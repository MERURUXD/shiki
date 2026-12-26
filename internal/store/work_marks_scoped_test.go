package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

type fourTableSnapshot struct {
	UserMeta              []string
	WorkMember            []string
	CategoryManga         []string
	CategoryExternalManga []string
}

func dumpFourTables(t *testing.T, db *DB) fourTableSnapshot {
	t.Helper()
	ctx := t.Context()
	queryLines := func(q string, scan func(*sql.Rows) (string, error)) []string {
		t.Helper()
		rows, err := db.r.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			line, err := scan(rows)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	return fourTableSnapshot{
		UserMeta: queryLines(
			`SELECT user_id, scope, target_id, key, value FROM user_meta ORDER BY user_id, scope, target_id, key`,
			func(r *sql.Rows) (string, error) {
				var uid, tid int64
				var scope, key, val string
				err := r.Scan(&uid, &scope, &tid, &key, &val)
				return fmt.Sprintf("%d|%s|%d|%s=%s", uid, scope, tid, key, val), err
			},
		),
		WorkMember: queryLines(
			`SELECT user_id, work_id, manga_id, is_primary FROM work_member ORDER BY user_id, work_id, manga_id`,
			func(r *sql.Rows) (string, error) {
				var uid, wid, mid int64
				var primary bool
				err := r.Scan(&uid, &wid, &mid, &primary)
				return fmt.Sprintf("%d|%d|%d|%v", uid, wid, mid, primary), err
			},
		),
		CategoryManga: queryLines(
			`SELECT user_id, category_id, manga_id, added_at FROM category_manga ORDER BY user_id, category_id, manga_id`,
			func(r *sql.Rows) (string, error) {
				var uid, cid, mid, at int64
				err := r.Scan(&uid, &cid, &mid, &at)
				return fmt.Sprintf("%d|%d|%d|%d", uid, cid, mid, at), err
			},
		),
		CategoryExternalManga: queryLines(
			`SELECT user_id, category_id, manga_id, added_at FROM category_external_manga ORDER BY user_id, category_id, manga_id`,
			func(r *sql.Rows) (string, error) {
				var uid, cid, mid, at int64
				err := r.Scan(&uid, &cid, &mid, &at)
				return fmt.Sprintf("%d|%d|%d|%d", uid, cid, mid, at), err
			},
		),
	}
}

func assertFourTablesEqual(t *testing.T, got, want fourTableSnapshot) {
	t.Helper()
	if !slices.Equal(got.UserMeta, want.UserMeta) {
		t.Fatalf("user_meta mismatch:\ngot:  %v\nwant: %v", got.UserMeta, want.UserMeta)
	}
	if !slices.Equal(got.WorkMember, want.WorkMember) {
		t.Fatalf("work_member mismatch:\ngot:  %v\nwant: %v", got.WorkMember, want.WorkMember)
	}
	if !slices.Equal(got.CategoryManga, want.CategoryManga) {
		t.Fatalf("category_manga mismatch:\ngot:  %v\nwant: %v", got.CategoryManga, want.CategoryManga)
	}
	if !slices.Equal(got.CategoryExternalManga, want.CategoryExternalManga) {
		t.Fatalf("category_external_manga mismatch:\ngot:  %v\nwant: %v", got.CategoryExternalManga, want.CategoryExternalManga)
	}
}

func TestScopedSetWorkMarksEmptyAndAliases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	u1 := addWorkManga(t, f.db, source, "/scoped/u1")
	u2 := addWorkManga(t, f.db, source, "/scoped/u2")

	// Empty batch must be a no-op with zero table changes.
	before := dumpFourTables(t, f.db)
	changed, err := f.db.SetWorkMarks(ctx, f.alice, nil)
	if err != nil || changed {
		t.Fatalf("nil batch = %v, %v; want false, nil", changed, err)
	}
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{})
	if err != nil || changed {
		t.Fatalf("empty batch = %v, %v; want false, nil", changed, err)
	}
	assertFourTablesEqual(t, dumpFourTables(t, f.db), before)

	// Seed canonical + non-canonical alias keys for u1 tags.
	// Canonical adds "Alpha" (wins over alias hiding "alpha"), alias adds "Beta".
	canonKey := legacyWorkMarkKey("tags", u1)
	aliasZero := fmt.Sprintf("sukimi.tags.0%d", u1)
	aliasHex := fmt.Sprintf("sukimi.tags.0x%x", u1)
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := putGlobalMark(ctx, tx, f.alice, canonKey, `{"add":["Alpha"],"hide":[]}`); err != nil {
			return err
		}
		if err := putGlobalMark(ctx, tx, f.alice, aliasZero, `{"add":["Beta"],"hide":["alpha"]}`); err != nil {
			return err
		}
		if err := putGlobalMark(ctx, tx, f.alice, aliasHex, `{"add":["Gamma"],"hide":[]}`); err != nil {
			return err
		}
		// Unrelated manga u2 tags must remain untouched.
		return putGlobalMark(ctx, tx, f.alice, legacyWorkMarkKey("tags", u2), `{"add":["Keep"],"hide":[]}`)
	}); err != nil {
		t.Fatal(err)
	}

	// Expected fused order: canonical (aliasRank=0) -> aliasZero ("0<id>") -> aliasHex ("0x<hex>")
	// Because '0'<'0' then 'x' vs digit, both add Beta and Gamma, and Alpha is in added so hide "alpha" is dropped.
	fusedExpected := `{"add":["Alpha","Beta","Gamma"],"hide":[]}`
	newTags := `{"add":["Updated"],"hide":[]}`

	// Multiple edits on the same ungrouped manga in one batch: update tags, then update again, then set favorite & nsfw.
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: u1, Feature: "tags", Previous: fusedExpected, Value: newTags},
		{MangaID: u1, Feature: "tags", Previous: newTags, Value: `{"add":["Final"],"hide":[]}`},
		{MangaID: u1, Feature: "favorite", Previous: "", Value: "12345"},
		{MangaID: u1, Feature: "nsfw", Previous: "", Value: "1"},
	})
	if err != nil || !changed {
		t.Fatalf("multi-edit ungrouped = %v, %v; want true, nil", changed, err)
	}

	// Verify all alias keys were deleted and only canonical key remains for u1, while u2 is untouched.
	gotMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi.tags."})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotMeta) != 2 {
		t.Fatalf("tags meta = %+v; want exactly 2 canonical entries", gotMeta)
	}
	if gotMeta[model.MetaKey{Scope: model.MetaGlobal, Key: canonKey}] != `{"add":["Final"],"hide":[]}` {
		t.Fatalf("u1 tags = %q", gotMeta[model.MetaKey{Scope: model.MetaGlobal, Key: canonKey}])
	}
	if gotMeta[model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", u2)}] != `{"add":["Keep"],"hide":[]}` {
		t.Fatalf("u2 tags modified unexpectedly: %+v", gotMeta)
	}

	// Re-insert an alias key and verify clearing tags deletes BOTH canonical and alias keys.
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		return putGlobalMark(ctx, tx, f.alice, aliasZero, `{"add":["Stale"],"hide":[]}`)
	}); err != nil {
		t.Fatal(err)
	}
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: u1, Feature: "tags", Previous: `{"add":["Final","Stale"],"hide":[]}`, Value: ""},
	})
	if err != nil || !changed {
		t.Fatalf("clear tags with alias = %v, %v; want true, nil", changed, err)
	}
	gotMeta, err = f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi.tags."})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotMeta) != 1 || gotMeta[model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", u2)}] != `{"add":["Keep"],"hide":[]}` {
		t.Fatalf("after clear tags meta = %+v; want only u2", gotMeta)
	}
}

func TestScopedSetWorkMarksUnmaterializedWorkAndRequireUnset(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	m1 := f.manga
	m2 := addWorkManga(t, f.db, source, "/scoped/w-m2")
	w := createTestWork(t, f.db, f.alice, m1, m1, m2)

	// Simulate an unmaterialized legacy work: delete sukimi.work.<wid>, seed legacy marks + alias tag.
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", m1)}: "500",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", m2)}:     "1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := deleteGlobalMark(ctx, tx, f.alice, workMarkKey(w.ID)); err != nil {
			return err
		}
		return putGlobalMark(ctx, tx, f.alice, fmt.Sprintf("sukimi.tags.0%d", m2), `{"add":["LegacyTag"],"hide":[]}`)
	}); err != nil {
		t.Fatal(err)
	}

	// Edit later on the unmaterialized work -> should fuse favorite, nsfw, tags (from alias) and write sukimi.work.<wid>.
	changed, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m2, WorkID: w.ID, Feature: "later", Previous: "", Value: "777", RequireUnset: true},
	})
	if err != nil || !changed {
		t.Fatalf("edit unmaterialized work = %v, %v; want true, nil", changed, err)
	}

	groups, _, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil || len(groups) != 1 {
		t.Fatalf("WorkMarks = %+v, %v", groups, err)
	}
	want := workMarkValues{
		"favorite": "500",
		"later":    "777",
		"nsfw":     "1",
		"tags":     `{"add":["LegacyTag"],"hide":[]}`,
	}
	if !maps.Equal(groups[0].Values, want) {
		t.Fatalf("materialized work values = %+v; want %+v", groups[0].Values, want)
	}

	// Explicitly clear favorite -> stored JSON must retain "favorite":"" so RequireUnset rejects subsequent write.
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: w.ID, Feature: "favorite", Previous: "500", Value: ""},
	})
	if err != nil || !changed {
		t.Fatalf("clear favorite = %v, %v; want true, nil", changed, err)
	}
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: w.ID, Feature: "favorite", Previous: "", Value: "999", RequireUnset: true},
	})
	if changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("RequireUnset on explicitly cleared feature = %v, %v; want false, ErrConflict", changed, err)
	}
}

func TestScopedSetWorkMarksErrorsAndDismissedPreset(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	m1 := f.manga
	m2 := addWorkManga(t, f.db, source, "/scoped/err-m2")
	w := createTestWork(t, f.db, f.alice, m1, m1, m2)

	// Error precedence: edits[0] fails with ErrConflict while edits[1] is ErrInvalid -> must return ErrConflict and rollback.
	before := dumpFourTables(t, f.db)
	changed, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: w.ID, Feature: "nsfw", Previous: "1", Value: "0"}, // stale previous -> ErrConflict
		{MangaID: -1, WorkID: 0, Feature: "invalid", Value: "bad"},              // ErrInvalid
	})
	if changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("error precedence = %v, %v; want false, ErrConflict", changed, err)
	}
	assertFourTablesEqual(t, dumpFourTables(t, f.db), before)

	// Non-existent manga -> ErrNotFound.
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: 999999, Feature: "nsfw", Value: "1"},
	}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing manga err = %v; want ErrNotFound", err)
	}

	// Wrong WorkID -> ErrConflict.
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: 0, Feature: "nsfw", Value: "1"},
	}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("wrong work id err = %v; want ErrConflict", err)
	}

	// Dismissed preset -> skipped with changed=false, err=nil, 4 tables unchanged.
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO preset_dismissed (user_id, preset_key) VALUES (?, 'favorite')`, f.alice)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before = dumpFourTables(t, f.db)
	changed, err = f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: w.ID, Feature: "favorite", Value: "100"},
	})
	if err != nil || changed {
		t.Fatalf("dismissed preset = %v, %v; want false, nil", changed, err)
	}
	assertFourTablesEqual(t, dumpFourTables(t, f.db), before)
}

func TestScopedSetShelfNSFWEquivalence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	m1 := f.manga
	m2 := addWorkManga(t, f.db, source, "/scoped-nsfw/m2")
	m3 := addWorkManga(t, f.db, source, "/scoped-nsfw/m3")
	m4 := addWorkManga(t, f.db, source, "/scoped-nsfw/m4")
	u1 := addWorkManga(t, f.db, source, "/scoped-nsfw/u1")

	wMat := createTestWork(t, f.db, f.alice, m1, m1, m2)
	wUnmat := createTestWork(t, f.db, f.alice, m3, m3, m4)

	// Make wUnmat unmaterialized with legacy favorite + alias tags.
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", m3)}: "888",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := deleteGlobalMark(ctx, tx, f.alice, workMarkKey(wUnmat.ID)); err != nil {
			return err
		}
		return putGlobalMark(ctx, tx, f.alice, fmt.Sprintf("sukimi.tags.0%d", m4), `{"add":["ShelfTag"],"hide":[]}`)
	}); err != nil {
		t.Fatal(err)
	}

	var nsfwShelf int64
	if err := f.db.r.QueryRowContext(ctx, `SELECT id FROM smart_shelf WHERE user_id = ? AND system_key = 'nsfw'`, f.alice).Scan(&nsfwShelf); err != nil {
		t.Fatal(err)
	}

	// Include all three targets + a non-existent manga ID.
	if err := f.db.SetShelfOverrides(ctx, f.alice, nsfwShelf, []model.MangaID{m1, m3, u1, 999999}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	groups, legacy, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil || len(groups) != 2 {
		t.Fatalf("WorkMarks after include = %+v, %v", groups, err)
	}
	for _, g := range groups {
		if g.Values["nsfw"] != "1" {
			t.Fatalf("work %d nsfw = %q; want 1", g.ID, g.Values["nsfw"])
		}
		if g.ID == wUnmat.ID {
			if g.Values["favorite"] != "888" || g.Values["tags"] != `{"add":["ShelfTag"],"hide":[]}` {
				t.Fatalf("unmaterialized work %d lost legacy marks: %+v", g.ID, g.Values)
			}
		}
	}
	if legacy[legacyWorkMarkKey("nsfw", u1)] != "1" {
		t.Fatalf("ungrouped u1 nsfw = %q; want 1", legacy[legacyWorkMarkKey("nsfw", u1)])
	}

	// Exclude then clear.
	if err := f.db.SetShelfOverrides(ctx, f.alice, nsfwShelf, []model.MangaID{m2, u1}, ShelfExclude); err != nil {
		t.Fatal(err)
	}
	groups, legacy, err = f.db.WorkMarks(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if groups[0].ID == wMat.ID && groups[0].Values["nsfw"] != "0" {
		t.Fatalf("wMat after exclude = %+v; want nsfw=0", groups[0].Values)
	}
	if legacy[legacyWorkMarkKey("nsfw", u1)] != "0" {
		t.Fatalf("u1 after exclude = %q; want 0", legacy[legacyWorkMarkKey("nsfw", u1)])
	}

	if err := f.db.SetShelfOverrides(ctx, f.alice, nsfwShelf, []model.MangaID{m1, u1}, ""); err != nil {
		t.Fatal(err)
	}
	groups, legacy, err = f.db.WorkMarks(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if groups[0].ID == wMat.ID {
		if v, ok := groups[0].Values["nsfw"]; !ok || v != "" {
			t.Fatalf("wMat after clear = %+v; want explicit empty nsfw", groups[0].Values)
		}
	}
	if _, exists := legacy[legacyWorkMarkKey("nsfw", u1)]; exists {
		t.Fatalf("u1 nsfw should be deleted after clear, got %+v", legacy)
	}
}

func TestScopedListMetaTargetedBoundaries(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	m1 := f.manga
	m2 := addWorkManga(t, f.db, source, "/listmeta/m2")
	u1 := addWorkManga(t, f.db, source, "/listmeta/u1")
	w := createTestWork(t, f.db, f.alice, m1, m1, m2)

	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: m1, WorkID: w.ID, Feature: "favorite", Value: "111"},
		{MangaID: m1, WorkID: w.ID, Feature: "nsfw", Value: "1"},
		{MangaID: u1, Feature: "later", Value: "222"},
		{MangaID: u1, Feature: "nsfw", Value: "0"},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed a broken JSON work record, an orphan work record with stale favorite, and a stale alias favorite key.
	brokenKey := workMarkKey(9001)
	orphanKey := workMarkKey(9002)
	aliasFavKey := fmt.Sprintf("sukimi.favorite.0%d", u1)
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := putGlobalMark(ctx, tx, f.alice, brokenKey, "{broken-json"); err != nil {
			return err
		}
		if err := putGlobalMark(ctx, tx, f.alice, orphanKey, `{"favorite":"999","later":"","nsfw":"1"}`); err != nil {
			return err
		}
		return putGlobalMark(ctx, tx, f.alice, aliasFavKey, "333")
	}); err != nil {
		t.Fatal(err)
	}

	// Full global scan (Keys == nil) is the ground truth.
	full, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal})
	if err != nil {
		t.Fatal(err)
	}

	checkMatchesFull := func(name string, filter MetaFilter) {
		t.Helper()
		got, err := f.db.ListMeta(ctx, f.alice, filter)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := make(map[model.MetaKey]string)
		for k, v := range full {
			if filter.matchesGlobal(k.Key) {
				want[k] = v
			}
		}
		if !maps.Equal(got, want) {
			t.Fatalf("%s mismatch:\ngot:  %+v\nwant: %+v", name, got, want)
		}
	}

	// 1. Mix of work, broken work, orphan work, legacy preset, alias preset, non-preset, and missing keys.
	checkMatchesFull("mixed", MetaFilter{
		Scope: model.MetaGlobal,
		Keys: []string{
			workMarkKey(w.ID),
			brokenKey,
			orphanKey,
			workMarkKey(99999),
			legacyWorkMarkKey("later", u1),
			legacyWorkMarkKey("favorite", m1),
			legacyWorkMarkKey("nsfw", u1),
			aliasFavKey,
		},
	})

	// 2. Prefix + Keys intersection.
	checkMatchesFull("prefix+keys", MetaFilter{
		Scope:  model.MetaGlobal,
		Prefix: WorkMarkPrefix,
		Keys: []string{
			workMarkKey(w.ID),
			brokenKey,
			legacyWorkMarkKey("later", u1),
		},
	})

	// 3. Target != 0 must skip preset overlay and return empty.
	nonZero := int64(42)
	checkMatchesFull("nonzero-target", MetaFilter{
		Scope:  model.MetaGlobal,
		Target: &nonZero,
		Keys: []string{
			workMarkKey(w.ID),
			legacyWorkMarkKey("later", u1),
		},
	})

	// 4. Empty Keys slice returns empty.
	checkMatchesFull("empty-keys", MetaFilter{
		Scope: model.MetaGlobal,
		Keys:  []string{},
	})

	// 5. > 64 keys to exercise json_each fallback path.
	manyKeys := make([]string, 0, 80)
	manyKeys = append(manyKeys, workMarkKey(w.ID), legacyWorkMarkKey("later", u1), brokenKey)
	for i := range 77 {
		manyKeys = append(manyKeys, "sukimi.favorite."+strconv.Itoa(10000+i))
	}
	checkMatchesFull("large-keys-fallback", MetaFilter{
		Scope: model.MetaGlobal,
		Keys:  manyKeys,
	})

	// Confirm broken JSON was preserved verbatim.
	gotBroken, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Keys: []string{brokenKey}})
	if err != nil {
		t.Fatal(err)
	}
	if got := gotBroken[model.MetaKey{Scope: model.MetaGlobal, Key: brokenKey}]; got != "{broken-json" {
		t.Fatalf("broken JSON passthrough = %q; want %q", got, "{broken-json")
	}
}

func TestScopedSetWorkMarksLargeBatchFallback(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID

	// Create 70 manga (> smallInListLimit=64) to exercise json_each fallback paths in SetWorkMarks.
	edits := make([]WorkMarkEdit, 0, 70)
	for i := range 70 {
		mid := addWorkManga(t, f.db, source, fmt.Sprintf("/large-batch/%d", i))
		feature := "nsfw"
		val := "1"
		switch i % 3 {
		case 1:
			feature = "favorite"
			val = strconv.Itoa(1000 + i)
		case 2:
			feature = "tags"
			val = fmt.Sprintf(`{"add":["T%d"],"hide":[]}`, i)
		}
		edits = append(edits, WorkMarkEdit{MangaID: mid, Feature: feature, Value: val})
	}
	changed, err := f.db.SetWorkMarks(ctx, f.alice, edits)
	if err != nil || !changed {
		t.Fatalf("large batch SetWorkMarks = %v, %v; want true, nil", changed, err)
	}
	// Verify all 70 edits persisted.
	keys := make([]string, 0, len(edits))
	for _, e := range edits {
		keys = append(keys, legacyWorkMarkKey(e.Feature, e.MangaID))
	}
	got, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range edits {
		k := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey(e.Feature, e.MangaID)}
		if strings.TrimSpace(got[k]) != e.Value {
			t.Fatalf("key %s = %q; want %q", k.Key, got[k], e.Value)
		}
	}
}
