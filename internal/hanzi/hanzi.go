// Package hanzi maps individual Simplified and Traditional characters for title comparison.
//
// The Apache-2.0 OpenCC table in opencc/ is used character by character, without segmentation.
// A character with multiple candidates uses OpenCC's first choice, which may not produce standard spelling.
// It still produces a consistent title comparison and is sufficient for alternative search terms.
package hanzi

import (
	_ "embed"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed opencc/TSCharacters.txt
var tsCharacters string

var simplified = sync.OnceValue(func() map[rune]rune { return parse(tsCharacters) })

// parse reads OpenCC dictionary lines formatted as 「字<Tab>候选 候选…」. Lines starting with # are comments.
func parse(data string) map[rune]rune {
	table := make(map[rune]rune, 5000)
	for line := range strings.Lines(data) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || line[0] == '#' {
			continue
		}
		key, values, ok := strings.Cut(line, "\t")
		first, _, _ := strings.Cut(values, " ")
		from, n := utf8.DecodeRuneInString(key)
		to, m := utf8.DecodeRuneInString(first)
		if !ok || n != len(key) || m != len(first) || from == utf8.RuneError || to == utf8.RuneError || from == to {
			continue
		}
		table[from] = to
	}
	return table
}

func convert(s string, table map[rune]rune) string {
	return strings.Map(func(r rune) rune {
		if to, ok := table[r]; ok {
			return to
		}
		return r
	}, s)
}

// Simplified converts Traditional characters one at a time, leaving other characters unchanged.
func Simplified(s string) string {
	return convert(s, simplified())
}
