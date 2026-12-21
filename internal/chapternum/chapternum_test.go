package chapternum

import (
	"fmt"
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		title, name string
		want        float64
	}{
		// Chinese names.
		{"", "第12话", 12},
		{"", "第12.5话", 12.5},
		{"", "连载版第45话", 45},
		{"", "第3卷 第12话", 12},
		{"", "第2季 第7话", 7},
		{"", "第3卷", -1},
		{"", "番外", -1},
		{"", "", -1},
		{"Tower of 99", "Tower of 99 Chapter 4", 4},
		{"1", "第12话", 12},
		{"1", "12", 12},
		{"1", "12话", 12},
		{"1", "1.5", 1.5},
		{"86", "86", 86},
		{"86", "86 Chapter 17", 17},
		{"虚构之月", "第2巻 第15話", 15},
		{"虚构之月", "第2巻", -1},
		{"虚构之月", "2026特别篇 第12话", 12},
		{"虚构之月", "2026 Special Chapter 12", 12},
		{"三体2", "三体2第5话", 5},
		{"86不存在的战区", "86不存在的战区第12话", 12},
		{"三体", "三体世界第5话", 5},
		{"", "Group 2 Chapter 386", 386},
		{"", "2026 #12", 12},

		// Mihon's ChapterRecognitionTest, one name at a time.
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4: Misrepresentation", 4},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol. 1 Ch. 4: Misrepresentation", 4},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.1: Misrepresentation", 4.1},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.a: Misrepresentation", 4.1},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.b: Misrepresentation", 4.2},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.extra: Misrepresentation", 4.99},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.3", -1},
		{"Mokushiroku Alice", "Vol.3 12", 12},
		{"", "Chapter 12.0 Part 3", 12}, // a written decimal keeps its letter out
		{"", "Chapter 1.5 Part II", 1.5},
		{"Bleach", "Bleach 567 Down With Snowwhite", 567},
		{"Bleach", "Bleach 567.4 Down With Snowwhite", 567.4},
		{"Bleach", "Bleach 567.b Down With Snowwhite", 567.2},
		{"Bleach", "Bleach 567.extra Down With Snowwhite", 567.99},
		{"Solanin", "Solanin 028 Vol. 2", 28},
		{"Solanin", "Solanin 028.1 Vol. 2", 28.1},
		{"Solanin", "Solanin 028.extra Vol. 2", 28.99},
		{"Onepunch-Man", "Onepunch-Man Punch Ver002 028", 28},
		{"Onepunch-Man", "Onepunch-Man Punch Ver002 028.a", 28.1},
		{"Onepunch-Man", "Onepunch-Man Punch Ver002 086 : Creeping Darkness [3]", 86},
		{"random", "Vol.1 Ch.5v.2: Alones", 5},
		{"Ayame 14", "Ayame 14 1 - The summer of 14", 1},
		{"Ayame 14", "Vol.1 Ch.1: March 25 (First Day Cohabiting)", 1},
		{"random", "Vol.001 Ch.003: Kaguya Doesn't Know Much", 3},
		{"Ansatsu Kyoushitsu", "Ansatsu Kyoushitsu 011v002: Assembly Time", 11},
		{"Tokyo ESP", "Tokyo ESP 027: Part 002: Chapter 001", 27.2},
		{"One-punch Man", "Mag Version 195.5", 195.5},
		{"random", "Foo", -1},
		{"random", "Fairy Tail 404: 00:00", 404},
		{"random", "Asu No Yoichi 19a", 19.1},
		{"Fairy Tail", "Fairy Tail 404.extravol002", 404.99},
		{"Fairy Tail", "Fairy Tail 404 omakevol002", 404.98},
		{"Fairy Tail", "Fairy Tail 404 specialvol002", 404.97},
		{"One Piece", "One Piece 300,a", 300.1},
		{"One Piece", "One Piece Ch,123,extra", 123.99},
		{"One Piece", "One Piece the sunny, goes swimming 024,005", 24.005},
		{"Solo Leveling", "ch 122-a", 122.1},
		{"Solo Leveling", "Solo Leveling Ch.123-extra", 123.99},
		{"Solo Leveling", "Solo Leveling, 024-005", 24.005},
		{"Solo Leveling", "Ch.191-200 Read Online", 191.2},
		{"D.I.C.E", "D.I.C.E[Season 001] Ep. 007", 7},
		{"The Gamer", "S3 - Chapter 20", 20},
		{"One Outs", "One Outs 001", 1},
		{"The Sister of the Woods with a Thousand Young", "The 2nd Night", 2},
		{"", "Chapter 1.5 Part II", 1.5},
		{"", "Chapter 12 Part 3", 12.3},
		{"", "Vol.2 Chapter 7 - Part IV", 7.4},
		{"", "Vol. 2 Chapter 15", 15},
		{"", "Part 3", 3},
		{"", "Vol-3 Chapter 2", 2},
		{"", "Mob's 100", 100},
		{"", "S 2 Chapter 10", 10},
		{"", "S. 2 Chapter 10", 10},
		{"", "v 2 Chapter 10", 10},
		{"", "Part IV", 4},
		{"", "Part III", 3},
		{"", "Part IX", 9},
		{"", "S3 - 20", 20},
		{"", "Vol.1 - 5", 5},
		{"", "Season 2 - 12", 12},
		{"", "v2 - 10", 10},
		{"", "Punch Ver2 028", 28},
	} {
		if got := Parse(tc.title, tc.name); got != tc.want {
			t.Errorf("Parse(%q, %q) = %v, want %v", tc.title, tc.name, got, tc.want)
		}
	}
}

