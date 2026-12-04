package store

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const migrationSums = "testdata/migrations.sum"

// TestMigrationsAreImmutable pins every committed migration by hash.
// Databases in the field have already run them, so a schema change is a new
// migration, never an edit to an old one.
func TestMigrationsAreImmutable(t *testing.T) {
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.FromSlash(migrationSums))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pinned := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok {
			t.Fatalf("%s: malformed line %q", migrationSums, sc.Text())
		}
		pinned[name] = sum
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		h := sha256.Sum256([]byte(m.sql))
		got := hex.EncodeToString(h[:])
		want, ok := pinned[m.name]
		delete(pinned, m.name)
		switch {
		case !ok:
			t.Errorf("%s is not pinned: once it is final, append %q to %s", m.name, got+"  "+m.name, migrationSums)
		case got != want:
			t.Errorf("%s changed after it was pinned: restore it and put the change in a new migration", m.name)
		}
	}
	for name := range pinned {
		t.Errorf("pinned migration %s is gone: migrations are never removed or renamed", name)
	}
}

// TestSchemaConventions checks the rules every table follows, including
// tables added later: STRICT typing, and catalog data kept apart from user
// data so that no query can tie one user's rows to another's.
func TestSchemaConventions(t *testing.T) {
	db := openTest(t)
	// Tables without an owner. Everything else belongs to a user.
	shared := []string{
		"catalog_id_floor", "chapter", "download", "instance", "manga", "plugin", "plugin_repo",
		"schema_migrations", "server_setting", "source", "source_alias", "source_setting",
		"task_run", "user_id_floor", "users",
	}
	// Shipped without STRICT. Its one column only ever holds max(id) of an
	// INTEGER PRIMARY KEY, so rebuilding it in a migration would buy nothing.
	notStrict := []string{"user_id_floor"}

	tables := map[string]bool{} // name -> strict
	rows, err := db.r.Query(`SELECT name, strict FROM pragma_table_list WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		var strict bool
		if err := rows.Scan(&name, &strict); err != nil {
			t.Fatal(err)
		}
		tables[name] = strict
	}
	rows.Close()
	if len(tables) < 20 {
		t.Fatalf("found only %d tables", len(tables))
	}

	hasUser := map[string]bool{}
	for name, strict := range tables {
		if !strict && !slices.Contains(notStrict, name) {
			t.Errorf("table %s is not STRICT", name)
		}
		var n int
		if err := db.r.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = 'user_id'`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		hasUser[name] = n > 0
		if slices.Contains(shared, name) == hasUser[name] {
			if hasUser[name] {
				t.Errorf("shared table %s has a user_id column: catalog data carries no owner", name)
			} else {
				t.Errorf("table %s has no user_id: give it one, or list it as shared here if it holds no personal data", name)
			}
		}
	}

	type fk struct {
		id          int
		table, from string
		onDelete    string
	}
	for name := range tables {
		if !hasUser[name] {
			continue
		}
		rows, err := db.r.Query(`SELECT id, "table", "from", on_delete FROM pragma_foreign_key_list(?)`, name)
		if err != nil {
			t.Fatal(err)
		}
		groups := map[int][]fk{}
		for rows.Next() {
			var k fk
			if err := rows.Scan(&k.id, &k.table, &k.from, &k.onDelete); err != nil {
				t.Fatal(err)
			}
			groups[k.id] = append(groups[k.id], k)
		}
		rows.Close()
		owned := false
		for _, g := range groups {
			cols := make([]string, len(g))
			for i, k := range g {
				cols[i] = k.from
			}
			withUser := slices.Contains(cols, "user_id")
			owned = owned || withUser
			switch {
			case g[0].table == "users" && g[0].onDelete != "CASCADE":
				t.Errorf("%s.user_id must be ON DELETE CASCADE so deleting a user removes it", name)
			case g[0].table != "users" && hasUser[g[0].table] && !withUser:
				t.Errorf("%s references %s by %v without user_id: use a composite (user_id, ...) key", name, g[0].table, cols)
			}
		}
		if !owned {
			t.Errorf("%s.user_id has no foreign key to users or to another per-user table", name)
		}
	}
}
