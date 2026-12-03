// Package chapternum recognises a chapter number in a chapter name the way
// Mihon's ChapterRecognition reads a single name, so chapters from sources
// that give no number get the numbers Mihon users know. It also drops
// Chinese volume and season markers (第3卷, 第2季), which Mihon reads as the
// chapter number.
package chapternum

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const number = `([0-9]+)(\.[0-9]+)?(\.?[a-z]+)?`

var (
	basic  = regexp.MustCompile(`ch\. *` + number)
	plain  = regexp.MustCompile(number)
	volume = regexp.MustCompile(`\b(?:(?:vol(?:ume)?|season)[^a-z0-9]? *|[vs]\.?)[0-9]+(?:\.[0-9]+)?\b` +
		`|第? *[0-9]+(?:\.[0-9]+)? *[卷季]`)
	part = regexp.MustCompile(`\bpart\.? *([0-9]+|i{1,3}|iv|vi{0,3}|ix|x)\b`)
	// Mihon's tags to drop from a name with several numbers. volume has
	// taken their plain forms already; this also catches "S 2" and "v 3",
	// which volume leaves alone since "Mob's 100" has only one number.
	// Unlike Mihon it also takes "S. 2", which Mihon reads as chapter 2.
	unwanted = regexp.MustCompile(`\b(?:v|ver|vol|version|volume|season|s)(?:[^a-z0-9] *)?[0-9]+`)
	// "1 extra" should parse like "1extra".
	unwantedSpace = regexp.MustCompile(`\s+(extra|special|omake)`)
	romans        = []string{"i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x"}
)

// Parse returns the chapter number in name, or -1. The manga title is
// removed when it is a separate prefix, so digits in a title are not
// mistaken for the chapter number.
func Parse(mangaTitle, name string) float64 {
	n := strings.ToLower(strings.TrimSpace(name))
	if t := strings.ToLower(strings.TrimSpace(mangaTitle)); t != "" {
		if rest, ok := strings.CutPrefix(n, t); ok && rest != "" {
			first, width := utf8.DecodeRuneInString(rest)
			next, _ := utf8.DecodeRuneInString(rest[width:])
			joinsNumbers := strings.ContainsRune(".,-", first) && unicode.IsDigit(next) && t[len(t)-1] >= '0' && t[len(t)-1] <= '9'
			if !joinsNumbers && (unicode.IsSpace(first) || unicode.IsPunct(first)) {
				n = rest
			}
		}
	}
	n = volume.ReplaceAllString(n, " ")
	if loc := part.FindStringSubmatchIndex(n); loc != nil {
		// "Chapter 12 Part 3" is 12c; a name with nothing but the part is
		// numbered by it.
		p := partNumber(n[loc[2]:loc[3]])
		if m := parseNumber(n[:loc[0]] + n[loc[1]:]); m != nil {
			if m.letter == 0 && p >= 1 && p <= 26 {
				m.letter = byte('a' + p - 1)
			}
			return m.value()
		}
		return float64(p)
	}
	if m := parseNumber(n); m != nil {
		return m.value()
	}
	return -1
}

func partNumber(s string) int {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	return slices.Index(romans, s) + 1
}

// recognized is a chapter number as Mihon recognises it: digits, an
// optional decimal part, and a letter, or a suffix value for extras.
type recognized struct {
	whole, decimal string
	suffix         string // ".99" for an extra, ".98" an omake, ".97" a special
	letter         byte
}

func parseNumber(n string) *recognized {
	n = strings.TrimSpace(n)
	n = strings.NewReplacer(",", ".", "-", ".").Replace(n)
	n = unwantedSpace.ReplaceAllString(n, "$1")
	matches := plain.FindAllStringSubmatch(n, 2)
	switch {
	case len(matches) == 0:
		return nil
	case len(matches) > 1:
		n = unwanted.ReplaceAllString(n, "")
		if m := basic.FindStringSubmatch(n); m != nil {
			return toRecognized(m[1:])
		}
		if m := plain.FindStringSubmatch(n); m != nil {
			return toRecognized(m[1:])
		}
		return nil
	}
	return toRecognized(matches[0][1:])
}

func toRecognized(m []string) *recognized {
	r := &recognized{whole: m[0], decimal: m[1]}
	alpha := m[2]
	switch {
	case r.decimal != "" || alpha == "":
	case strings.Contains(alpha, "extra"):
		r.suffix = ".99"
	case strings.Contains(alpha, "omake"):
		r.suffix = ".98"
	case strings.Contains(alpha, "special"):
		r.suffix = ".97"
	default:
		if a := strings.TrimPrefix(alpha, "."); len(a) == 1 && a[0] >= 'a' && a[0] <= 'i' {
			r.letter = a[0]
		}
	}
	return r
}

// value is the number as a float. A letter counts in tenths, "19a" being
// 19.1, but only on a whole number and only up to "i".
func (r *recognized) value() float64 {
	s := r.whole + r.decimal + r.suffix
	if r.decimal == "" && r.suffix == "" && r.letter >= 'a' && r.letter <= 'i' {
		s += "." + string('1'+r.letter-'a')
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return -1
	}
	return v
}
