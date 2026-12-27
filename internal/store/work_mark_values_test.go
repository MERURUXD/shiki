package store

import (
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestLegacyWorkMarkKeys(t *testing.T) {
	t.Parallel()
	features := []string{"favorite", "later", "nsfw", "tags"}
	if !slices.Equal(workMarkFeatures, features) {
		t.Fatalf("workMarkFeatures = %v, want %v", workMarkFeatures, features)
	}
	for i, key := range []string{"sukimi.favorite.42", "sukimi.later.42", "sukimi.nsfw.m.42", "sukimi.tags.42"} {
		feature := features[i]
		if got := legacyWorkMarkKey(feature, 42); got != key {
			t.Errorf("legacyWorkMarkKey(%q, 42) = %q, want %q", feature, got, key)
		}
		if got, id, ok := parseLegacyWorkMarkKey(key); !ok || got != feature || id != 42 {
			t.Errorf("parseLegacyWorkMarkKey(%q) = %q, %d, %t", key, got, id, ok)
		}
	}

	for _, feature := range []string{"favorite", "later", "tags"} {
		prefix := "sukimi." + feature + "."
		for _, alias := range []string{"0042", "+42", "42.", "42.00", "4.2e1", "\u00a0\ufeff42\n", "0x2A", "0o52", "0B101010"} {
			if got, id, ok := parseLegacyWorkMarkKey(prefix + alias); !ok || got != feature || id != 42 {
				t.Errorf("parseLegacyWorkMarkKey(%q) = %q, %d, %t, want %q, 42, true", prefix+alias, got, id, ok, feature)
			}
		}
		for _, invalid := range []string{"", "0", "-42", "4.2", "42.extra", "4_2", "0x1.5p5", "+0x2a", "0x+2a", "Infinity", "NaN", "\u008542", "9007199254740992"} {
			if _, _, ok := parseLegacyWorkMarkKey(prefix + invalid); ok {
				t.Errorf("parseLegacyWorkMarkKey(%q) accepted invalid ID", prefix+invalid)
			}
		}
	}
	for _, key := range []string{"sukimi.nsfw.m.042", "sukimi.nsfw.m.+42", "sukimi.nsfw.m.42.0", "sukimi.nsfw.m.0x2A", "sukimi.nsfw.m.9007199254740992", "sukimi.nsfw.c.42", "sukimi.nsfw.s.42", "sukimi.nsfw.42", "other.later.42", "sukimi.unknown.42"} {
		if _, _, ok := parseLegacyWorkMarkKey(key); ok {
			t.Errorf("parseLegacyWorkMarkKey(%q) accepted invalid key", key)
		}
	}
	for _, key := range []string{"sukimi.favorite.9007199254740991", "sukimi.nsfw.m.9007199254740991"} {
		if _, id, ok := parseLegacyWorkMarkKey(key); !ok || id != 9007199254740991 {
			t.Errorf("parseLegacyWorkMarkKey(%q) = ID %d, ok %t", key, id, ok)
		}
	}
}

func TestLegacyWorkMarkMangaID(t *testing.T) {
	t.Parallel()
	for _, key := range []string{
		"sukimi.favorite.42",
		"sukimi.favorite.0x2A",
		"sukimi.later.0o52",
		"sukimi.tags.0b101010",
		"sukimi.tags. 0042 ",
		"sukimi.favorite.4.2e1",
		"sukimi.nsfw.m.42",
	} {
		id, ok := LegacyWorkMarkMangaID(model.MetaKey{Scope: model.MetaGlobal, Key: key})
		if !ok || id != 42 {
			t.Errorf("LegacyWorkMarkMangaID(global, %q) = %d, %t, want 42, true", key, id, ok)
		}
	}
	for _, k := range []model.MetaKey{
		{Scope: model.MetaGlobal, Key: "sukimi.nsfw.c.42"},
		{Scope: model.MetaGlobal, Key: "sukimi.nsfw.s.42"},
		{Scope: model.MetaGlobal, Key: "sukimi.work.42"},
		{Scope: model.MetaGlobal, Key: "sukimi.favorite.0"},
		{Scope: model.MetaManga, TargetID: 42, Key: "sukimi.favorite.42"},
		{Scope: model.MetaChapter, TargetID: 42, Key: "sukimi.favorite.42"},
		{Scope: model.MetaCategory, TargetID: 42, Key: "sukimi.favorite.42"},
	} {
		if id, ok := LegacyWorkMarkMangaID(k); ok {
			t.Errorf("LegacyWorkMarkMangaID(%+v) = %d, true, want false", k, id)
		}
	}
}

func TestFuseLegacyWorkMarksDeterministic(t *testing.T) {
	t.Parallel()
	meta := map[string]string{
		"sukimi.favorite.2":   "9",
		"sukimi.favorite.002": " 1e2 ",
		"sukimi.favorite.10":  "100",
		"sukimi.favorite.3":   "999",
		"sukimi.later.2":      "50",
		"sukimi.later.10.0":   "50.5",
		"sukimi.later.0x2":    "-100",
		"sukimi.later.+10":    "Infinity",
		"sukimi.nsfw.m.2":     "0",
		"sukimi.nsfw.m.3":     "0",
		"sukimi.nsfw.m.10":    "1",
		"sukimi.nsfw.m.010":   "0",
		"sukimi.tags.2":       `{"add":["  Romance  ",12,""],"hide":["spoiler","early","ONE","one"]}`,
		"sukimi.tags.002":     `{"add":["ROMANCE","Alias","Early"],"hide":["alias hidden"]}`,
		"sukimi.tags.10":      `{"add":["Spoiler","Last"],"hide":["romance","ONE","Two","alias HIDDEN"]}`,
		"sukimi.tags.+10":     `{"add":"invalid","hide":["three"]}`,
		"sukimi.tags.00010":   `{"add":`,
		"sukimi.tags.3":       `{"add":["Nonmember"]}`,
	}
	want := workMarkValues{
		"favorite": "100",
		"later":    "50",
		"nsfw":     "1",
		"tags":     `{"add":["Romance","Alias","Early","Spoiler","Last"],"hide":["ONE","alias hidden","Two","three"]}`,
	}
	for _, ids := range [][]model.MangaID{{10, 2}, {2, 10}, {10, 2, 10}} {
		original := slices.Clone(ids)
		for range 15 {
			if got := fuseLegacyWorkMarks(ids, meta); !maps.Equal(got, want) {
				t.Fatalf("fuseLegacyWorkMarks(%v) = %#v, want %#v", ids, got, want)
			}
		}
		if !slices.Equal(ids, original) {
			t.Fatalf("fuseLegacyWorkMarks changed members from %v to %v", original, ids)
		}
	}
}

func TestFuseLegacyWorkMarksNSFW(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, first, second, want string
	}{
		{"all allow", "0", "0", "0"},
		{"allow and missing inherit", "0", "", ""},
		{"allow and invalid inherit", "0", " 0 ", ""},
		{"allow and hide", "0", "1", "1"},
		{"hide and missing", "1", "", "1"},
		{"missing", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]string{
				"sukimi.nsfw.m.1":  tc.first,
				"sukimi.nsfw.m.2":  tc.second,
				"sukimi.nsfw.m.02": "1",
				"sukimi.nsfw.c.1":  "1",
				"sukimi.nsfw.s.1":  "1",
			}
			got, exists := fuseLegacyWorkMarks([]model.MangaID{1, 2}, meta)["nsfw"]
			if got != tc.want || exists != (tc.want != "") {
				t.Fatalf("nsfw = %q (present %t), want %q (present %t)", got, exists, tc.want, tc.want != "")
			}
		})
	}
}

