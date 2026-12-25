package store

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

func TestImportMihonSourceResidueRollsBackAtLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	const limit = 128
	old := MihonSourceResidue{ID: 42, Name: "Old", Data: []byte{0x50, 1}}
	if err := f.db.ImportMihonSourceResidue(ctx, f.alice, []MihonSourceResidue{old}, limit); err != nil {
		t.Fatal(err)
	}
	attempt := []MihonSourceResidue{
		{ID: 42, Name: "Replacement", Data: []byte{0x50, 2}},
		{ID: 67, Name: "Unused", Data: []byte{0x50, 3}},
	}
	if err := f.db.ImportMihonSourceResidue(ctx, f.alice, attempt, limit); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("import error = %v, want the retained source limit", err)
	}
	out, err := f.db.ExportUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.SourceResidue) != 1 || out.SourceResidue[0].ID != old.ID || out.SourceResidue[0].Name != old.Name ||
		!bytes.Equal(out.SourceResidue[0].Data, old.Data) {
		t.Fatalf("retained sources after rejected import = %+v, want %+v", out.SourceResidue, old)
	}
}

func TestImportCategoriesLegacyResidue(t *testing.T) {
	t.Parallel()
	const limit = 8
	ctx := context.Background()
	db := openTest(t)
	user, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	field := []byte{0x18, 1}
	old := []ImportCategory{
		{Name: "large", Residue: bytes.Repeat(field, 5)},
		{Name: "one", Residue: bytes.Repeat(field, 3)},
		{Name: "two", Residue: bytes.Repeat(field, 3)},
	}
	for sort, c := range old {
		if _, err := db.w.ExecContext(ctx, `INSERT INTO category (user_id, name, sort, residue)
			VALUES (?, ?, ?, ?)`, user.ID, c.Name, sort+3, c.Residue); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ImportCategories(ctx, user.ID, []ImportCategory{
		{Name: "large", Flags: 64},
		{Name: "one", Residue: field},
	}, false, limit, mihon.MergeCategoryResidue); err != nil {
		t.Fatalf("zero-growth import within read budget: %v", err)
	}

	merges := 0
	merge := func(existing, incoming []byte, maxGrowth int) ([]byte, error) {
		merges++
		return mihon.MergeCategoryResidue(existing, incoming, maxGrowth)
	}
	if _, err := db.ImportCategories(ctx, user.ID, []ImportCategory{
		{Name: "large", Residue: field},
	}, false, limit, merge); err == nil || merges != 0 {
		t.Fatalf("oversized legacy row: error %v, merges %d, want rejection before merge", err, merges)
	}
	if _, err := db.ImportCategories(ctx, user.ID, []ImportCategory{
		{Name: "one", Residue: field, Flags: 128},
		{Name: "two", Residue: field},
	}, false, limit, merge); err == nil || merges != 1 {
		t.Fatalf("oversized legacy aggregate: error %v, merges %d, want rejection before second merge", err, merges)
	}
	out, err := db.ExportUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	out.Categories = out.Categories[3:]
	if len(out.Categories) != len(old) || out.Categories[0].Flags != 64 || out.Categories[1].Flags != 0 {
		t.Fatalf("legacy categories after import: %+v", out.Categories)
	}
	for i, c := range out.Categories {
		if c.Name != old[i].Name || !bytes.Equal(c.Residue, old[i].Residue) {
			t.Fatalf("legacy category %d changed: %+v", i, c)
		}
	}
}
