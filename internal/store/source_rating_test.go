package store

import (
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func wantSourceRating(t *testing.T, db *DB, id model.SourceID, rating string, nsfw bool) {
	t.Helper()
	s, err := db.Source(t.Context(), id)
	if err != nil || s.ContentRating != rating || s.NSFW != nsfw {
		t.Fatalf("source %d: got %q/%t, %v, want %q/%t", id, s.ContentRating, s.NSFW, err, rating, nsfw)
	}
}

func TestSourceRatingUpgrade(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 27, `INSERT INTO source (id,key,kind,name,nsfw) VALUES
 (1,'old','plugin','Old',1), (2,'plain','plugin','Plain',0), (3,'mihon:3','foreign','Imported',0)`)
	wantSourceRating(t, db, 1, "mixed", true)
	wantSourceRating(t, db, 2, "safe", false)
	wantSourceRating(t, db, 3, "safe", false)
}

func TestSourceRatingUpsert(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for _, tc := range []struct {
		rating string
		legacy bool
		want   string
		nsfw   bool
	}{
		{"adult", false, "adult", true},
		{"unknown", true, "mixed", true},
		{"unknown", false, "safe", false},
		{"mixed", false, "mixed", true},
		{"safe", true, "safe", false},
	} {
		id, err := db.UpsertSource(t.Context(), model.Source{Key: "site", Kind: model.SourcePlugin, Name: "Site", ContentRating: tc.rating, NSFW: tc.legacy})
		if err != nil {
			t.Fatal(err)
		}
		wantSourceRating(t, db, id, tc.want, tc.nsfw)
	}
}

func TestSourceRatingPluginAndBackup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)
	resolve := func() model.SourceID {
		t.Helper()
		id, _, err := db.ResolveMihonBackupSource(ctx, 42, "Imported")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	wantSourceRating(t, db, resolve(), "safe", false)
	install := func(version, rating string, legacy bool) {
		t.Helper()
		rec := PluginRecord{ID: "p", Version: version, Manifest: []byte(`{}`)}
		src := PluginSource{Key: "site", Name: "Site", MihonIDs: []int64{42}, ContentRating: rating, NSFW: legacy}
		if _, err := db.InstallPlugin(ctx, rec, []PluginSource{src}); err != nil {
			t.Fatal(err)
		}
	}
	install("1.0.0", "", true)
	id := resolve()
	wantSourceRating(t, db, id, "mixed", true)
	install("2.0.0", "adult", false)
	wantSourceRating(t, db, resolve(), "adult", true)
	if err := db.UninstallPlugin(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	wantSourceRating(t, db, id, "adult", true)
	path := filepath.Join(t.TempDir(), "snapshot.db")
	if err := db.Snapshot(ctx, path); err != nil {
		t.Fatal(err)
	}
	restored := openAt(t, path)
	sources, err := restored.Sources(ctx)
	if err != nil || len(sources) != 1 || sources[0].ID != id || sources[0].PluginID != "" || sources[0].ContentRating != "adult" || !sources[0].NSFW {
		t.Fatalf("restored sources = %+v, %v", sources, err)
	}
	install("3.0.0", "", false)
	wantSourceRating(t, db, id, "safe", false)
}
