// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// TestShortcutsKeepMatches compares find, readPart and findKeyword with running every regex and looking for every keyword.
func TestShortcutsKeepMatches(t *testing.T) {
	tokens := strings.Split("第|季|部|分|部分|卷|巻|册|冊|末|话|話|回|章|集|节|節|1|2|10|3.5|10-1|0|一|二十|百|s|s2|season |v|vol.|volume |"+
		"ch|ch.|chapter |ep|e|#|p|pt|part |(|)|[|]|【|】|上|中|下|前|后|後|前篇|后篇|下篇|番外|特别篇|extra|special|side story|one-shot|"+
		"序章|prologue|notice| |  |\t|\n|\u00a0|-|:|,|.|~|标题|灯塔之歌|a|x|\xff|第1话|第2卷", "|")
	r := rand.New(rand.NewPCG(1, 1))
	found := map[string]int{}
	for range 40_000 {
		var b strings.Builder
		for range 1 + r.IntN(8) {
			b.WriteString(tokens[r.IntN(len(tokens))])
		}
		s := b.String()

		for name, ps := range map[string][]pattern{"season": seasonRes, "volume": volumeRes, "chapter": chapterRes, "part": partTagRes} {
			var want []int
			for _, p := range ps {
				if m := p.re.FindStringSubmatchIndex(s); m != nil && (want == nil || m[2] < want[2]) {
					want = m
				}
			}
			h, ok := find(ps, s)
			if ok != (want != nil) || ok && !slices.Equal([]int{h.a, h.b}, want[2:4]) {
				t.Fatalf("%s in %q: %+v, %v, want %v", name, s, h, ok, want)
			}
			if ok {
				found[name]++
			}
		}

		want := slices.MinFunc(append(findEach(s), []int{len(s) + 1, 0}), func(a, b []int) int { return a[0] - b[0] })
		if _, a, b := findKeyword(s); a >= 0 && (a != want[0] || b != want[1]) || a < 0 && want[0] <= len(s) {
			t.Fatalf("keyword in %q: %d to %d, want %v", s, a, b, want)
		} else if a >= 0 {
			found["keyword"]++
		}

		var l label
		_, at := l.readPart(s, 0)
		m := partNumRe.FindStringSubmatchIndex(s)
		if m == nil {
			if m = partWordRe.FindStringSubmatchIndex(s); m != nil && m[2] < 0 {
				m = m[4:]
			}
		}
		if m != nil {
			found["bracket or word"]++
			if at != (span{m[2], m[3]}) {
				t.Fatalf("part in %q: %v, want %v", s, at, m[2:4])
			}
		}
	}
	for _, name := range []string{"season", "volume", "chapter", "part", "keyword", "bracket or word"} {
		if found[name] < 50 {
			t.Errorf("only %d names had a %s", found[name], name)
		}
	}
}

// findEach returns the first valid place of each keyword in s.
func findEach(s string) (at [][]int) {
	for _, k := range keywords {
		for i := range len(s) {
			j := i + len(k.text)
			if strings.HasPrefix(s[i:], k.text) && (k.text[0] >= 0x80 || (i == 0 || !isLower(s[i-1])) && (j == len(s) || !isLower(s[j]))) {
				at = append(at, []int{i, j})
				break
			}
		}
	}
	return at
}
