package chapternum

import (
	"math"
	"strings"
	"testing"
)

// FuzzParseList reads names separated by newlines, newest first. Each byte
// of given numbers the name at its index as the source would: 0xff for
// none, otherwise the byte's value.
func FuzzParseList(f *testing.F) {
	f.Add("Mokushiroku Alice", "Mokushiroku Alice Vol.1 Ch.4.b: Misrepresentation", "")
	f.Add("", "第3卷 第12话\n番外\n第3卷 第10话\n序章", "")
	f.Add("", "Group 2 Chapter 387\nGroup 2 Chapter 386\nGroup 2 Chapter 385", "")
	f.Add("86", "Chapter 12 Part 3\nAfterword\nChapter 10.999\nChapter 11", "\xff\xff\x0a\xff")
	f.Add("", "Ch. "+strings.Repeat("9", 400)+"\nCh. 1e999\nVol."+strings.Repeat("9", 400)+" 2", "")
	f.Fuzz(func(t *testing.T, title, list, given string) {
		names := strings.Split(list, "\n")
		var nums []float64
		if given != "" {
			nums = make([]float64, len(names))
			for i := range nums {
				nums[i] = -1
				if i < len(given) && given[i] != 0xff {
					nums[i] = float64(given[i])
				}
			}
		}
		out := ParseList(title, names, nums)
		if len(out) != len(names) {
			t.Fatalf("%d numbers for %d names", len(out), len(names))
		}
		for i, n := range out {
			if math.IsNaN(n) || math.IsInf(n, 0) || (n < 0 && n != -1) {
				t.Fatalf("name %q numbered %v", names[i], n)
			}
			if nums != nil && nums[i] >= 0 && n != nums[i] {
				t.Fatalf("name %q numbered %v, the source gave %v", names[i], n, nums[i])
			}
		}
		if len(names) == 1 && nums == nil {
			if one := Parse(title, names[0]); one != out[0] {
				t.Fatalf("Parse gives %v, ParseList %v", one, out[0])
			}
		}
	})
}
