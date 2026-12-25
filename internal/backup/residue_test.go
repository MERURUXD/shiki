package backup

import (
	"bytes"
	"cmp"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"google.golang.org/protobuf/encoding/protowire"
)

func throughMihonWire(t *testing.T, b *mihon.Backup) *mihon.Backup {
	t.Helper()
	var wire bytes.Buffer
	if err := mihon.Encode(&wire, b); err != nil {
		t.Fatal(err)
	}
	decoded, err := mihon.Decode(&wire, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestMihonHistoryAndSourceResidueRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	field := func(value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, 601, protowire.VarintType), value)
	}
	first, second, orphan, used, unused := field(1), field(2), field(3), field(4), field(5)
	in := throughMihonWire(t, &mihon.Backup{
		Sources: []mihon.Source{
			{Name: "Fictional", SourceID: 42, Unknown: used},
			{Name: "Unused", SourceID: 67, Unknown: unused},
		},
		Manga: []mihon.Manga{{
			Source: 42, URL: "fiction", Favorite: true,
			Chapters: []mihon.Chapter{{URL: "chapter"}},
			History: []mihon.History{
				{URL: "chapter", LastRead: 1000, ReadDuration: 10, Unknown: first},
				{URL: "chapter", LastRead: 2000, ReadDuration: 20, Unknown: second},
				{URL: "absent", LastRead: 3000, ReadDuration: 40, Unknown: orphan},
			},
		}},
	})
	check := func(out *mihon.Backup) {
		t.Helper()
		history := byKey(out)[[2]any{int64(42), "fiction"}].History
		wantHistory := []mihon.History{
			{URL: "absent", LastRead: 3000, ReadDuration: 40, Unknown: orphan},
			{URL: "chapter", LastRead: 2000, ReadDuration: 30, Unknown: slices.Concat(first, second)},
		}
		if !reflect.DeepEqual(history, wantHistory) {
			t.Errorf("history = %+v, want %+v", history, wantHistory)
		}
		sources := slices.Clone(out.Sources)
		slices.SortFunc(sources, func(a, b mihon.Source) int {
			return cmp.Compare(a.SourceID, b.SourceID)
		})
		if !reflect.DeepEqual(sources, in.Sources) {
			t.Errorf("sources = %+v, want %+v", sources, in.Sources)
		}
	}
	for range 2 {
		if rep := e.mustImport(t, e.alice, in); rep.OrphanHistory != 1 {
			t.Fatalf("unmatched history report = %+v", rep)
		}
		check(throughMihonWire(t, e.mustExport(t, e.alice)))
	}
	fresh := newEnv(t)
	fresh.mustImport(t, fresh.alice, throughMihonWire(t, e.mustExport(t, e.alice)))
	check(throughMihonWire(t, fresh.mustExport(t, fresh.alice)))

	e.mustImport(t, e.bob, &mihon.Backup{Manga: []mihon.Manga{{
		Source: 42, URL: "fiction", Favorite: true, Chapters: []mihon.Chapter{{URL: "chapter"}},
		History: []mihon.History{{URL: "chapter", LastRead: 4000}},
	}}})
	bob := e.mustExport(t, e.bob)
	if len(bob.Sources) != 1 || len(bob.Sources[0].Unknown) != 0 ||
		len(bob.Manga[0].History) != 1 || len(bob.Manga[0].History[0].Unknown) != 0 {
		t.Fatalf("another user's backup contains retained fields: %+v", bob)
	}
	if n, err := e.db.ClearHistory(e.ctx, e.alice, store.HistoryClear{All: true}); err != nil || n != 1 {
		t.Fatalf("cleared history = %d, err=%v; want one tracked chapter", n, err)
	}
	if out := e.mustExport(t, e.alice); len(out.Manga[0].History) != 0 {
		t.Fatalf("cleared history reappeared in backup: %+v", out.Manga[0].History)
	}
}

