// Package chapternum recognises chapter numbers from chapter names the way
// Mihon's ChapterRecognition does, so chapters from sources that give no
// number get the same numbers Mihon stored in users' backups.
package chapternum

import (
	"regexp"
	"strconv"
	"strings"
)

const number = `([0-9]+)(\.[0-9]+)?(\.?[a-z]+)?`

var (
	basic = regexp.MustCompile(`ch\. *` + number)
	plain = regexp.MustCompile(number)
	// Volume and season markers would otherwise be read as the number.
	unwanted = regexp.MustCompile(`\b(?:v|ver|vol|version|volume|season|s)[^a-z]?[0-9]+`)
	// "1 extra" should parse like "1extra".
	unwantedSpace = regexp.MustCompile(`\s+(extra|special|omake)`)
)

// Parse returns the chapter number in name, or -1. The manga title is
// removed first so digits in it are not mistaken for the number.
func Parse(mangaTitle, name string) float64 {
	n := strings.ToLower(name)
	if t := strings.ToLower(strings.TrimSpace(mangaTitle)); t != "" {
		n = strings.ReplaceAll(n, t, "")
	}
	n = strings.TrimSpace(n)
	n = strings.NewReplacer(",", ".", "-", ".").Replace(n)
	n = unwantedSpace.ReplaceAllString(n, "$1")
	n = unwanted.ReplaceAllString(n, "")
	if m := basic.FindStringSubmatch(n); m != nil {
		return fromMatch(m)
	}
	if m := plain.FindStringSubmatch(n); m != nil {
		return fromMatch(m)
	}
	return -1
}

func fromMatch(m []string) float64 {
	initial, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return initial + subChapter(m[2], m[3])
}

func subChapter(decimal, alpha string) float64 {
	if decimal != "" {
		d, _ := strconv.ParseFloat(decimal, 64)
		return d
	}
	switch {
	case alpha == "":
		return 0
	case strings.Contains(alpha, "extra"):
		return .99
	case strings.Contains(alpha, "omake"):
		return .98
	case strings.Contains(alpha, "special"):
		return .97
	}
	if a := strings.TrimLeft(alpha, "."); len(a) == 1 {
		if v := a[0] - 'a' + 1; v < 10 {
			return float64(v) / 10
		}
	}
	return 0
}