// TestParseList follows Mihon's list cases in ChapterRecognitionTest;
// each list is named from the most to the least recent.
func TestParseList(t *testing.T) {
	type ch struct {
		name string
		want float64
	}
	for _, tc := range []struct {
		title string
		list  []ch
	}{
		// Numbers every similar name shares are ignored.
		{"", []ch{{"Group 2 Chapter 387", 387}, {"Group 2 Chapter 386", 386}, {"Group 2 Chapter 385", 385}}},
		{"", []ch{{"Group 2 - 387", 387}, {"Group 2 - 386", 386}, {"Group 2 - 385", 385}}},
		{"", []ch{{"Group 2 - 386", 2}, {"Group 2 - 385", 2}}}, // too few to tell: read one by one
		// Shared numbers after a chapter prefix are kept.
		{"", []ch{{"Chapter 5 Part 3", 5.3}, {"Chapter 5 Part 2", 5.2}, {"Chapter 5 Part 1", 5.1}}},
		{"", []ch{{"第5话 (3)", 5}, {"第5话 (2)", 5}, {"第5话 (1)", 5}}},
		{"", []ch{{"汉化组2 第12话", 12}, {"汉化组2 第11话", 11}, {"汉化组2 第10话", 10}}},
		// Chapters without a number fill the missing whole numbers.
		{"", []ch{{"Chapter 4", 4}, {"The Return", 3}, {"Chapter 2", 2}}},
		{"", []ch{{"Chapter 5", 5}, {"Rain", 4}, {"Snow", 3}, {"Chapter 2", 2}}},
		// Or go between the chapters around them.
		{"", []ch{{"Chapter 11", 11}, {"Bonus: Beach Episode", 10.5}, {"Chapter 10", 10}}},
		{"", []ch{{"Chapter 13", 13}, {"Intermission", 10.5}, {"Chapter 10", 10}}},
		{"", []ch{{"Chapter 11", 11}, {"Rain", 10.6}, {"Snow", 10.5}, {"Chapter 10", 10}}},
		{"", []ch{{"Chapter 4", 4}, {"Side Story", 2.5}, {"Chapter 2", 2}}},
		{"", []ch{{"Chapter 3", 3}, {"Extra", 2.6}, {"Chapter 2.5", 2.5}}},
		{"", []ch{{"Chapter 3", 3}, {"Extra", 2.95}, {"Chapter 2.9", 2.9}}},
		{"", []ch{{"第4话", 4}, {"番外 海边", 3.5}, {"第3话", 3}}},
		// At the ends.
		{"", []ch{{"Afterword", 100.5}, {"Chapter 100", 100}}},
		{"", []ch{{"后记", 100.5}, {"第100话", 100}}},
		{"", []ch{{"Hiatus Announcement", -1}, {"Chapter 100", 100}}},
		{"", []ch{{"Chapter 1", 1}, {"Prologue", 0}}},
		{"", []ch{{"第1话", 1}, {"序章", 0}}},
		{"", []ch{{"Chapter 1", 1}, {"Character Profiles", -1}}},
		{"", []ch{{"Vol.1 Ch.1", 1}, {"Prologue", 0}}},
		// Only within a volume.
		{"", []ch{{"Vol.1 Ch.3", 3}, {"Rain", 2}, {"Vol.1 Ch.1", 1}}},
		{"", []ch{{"Vol.2 Ch.3", 3}, {"Rain", -1}, {"Vol.1 Ch.1", 1}}},
		{"", []ch{{"Vol.2 Ch.3", 3}, {"Vol.2 Rain", -1}, {"Ch.1", 1}}},
		{"", []ch{{"Vol.2 Ch.3", 3}, {"Vol.1 Rain", -1}, {"Vol.2 Ch.1", 1}}},
		{"", []ch{{"Extra", 10.5}, {"Vol.2 Ch.10", 10}}},
		{"", []ch{{"Vol.2 Extra", 10.5}, {"Vol.2 Ch.10", 10}}},
		{"", []ch{{"Vol.3 Extra", -1}, {"Vol.2 Ch.10", 10}}},
		{"", []ch{{"第2卷 番外", -1}, {"第1卷 第10话", 10}}},
		{"", []ch{{"第2巻 番外", -1}, {"第1巻 第10話", 10}}},
		{"", []ch{{"第2巻 番外", 10.5}, {"第2巻 第10話", 10}}},
		// Every marker counts, not only the first.
		{"", []ch{{"Season 1 Vol.2 Chapter 3", 3}, {"Rain", -1}, {"Season 1 Vol.1 Chapter 1", 1}}},
		{"", []ch{{"Season 001 Ch.3", 3}, {"Rain", 2}, {"Season 1 Ch.1", 1}}},
		{"", []ch{{"Season 2 Vol.1 Chapter 3", 3}, {"Rain", -1}, {"Vol.2 Season 1 Chapter 1", 1}}},
		{"", []ch{{"Vol.1 Season 2 Chapter 3", 3}, {"Rain", 2}, {"Season 2 Vol.1 Chapter 1", 1}}},
		{"", []ch{{"第2季 第3话", 3}, {"Rain", -1}, {"第2卷 第1话", 1}}},
		// A spaced short tag is no volume, as in Mihon: the s of "Mob's 100"
		// would be one too. So these seasons do not keep Rain unnumbered.
		{"", []ch{{"S 2 Chapter 3", 3}, {"Rain", 2}, {"S 1 Chapter 1", 1}}},
		{"", []ch{{"Mob's 100", 100}, {"Mob's 99", 99}, {"Mob's 98", 98}}},
		// Out of order chapters tell nothing.
		{"", []ch{{"Chapter 2", 2}, {"Rain", -1}, {"Chapter 5", 5}}},
		// Sub-chapter letters count in the bounds: 10i is 10.9.
		{"", []ch{{"Chapter 11", 11}, {"Extra", 10.95}, {"Chapter 10i", 10.9}}},
		{"", []ch{{"Extra", 10.7}, {"Chapter 10 Part VI", 10.6}}},
		{"", []ch{{"Chapter 10b", 10.2}, {"Extra", 10.15}, {"Chapter 10a", 10.1}}},
		// A shared volume goes as a whole, not as its number alone.
		{"", []ch{{"Vol.2 12", 12}, {"Vol.2 11", 11}, {"Vol.2 10", 10}}},
		// Chapter prefixes with the separators the parser reads.
		{"", []ch{{"Chapter: 12 Part 3", 12.3}, {"Chapter: 12 Part 2", 12.2}, {"Chapter: 12 Part 1", 12.1}}},
		{"", []ch{{"Ch,12,3", 12.3}, {"Ch,12,2", 12.2}, {"Ch,12,1", 12.1}}},
		// A shared part or decimal is part of the number when the names
		// read apart already.
		{"", []ch{{"Chapter 14 Part 1", 14.1}, {"Chapter 13 Part 1", 13.1}, {"Chapter 12 Part 1", 12.1}}},
		{"", []ch{{"Chapter 14-1", 14.1}, {"Chapter 13-1", 13.1}, {"Chapter 12-1", 12.1}}},
		{"", []ch{{"Chapter 14,1", 14.1}, {"Chapter 13,1", 13.1}, {"Chapter 12,1", 12.1}}},
		// A chapter from two releases is one name, not two.
		{"", []ch{{"Chapter 14 Part 1", 14.1}, {"Chapter 14 Part 1", 14.1}, {"Chapter 13 Part 1", 13.1}, {"Chapter 12 Part 1", 12.1}}},
		{"", []ch{{"Group 2 - 386", 2}, {"Group 2 - 386", 2}, {"Group 2 - 385", 2}}},
		{"", []ch{{"Chapter 4", 4}, {"Rain", 3}, {"Rain", 3}, {"Chapter 2", 2}}},
		{"", []ch{{"Chapter 11", 11}, {"Rain", 10.6}, {"Snow", 10.5}, {"Snow", 10.5}, {"Chapter 10", 10}}},
		{"", []ch{{"Afterword", 100.5}, {"Afterword", 100.5}, {"Chapter 100", 100}}},
		// A literal # is text, not a number's place.
		{"", []ch{{"1#2", 1}, {"##3", 3}, {"##4", 4}}},
	} {
		names := make([]string, len(tc.list))
		for i, c := range tc.list {
			names[i] = c.name
		}
		got := ParseList(tc.title, names, nil)
		for i, c := range tc.list {
			if got[i] != c.want {
				t.Errorf("%q: %q = %v, want %v (all %v)", names, c.name, got[i], c.want, got)
			}
		}
	}
}

