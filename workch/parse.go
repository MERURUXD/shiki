// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

// Package workch builds a reading sequence for one work across several sources.
// It parses chapter names (parse.go), identifies numbering schemes (profile.go), and merges compatible sources (match.go).
// The final reading order and counts come from unify.go.
//
// Use chapter numbers from names only. A server can interpolate a decimal for an unnumbered chapter, and it is indistinguishable from a written number.
// If a match is uncertain, retain separate rows, flag a conflict region, or keep separate sequences rather than joining different chapters.
// Neither publication time nor fetch time affects the reading order.
package workch

import (
	"regexp"

	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kind classifies an entry by its chapter name.
type Kind uint8

const (
	// Unknown includes unnumbered chapters such as "最终话". They cannot be numbering anchors.
	Unknown Kind = iota
	// Regular is a whole chapter, including "第0话".
	Regular
	// Decimal is a fractional chapter such as 10.5. Cross-source merging requires matching normalized subtitles.
	Decimal
	// Part is one segment of a split chapter, such as "10上", "10-1", "10 (1)", or "前篇".
	Part
	// Volume identifies an entry numbered by volume instead of chapter.
	Volume
	// Prologue includes "序章" and "楔子". Prologues never merge across sources.
	Prologue
	// Special includes "番外", "特别篇", and "公告". Specials never merge across sources.
	Special
)

// Num stores a fixed-point number in thousandths: 10.5 is 10500. Comparisons do not use floating point.
type Num int32

const (
	whole    Num = 1000
	maxWhole     = 1_000_000
)

type label struct {
	kind Kind
	num  Num  // Chapter number for Regular, Decimal, or Part; volume number for Volume.
	part int8 // One-based part index.
	// last marks an unnumbered final part such as "下 / 后篇". resolveParts uses the other parts: "上 / 下" gives 2 and "上 / 中 / 下" gives 3.
	last   bool
	volume int16  // Volume number parsed from the name; 0 if none is usable.
	season int16  // Season number from the name ("第二季", "Season 2", "S2", or "第二部"); 0 if none is usable.
	title  string // Subtitle from the remaining text, reduced to letters and digits; may be empty.
}

const (
	numPat    = `([0-9]+(?:\.[0-9]+)?|[零〇一二两三四五六七八九十百千万]+)`
	arabicPat = `([0-9]+(?:\.[0-9]+)?)`
	partWords = `上篇|中篇|下篇|前篇|后篇|後篇|前编|后编|後編|上|中|下`
)

// For patterns passed to compile and find, group 1 is the span to remove, group 2 the number, and optional group 3 the part in "第10-1话".
// The English word boundary (?:^|[^a-z]) is outside group 1. Skip a pattern unless the name contains a character from its hint.
var (
	seasonRes = compile(
		"季", `(第\s*`+numPat+`\s*季)`,
		"部", `(第\s*`+numPat+`\s*部)(?:[^分]|$)`, // "第1部分" is a part, not a season.
		"s", `(?:^|[^a-z])(season\s*\.?\s*`+arabicPat+`)`,
		"s", `(?:^|[^a-z])(s\.?`+arabicPat+`)`,
	)
	volumeRes = compile(
		"卷巻册冊", `(第\s*`+numPat+`\s*[卷巻册冊])`,
		"v", `(?:^|[^a-z])(vol(?:ume)?\s*\.?\s*`+arabicPat+`)`,
	)
	// Try explicit chapter markers first: prefer the earliest match, using pattern order for ties. Fall back to bare numbers only if none match.
	chapterRes = compile(
		"第", `(第\s*`+numPat+`\s*(?:-\s*([0-9]+)\s*)?[话話回章集节節])`,
		"ce", `(?:^|[^a-z])((?:chapter|chap|ch|episode|ep|e)\s*[.:]?\s*`+arabicPat+`(?:-([0-9]+))?)`,
		"#", `(#\s*`+arabicPat+`)`,
		"话話回", `(`+arabicPat+`\s*[话話回])`, // This suffix form takes ASCII digits only; "最后一话" is not chapter 1.
	)
	bareRe = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)(?:-([0-9]+))?`) // In "10-1", 1 is a part index, as in "第10-1话".
	// A bracketed part number can follow the chapter number with optional whitespace.
	partNumRe = regexp.MustCompile(`^\s*([(\[【]\s*([0-9]+)\s*[)\]】])`)
	// Parentheses let "(上)" touch the subtitle. Bare "上" needs a delimiter or end of input, so "上半" does not match.
	// Groups 1 and 2 hold the bracketed span and marker; groups 3 and 4 hold their unbracketed counterparts.
	partWordRe = regexp.MustCompile(`^\s*(?:([(\[【]\s*(` + partWords + `)\s*[)\]】])|((` + partWords + `))(?:$|[\s:\-~·、,.!?]))`)
	partTagRes = compile(
		"p", `^\s*[-:,]?\s*((?:part|pt)\s*\.?\s*([0-9]+))`,
		"分", `^\s*(第\s*`+numPat+`\s*部分)`,
	)
)

type pattern struct {
	hint string
	re   *regexp.Regexp
}

// compile takes alternating hint and regex strings.
func compile(pairs ...string) []pattern {
	ps := make([]pattern, len(pairs)/2)
	for i := range ps {
		ps[i] = pattern{hint: pairs[2*i], re: regexp.MustCompile(pairs[2*i+1])}
	}
	return ps
}

// Search the special and prologue markers directly instead of using a large regex alternation; English markers cannot border ASCII letters.
var keywords = []struct {
	text string
	kind Kind
}{
	{"番外", Special}, {"特别篇", Special}, {"特別篇", Special}, {"特别话", Special}, {"特別話", Special},
	{"特典", Special}, {"附录", Special}, {"附錄", Special}, {"后记", Special}, {"後記", Special},
	{"彩蛋", Special}, {"小剧场", Special}, {"小劇場", Special}, {"公告", Special}, {"通知", Special},
	{"休刊", Special}, {"请假", Special}, {"請假", Special},
	{"extra", Special}, {"bonus", Special}, {"omake", Special}, {"special", Special}, {"side story", Special},
	{"sidestory", Special}, {"afterword", Special}, {"interlude", Special}, {"oneshot", Special},
	{"one-shot", Special}, {"announcement", Special}, {"notice", Special}, {"hiatus", Special},
	{"序章", Prologue}, {"序幕", Prologue}, {"楔子", Prologue}, {"序话", Prologue}, {"序話", Prologue},
	{"prologue", Prologue},
}

// findKeyword returns the leftmost valid special or prologue marker, using table order for ties.
func findKeyword(s string) (kind Kind, a, b int) {
	a = -1
	for _, k := range keywords {
		for off := 0; ; {
			i := strings.Index(s[off:], k.text)
			if i < 0 {
				break
			}
			i += off
			j := i + len(k.text)
			if k.text[0] < utf8.RuneSelf && (i > 0 && isLower(s[i-1]) || j < len(s) && isLower(s[j])) {
				off = i + 1
				continue
			}
			if a < 0 || i < a {
				kind, a, b = k.kind, i, j
			}
			break
		}
	}
	return kind, a, b
}

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }

// parse removes a recognized work-title prefix so digits in that prefix do not become a chapter number.
func parse(title, name string) label {
	s := stripTitle(fold(name), fold(title))
	var l label
	// Blank the season and volume markers before looking for a chapter number.
	if h, ok := find(seasonRes, s); ok {
		l.season = small(h.num)
		s = blank(s, h.a, h.b)
	}

	if h, ok := find(volumeRes, s); ok {
		l.volume = small(h.num)
		s = blank(s, h.a, h.b)
	}

	at, end := -1, -1
	if h, ok := chapterNumber(s); ok {
		at, end, l.num = h.a, h.b, h.n
		if h.extra != "" {
			l.part = small8(h.extra)
		}
	}

	if at >= 0 && l.part == 0 {
		s = l.readPart(s, end)
	}

	// A special or prologue can precede the chapter number or appear without one. After any part suffix is blanked, only a special can follow the number with just whitespace between them ("12 extra", "第10话 番外").
	// "Ch.1 - Prologue" is chapter 1 with the subtitle Prologue.
	kind, ka, kb := findKeyword(s)
	if ka >= 0 && (at < 0 || ka < at || kind == Special && ka >= end && strings.TrimSpace(s[end:ka]) == "") {
		l.kind, l.num, l.part, l.last = kind, 0, 0, false
		l.title = normTitle(blank(s, ka, kb))
		return l
	}

	switch {
	case at >= 0 && l.num%whole != 0:
		l.kind, l.part, l.last = Decimal, 0, false
	case at >= 0 && (l.part > 0 || l.last):
		l.kind = Part
	case at >= 0:
		l.kind = Regular
	case l.volume > 0:
		l.kind, l.num = Volume, Num(l.volume)*whole
	}
	if at >= 0 {
		s = blank(s, at, end)
	}
	l.title = normTitle(s)
	return l
}

type hit struct {
	a, b  int
	num   string
	extra string
}

// find chooses the earliest first-capture position across the patterns and keeps the earlier pattern on ties.
// "Ch.2 - 第1话的后续" is chapter 2; the later chapter marker is part of the subtitle.
func find(ps []pattern, s string) (hit, bool) {
	var best hit
	found := false
	for _, p := range ps {
		if !strings.ContainsAny(s, p.hint) {
			continue
		}
		if m := p.re.FindStringSubmatchIndex(s); m != nil && (!found || m[2] < best.a) {
			best, found = hit{a: m[2], b: m[3], num: s[m[4]:m[5]]}, true
			if len(m) >= 8 && m[6] >= 0 {
				best.extra = s[m[6]:m[7]]
			}
		}
	}
	return best, found
}

type numHit struct {
	a, b  int
	n     Num
	extra string
}

// chapterNumber tries explicit markers first. Only if none match, accept the first bare number when no letter or digit precedes it or there is just one bare-number match.
func chapterNumber(s string) (numHit, bool) {
	if h, ok := find(chapterRes, s); ok {
		n, ok := parseNum(h.num)
		return numHit{h.a, h.b, n, h.extra}, ok
	}
	locs := bareRe.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return numHit{}, false
	}
	m := locs[0]
	lead := !strings.ContainsFunc(s[:m[0]], isWordRune)
	if !lead && len(locs) > 1 {
		return numHit{}, false
	}
	n, ok := parseNum(s[m[2]:m[3]])
	h := numHit{a: m[0], b: m[1], n: n}
	if m[4] >= 0 {
		h.extra = s[m[4]:m[5]]
	}
	return h, ok
}

// readPart reads a split suffix after the chapter number and blanks the matched span.
func (l *label) readPart(s string, end int) string {
	rest := s[end:]
	if m := partNumRe.FindStringSubmatchIndex(rest); m != nil {
		l.part = small8(rest[m[4]:m[5]])
		return blank(s, end+m[2], end+m[3])
	}
	if m := partWordRe.FindStringSubmatchIndex(rest); m != nil {
		if m[2] < 0 {
			m = append(m[:2], m[6:]...) // For an unbracketed marker, move groups 3 and 4 into the slots for groups 1 and 2.
		}
		switch rest[m[4]:m[5]] {
		case "上", "上篇", "前篇", "前编":
			l.part = 1
		case "中", "中篇":
			l.part = 2
		default:
			l.last = true
		}
		return blank(s, end+m[2], end+m[3])
	}
	if h, ok := find(partTagRes, rest); ok {
		if n, ok := parseNum(h.num); ok && n%whole == 0 {
			l.part = int8(min(n/whole, Num(loneLast)-1))
			return blank(s, end+h.a, end+h.b)
		}
	}
	return s
}

// fold maps fullwidth ASCII forms and the ideographic space to ASCII, then applies Unicode lowercase.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '！' && r <= '～':
			r -= 0xFEE0
		case r == '\u3000':
			r = ' '
		}
		return unicode.ToLower(r)
	}, s)
}

// stripTitle skips leading non-word runes while looking for the work-title prefix. It strips a match only if the next rune exists and is neither a letter nor a digit.
func stripTitle(name, title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return name
	}
	lead := len(name) - len(strings.TrimLeftFunc(name, func(r rune) bool { return !isWordRune(r) }))
	rest, ok := strings.CutPrefix(name[lead:], title)
	if !ok || rest == "" {
		return name
	}
	if r, _ := utf8.DecodeRuneInString(rest); isWordRune(r) {
		return name
	}
	return rest
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// normTitle keeps only Unicode letters and digits so punctuation and spacing do not affect subtitle comparisons.
func normTitle(s string) string {
	return strings.Map(func(r rune) rune {
		if isWordRune(r) {
			return r
		}
		return -1
	}, s)
}

// blank replaces s[a:b] with the same number of spaces, preserving all other byte offsets.
func blank(s string, a, b int) string {
	return s[:a] + strings.Repeat(" ", b-a) + s[b:]
}

// parseNum converts an ASCII or Chinese numeral to fixed-point thousandths, truncating additional decimal digits.
func parseNum(s string) (Num, bool) {
	if s == "" {
		return 0, false
	}
	if s[0] < '0' || s[0] > '9' {
		n, ok := cnNumber(s)
		if !ok || n > maxWhole {
			return 0, false
		}
		return Num(n) * whole, true
	}
	w, f, _ := strings.Cut(s, ".")
	n, err := strconv.Atoi(w)
	if err != nil || n > maxWhole {
		return 0, false
	}
	frac := 0
	if f != "" {
		frac, _ = strconv.Atoi((f + "00")[:3])
	}
	return Num(n)*whole + Num(frac), true
}

var (
	cnDigits = map[rune]int{'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	cnUnits  = map[rune]int{'十': 10, '百': 100, '千': 1000, '万': 10000}
)

// cnNumber handles unit forms such as "十", "二十三", and "一百零二", and digit-by-digit forms such as "一〇二".
func cnNumber(s string) (int, bool) {
	if utf8.RuneCountInString(s) > 12 {
		return 0, false
	}
	if !strings.ContainsAny(s, "十百千万") {
		n := 0
		for _, r := range s {
			n = n*10 + cnDigits[r]
		}
		return n, true
	}
	total, section, digit := 0, 0, 0
	for _, r := range s {
		if d, ok := cnDigits[r]; ok {
			digit = d
			continue
		}
		u := cnUnits[r]
		if u == 10000 {
			total = (total + section + digit) * u
			section, digit = 0, 0
			continue
		}
		if digit == 0 && u == 10 {
			digit = 1 // Supply the implied "一" in "十" or "十五".
		}
		section += digit * u
		digit = 0
	}
	return total + section + digit, true
}

// small converts season or volume numbers to whole units and caps them at the int16 maximum; an invalid input returns 0.
func small(s string) int16 {
	n, ok := parseNum(s)
	if !ok {
		return 0
	}
	return int16(min(n/whole, 32767))
}

func small8(s string) int8 {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return int8(min(n, int(loneLast)-1))
}