func TestMihonHistoryResidueFollowsChapterAndDoesNotAddTime(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	orphan := []byte{0x50, 0x01}
	matched := []byte{0x58, 0x02}
	b := &mihon.Backup{Manga: []mihon.Manga{{
		Source: 42, URL: "fiction", Favorite: true,
		History: []mihon.History{{URL: "old", LastRead: 1000, ReadDuration: 50, Unknown: orphan}},
	}}}
	e.mustImport(t, e.alice, b)
	b.Manga[0].Chapters = []mihon.Chapter{{URL: "old", ChapterNumber: 1}}
	b.Manga[0].History = []mihon.History{{URL: "old", LastRead: 2000, ReadDuration: 20, Unknown: matched}}
	e.mustImport(t, e.alice, b)
	want := mihon.History{URL: "old", LastRead: 2000, ReadDuration: 20, Unknown: slices.Concat(matched, orphan)}
	check := func(out *mihon.Backup, want mihon.History) {
		t.Helper()
		got := out.Manga[0].History
		if !reflect.DeepEqual(got, []mihon.History{want}) {
			t.Fatalf("history = %+v, want %+v", got, want)
		}
	}
	out := throughMihonWire(t, e.mustExport(t, e.alice))
	check(out, want)
	e.mustImport(t, e.alice, out)
	check(e.mustExport(t, e.alice), want)

	lib, err := e.db.LibraryItems(e.ctx, e.alice)
	if err != nil || len(lib) != 1 {
		t.Fatalf("library = %+v, err=%v", lib, err)
	}
	id := lib[0].Manga.ID
	// Clear by chapter before a subsequent import can bring the fields back.
	chs, err := e.db.Chapters(e.ctx, id)
	if err != nil || len(chs) != 1 {
		t.Fatalf("chapters = %+v, err=%v", chs, err)
	}
	if n, err := e.db.ClearHistory(e.ctx, e.alice, store.HistoryClear{Chapters: []model.ChapterID{chs[0].ID}}); err != nil || n != 1 {
		t.Fatalf("cleared = %d, err=%v", n, err)
	}
	if got := e.mustExport(t, e.alice).Manga[0].History; len(got) != 0 {
		t.Fatalf("cleared history reappeared: %+v", got)
	}
	e.mustImport(t, e.alice, out)
	res, err := e.db.SyncChapters(e.ctx, id, []model.ChapterInfo{{URL: "new", Number: 1}})
	if err != nil || res.Transferred != 1 {
		t.Fatalf("refresh = %+v, err=%v", res, err)
	}
	want.URL = "new"
	check(e.mustExport(t, e.alice), want)
}

func TestMihonSourceResidueKeepsOriginalAlias(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	field := []byte{0x50, 0x01}
	e.mustImport(t, e.alice, &mihon.Backup{
		Sources: []mihon.Source{{Name: "Backup source", SourceID: 42, Unknown: field}},
		Manga:   []mihon.Manga{{Source: 42, URL: "fiction", Favorite: true}},
	})
	_, err := e.db.InstallPlugin(e.ctx, store.PluginRecord{ID: "fiction", Version: "1.0.0", Manifest: []byte("{}")},
		[]store.PluginSource{{Key: "fiction", Name: "Installed source", MihonIDs: []int64{41, 42}}})
	if err != nil {
		t.Fatal(err)
	}
	out := throughMihonWire(t, e.mustExport(t, e.alice))
	if len(out.Manga) != 1 || out.Manga[0].Source != 41 {
		t.Fatalf("manga = %+v, want export under the canonical source ID 41", out.Manga)
	}
	want := []mihon.Source{{Name: "Installed source", SourceID: 41}, {Name: "Backup source", SourceID: 42, Unknown: field}}
	if !reflect.DeepEqual(out.Sources, want) {
		t.Fatalf("sources = %+v, want %+v", out.Sources, want)
	}
}

func TestMihonDuplicateCategoryNamesRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := protowire.AppendVarint(protowire.AppendTag(nil, 601, protowire.VarintType), 23)
	second := protowire.AppendVarint(protowire.AppendTag(nil, 602, protowire.VarintType), 42)
	in := throughMihonWire(t, &mihon.Backup{
		Categories: []mihon.Category{
			{Name: "Reading", Order: 3, Flags: 64, Unknown: second, Meta: map[string]string{"shared": "last", "second": "2"}},
			{Name: "Reading", Order: 1, Unknown: first, Meta: map[string]string{"shared": "first", "first": "1"}},
			{Name: "Later", Order: 2},
			{Name: "Reading", Order: 4, Flags: 128},
		},
		Manga: []mihon.Manga{
			{Source: copyID, URL: "first", Favorite: true, Categories: []int64{1, 3}},
			{Source: copyID, URL: "second", Favorite: true, Categories: []int64{3, 4}},
		},
	})
	want := []mihon.Category{
		{Name: "Reading", Order: 3, Flags: 64, Unknown: slices.Concat(first, second), Meta: map[string]string{"shared": "last", "first": "1", "second": "2"}},
		{Name: "Later", Order: 4},
	}
	want = append(defaultCategories(), want...)
	check := func(out *mihon.Backup) {
		t.Helper()
		if !reflect.DeepEqual(out.Categories, want) {
			t.Errorf("categories = %+v, want %+v", out.Categories, want)
		}
		byURL := byKey(out)
		for _, url := range []string{"first", "second"} {
			m := byURL[[2]any{int64(copyID), url}]
			if !slices.Equal(m.Categories, []int64{3}) {
				t.Errorf("%s categories = %v, want [3]", url, m.Categories)
			}
		}
	}
	for range 2 {
		e.mustImport(t, e.alice, in)
		check(throughMihonWire(t, e.mustExport(t, e.alice)))
	}
	fresh := newEnv(t)
	fresh.mustImport(t, fresh.alice, throughMihonWire(t, e.mustExport(t, e.alice)))
	check(throughMihonWire(t, fresh.mustExport(t, fresh.alice)))
}

func TestMihonExistingCategoryImportRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.db.CreateCategory(e.ctx, e.alice, "Reading"); err != nil {
		t.Fatal(err)
	}
	field := func(value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, 601, protowire.VarintType), value)
	}
	shared, first, second := field(1), field(2), field(3)
	old := &mihon.Backup{Categories: []mihon.Category{
		{Name: "Reading", Order: 1, Unknown: shared, Meta: map[string]string{"shared": "old", "first": "1"}},
		{Name: "Reading", Order: 2, Flags: 64, Unknown: first},
	}}
	next := &mihon.Backup{Categories: []mihon.Category{
		{Name: "Reading", Order: 1, Unknown: slices.Concat(shared, second), Meta: map[string]string{"shared": "new", "second": "2"}},
		{Name: "Reading", Order: 2, Flags: 128, Unknown: shared},
	}}
	old, next = throughMihonWire(t, old), throughMihonWire(t, next)
	merged := slices.Concat(shared, first, second, shared)
	for _, step := range []struct {
		name    string
		in      *mihon.Backup
		unknown []byte
		meta    map[string]string
	}{
		{"fill locally created category", old, slices.Concat(shared, first), map[string]string{"shared": "old", "first": "1"}},
		{"merge different backup", next, merged, map[string]string{"shared": "old", "first": "1", "second": "2"}},
		{"repeat different backup", next, merged, map[string]string{"shared": "old", "first": "1", "second": "2"}},
		{"repeat first backup", old, merged, map[string]string{"shared": "old", "first": "1", "second": "2"}},
	} {
		t.Run(step.name, func(t *testing.T) {
			e.mustImport(t, e.alice, step.in)
			out := throughMihonWire(t, e.mustExport(t, e.alice))
			if len(out.Categories) != 4 || out.Categories[3].Name != "Reading" {
				t.Fatalf("categories = %+v, want one Reading category", out.Categories)
			}
			got := out.Categories[3]
			if got.Flags != 64 {
				t.Errorf("flags = %d, want 64", got.Flags)
			}
			if !bytes.Equal(got.Unknown, step.unknown) {
				t.Errorf("unknown fields = %x, want %x", got.Unknown, step.unknown)
			}
			if !reflect.DeepEqual(got.Meta, step.meta) {
				t.Errorf("meta = %v, want %v", got.Meta, step.meta)
			}
		})
	}
}

func TestMihonMalformedCategoryResidueRollsBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// Seed a legacy blob directly since the wire decoder rejects truncated fields.
	truncated := protowire.AppendTag(nil, 601, protowire.VarintType)
	legacy := &mihon.Backup{Categories: []mihon.Category{
		{Name: "Reading", Unknown: truncated, Meta: map[string]string{"shared": "old"}},
	}}
	e.mustImport(t, e.alice, legacy)
	before := e.mustExport(t, e.alice).Categories

	in := throughMihonWire(t, &mihon.Backup{Categories: []mihon.Category{
		{Name: "Added"},
		{Name: "Reading", Order: 1, Flags: 64, Unknown: protowire.AppendVarint(slices.Clone(truncated), 1), Meta: map[string]string{"shared": "new"}},
	}})
	if _, err := Import(e.ctx, e.db, e.alice, in, Options{}, nil); err == nil {
		t.Error("import accepted malformed stored category fields")
	}
	if after := e.mustExport(t, e.alice).Categories; !reflect.DeepEqual(after, before) {
		t.Errorf("categories after failed import = %+v, want %+v", after, before)
	}
}