func TestParseListKeepsGivenNumbers(t *testing.T) {
	got := ParseList("", []string{"Vol.1 Chapter 3", "Chapter 2"}, []float64{7, -1})
	if got[0] != 7 || got[1] != 2 {
		t.Fatalf("got %v", got)
	}
	// A given number takes part in filling the chapters around it.
	got = ParseList("", []string{"新年特别", "Rain", "第3话"}, []float64{5, -1, -1})
	if got[1] != 4 {
		t.Fatalf("got %v", got)
	}
}

// TestParseListFillsStrictlyBetween: close neighbours do not round the
// filled chapters onto them or onto each other.
func TestParseListFillsStrictlyBetween(t *testing.T) {
	got := ParseList("", []string{"Chapter 11", "Extra", "Bonus", "Chapter 10.999"}, nil)
	if !(got[0] > got[1] && got[1] > got[2] && got[2] > got[3]) || got[0] != 11 || got[3] != 10.999 {
		t.Fatalf("got %v", got)
	}
}

// TestParseListKeepsNamesThatReadApart: the whole list only fills in what
// single names leave open. Names that each read as a different number
// read the same in a list, whatever they share.
func TestParseListKeepsNamesThatReadApart(t *testing.T) {
	prefixes := []string{"", "Chapter ", "Ch.", "Ch. ", "ch", "Vol.2 Ch.", "第", "Episode ", "#", "Vol.1 ", "Group 2 Chapter ", "第3卷 第"}
	forms := []string{"%d", "%d.0", "%d.5", "%da", "%d.extra", "%d-1", "%d,5", "0%d"}
	suffixes := []string{"", "话", " Part 3", " Part II", ": Title 5", " v2", " (2)", " - Part 1"}
	for _, p := range prefixes {
		for _, f := range forms {
			for _, s := range suffixes {
				var names []string
				for _, n := range []int{14, 13, 12} {
					names = append(names, p+fmt.Sprintf(f, n)+s)
				}
				var single []float64
				seen := map[float64]bool{}
				for _, n := range names {
					v := Parse("Title", n)
					single = append(single, v)
					seen[v] = true
				}
				if len(seen) != len(names) || seen[-1] {
					continue // not read apart: the list may change them
				}
				if got := ParseList("Title", names, nil); !slices.Equal(got, single) {
					t.Errorf("%q: list %v, one by one %v", names, got, single)
				}
			}
		}
	}
}
