package chapternum

import "testing"

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		title, name string
		want        float64
	}{
		{"", "第12话", 12},
		{"", "第12.5话", 12.5},
		{"", "第3卷", 3},
		{"", "连载版第45话", 45},
		{"", "番外", -1},
		{"", "Ch. 10", 10},
		{"", "Vol.2 Ch.15", 15},
		{"", "Vol.2 Chapter 15", 15},
		{"", "Chapter 7a", 7.1},
		{"", "Chapter 7 extra", 7.99},
		{"", "Chapter 7.omake", 7.98},
		{"", "Chapter 7 special", 7.97},
		{"", "Season 2 Episode 3", 3},
		{"", "Chapter 10-5", 10.5},
		{"Tower of 99", "Tower of 99 Chapter 4", 4},
		{"", "", -1},
	} {
		if got := Parse(tc.title, tc.name); got != tc.want {
			t.Errorf("Parse(%q, %q) = %v, want %v", tc.title, tc.name, got, tc.want)
		}
	}
}
