package chapternum

import "testing"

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
		{"1", "1.5", 1.5},
		{"86", "86", 86},
		{"86", "86 Chapter 17", 17},

		// Mihon's ChapterRecognitionTest, one name at a time.
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4: Misrepresentation", 4},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol. 1 Ch. 4: Misrepresentation", 4},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.1: Misrepresentation", 4.1},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.a: Misrepresentation", 4.1},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.b: Misrepresentation", 4.2},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.extra: Misrepresentation", 4.99},
		{"Mokushiroku Alice", "Mokushiroku Alice Vol.3", -1},
		{"Mokushiroku Alice", "Vol.3 12", 12},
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