func TestFuseLegacyWorkMarksEmptyAndZero(t *testing.T) {
	t.Parallel()
	meta := map[string]string{
		"sukimi.favorite.1": "",
		"sukimi.later.1":    "0",
		"sukimi.nsfw.m.1":   "0",
		"sukimi.tags.1":     `{"add":[],"hide":[]}`,
	}
	if got := fuseLegacyWorkMarks(nil, meta); len(got) != 0 {
		t.Fatalf("no manga: got %#v", got)
	}
	if got, want := fuseLegacyWorkMarks([]model.MangaID{1}, meta), (workMarkValues{"favorite": "0", "later": "0", "nsfw": "0"}); !maps.Equal(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestMergeWorkMarkValues(t *testing.T) {
	t.Parallel()
	for _, feature := range []string{"favorite", "later", "tags"} {
		target := workMarkValues{feature: ""}
		source := workMarkValues{"favorite": "100", "later": "200", "tags": `{"add":["Alias"],"hide":[]}`}
		original := maps.Clone(source)
		want := maps.Clone(source)
		want[feature] = ""
		mergeWorkMarkValues(target, source)
		if !maps.Equal(target, want) || !maps.Equal(source, original) {
			t.Errorf("merge preserving cleared %q: target = %#v, want %#v", feature, target, want)
		}
	}
	for _, tc := range []struct {
		left, right workMarkValues
		value       string
		present     bool
	}{
		{workMarkValues{"nsfw": "0"}, workMarkValues{"nsfw": "1"}, "1", true},
		{workMarkValues{"nsfw": "1"}, workMarkValues{"nsfw": ""}, "1", true},
		{workMarkValues{"nsfw": "0"}, workMarkValues{"nsfw": "0"}, "0", true},
		{workMarkValues{}, workMarkValues{"nsfw": "0"}, "", true},
		{workMarkValues{}, workMarkValues{}, "", false},
	} {
		mergeWorkMarkValues(tc.left, tc.right)
		if got, present := tc.left["nsfw"]; got != tc.value || present != tc.present {
			t.Errorf("merged NSFW = %q/%v, want %q/%v", got, present, tc.value, tc.present)
		}
	}
	target := workMarkValues{"tags": `{"add":["海","Forest"],"hide":["雾","北"]}`}
	mergeWorkMarkValues(target, workMarkValues{"tags": `{"add":["forest","雾"],"hide":["海","山"]}`})
	if got, want := target["tags"], `{"add":["海","Forest","雾"],"hide":["北","山"]}`; got != want {
		t.Errorf("merged tags = %s, want %s", got, want)
	}
}

func TestValidWorkMarkValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		feature, value string
		want           bool
	}{
		{"favorite", "", true},
		{"later", "", true},
		{"nsfw", "", true},
		{"tags", "", true},
		{"favorite", "1e2", true},
		{"favorite", "NaN", false},
		{"later", "-1", false},
		{"nsfw", "0", true},
		{"nsfw", "2", false},
		{"tags", `{"add":["Romance"]}`, true},
		{"tags", `{"add":[false]}`, false},
		{"tags", `{"hide":"Romance"}`, false},
		{"tags", "null", false},
		{"unknown", "", false},
	} {
		if got := validWorkMarkValue(tc.feature, tc.value); got != tc.want {
			t.Errorf("validWorkMarkValue(%q, %q) = %t, want %t", tc.feature, tc.value, got, tc.want)
		}
	}
}