func TestMihonCategoryResidueBudget(t *testing.T) {
	t.Parallel()
	const limit = 8 << 20
	e := newEnv(t)
	field := func(number protowire.Number) []byte {
		size := limit/2 - protowire.SizeTag(number) - protowire.SizeVarint(limit/2)
		return protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), make([]byte, size))
	}
	first, second, third := field(601), field(602), field(603)
	fill := &mihon.Backup{Categories: []mihon.Category{
		{Name: "Reading", Unknown: first},
		{Name: "Later", Order: 1, Unknown: second},
	}}
	e.mustImport(t, e.alice, fill)
	e.mustImport(t, e.alice, fill)
	exported := e.mustExport(t, e.alice)
	roundTrip, err := mihon.Decode(bytes.NewReader(exported.Marshal()), 12*limit)
	if err != nil {
		t.Fatalf("decode export at the category residue limit: %v", err)
	}
	before := roundTrip.Categories
	if len(before) != 5 || !bytes.Equal(before[3].Unknown, first) || !bytes.Equal(before[4].Unknown, second) {
		t.Fatal("export at the limit did not preserve all category fields")
	}

	for _, name := range []string{"Reading", "New"} {
		t.Run(name, func(t *testing.T) {
			in := &mihon.Backup{Categories: []mihon.Category{
				{Name: "Added earlier"},
				{Name: name, Order: 1, Unknown: third},
			}}
			if _, err := Import(e.ctx, e.db, e.alice, in, Options{}, nil); !errors.Is(err, mihon.ErrTooLarge) {
				t.Fatalf("import error = %v, want size limit", err)
			}
			if after := e.mustExport(t, e.alice).Categories; !reflect.DeepEqual(after, before) {
				t.Fatal("rejected import changed categories or their residue")
			}
		})
	}

	e.mustImport(t, e.bob, &mihon.Backup{Categories: []mihon.Category{{Name: "Reading", Unknown: third}}})
	out := e.mustExport(t, e.bob)
	if len(out.Categories) != 4 || !bytes.Equal(out.Categories[3].Unknown, third) {
		t.Fatal("another user's residue budget was affected")
	}
}

func TestMihonDecodeCategoryResidueBudget(t *testing.T) {
	t.Parallel()
	const limit = 8 << 20
	field := protowire.AppendBytes(protowire.AppendTag(nil, 601, protowire.BytesType), make([]byte, limit/2))
	b := &mihon.Backup{Categories: []mihon.Category{
		{Name: "Reading", Unknown: field},
		{Name: "Later", Unknown: field},
	}}
	if _, err := mihon.Decode(bytes.NewReader(b.Marshal()), 12*limit); !errors.Is(err, mihon.ErrTooLarge) {
		t.Fatalf("decode error = %v, want size limit", err)
	}
}

func TestMihonCategoryResidueMergeScratchBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var dense []byte
	for i := range 300_000 {
		dense = protowire.AppendTag(dense, 601, protowire.VarintType)
		dense = protowire.AppendVarint(dense, uint64(i))
	}
	fill := &mihon.Backup{Categories: []mihon.Category{{Name: "Reading", Unknown: dense}}}
	e.mustImport(t, e.alice, fill)

	incoming := slices.Clone(dense)
	incoming[0] ^= 1 << 3 // Change the first field number and keep the same wire type.
	in := &mihon.Backup{Categories: []mihon.Category{{Name: "Reading", Unknown: incoming}}}
	if _, err := Import(e.ctx, e.db, e.alice, in, Options{}, nil); !errors.Is(err, mihon.ErrTooLarge) {
		t.Fatalf("merge error = %v, want size limit for the field index", err)
	}
	out := e.mustExport(t, e.alice)
	if len(out.Categories) != 4 || !bytes.Equal(out.Categories[3].Unknown, dense) {
		t.Fatal("rejected merge changed stored residue")
	}
	e.mustImport(t, e.alice, fill)
}
