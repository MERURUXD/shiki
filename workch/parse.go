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
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/hanzi"
)

// Kind classifies an entry by its chapter name.
type Kind uint8

const (
	// Unknown includes unnumbered chapters such as "最终话". They cannot be numbering anchors.
	Unknown Kind = iota
	// Regular is a whole chapter, including "第0话".
	Regular
	// Decimal is a fractional chapter such as 10.5. Cross-source merging requires the same normalized name apart from the number.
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
// The English word boundary (?:^|[^a-z]) is outside group 1. See pattern for the marks that let find skip a regex.
var (
	seasonRes = compile(
		markOrdinal|markSeason, markOrdinal, `(第\s*`+numPat+`\s*季)`,
		markOrdinal|markBu, markOrdinal, `(第\s*`+numPat+`\s*部)(?:[^分]|$)`, // "第1部分" is a part, not a season.
		markS|markDigit, markS, `(?:^|[^a-z])(season\s*\.?\s*`+arabicPat+`)`,
		markS|markDigit, markS, `(?:^|[^a-z])(s\.?`+arabicPat+`)`,
	)
	volumeRes = compile(
		markOrdinal|markVolume, markOrdinal, `(第\s*`+numPat+`\s*[卷巻册冊])`,
		markVolume|markDigit, markDigit, `(?:^|[^0-9.\-~])(([0-9]+)[卷巻册冊])(?:[^末]|$)`, // "01卷附录" names a volume; "12卷末附录" is chapter 12, and "1-3卷" is a range.
		markV|markDigit, markV, `(?:^|[^a-z])(vol(?:ume)?\s*\.?\s*`+arabicPat+`)`,
	)
	// Try explicit chapter markers first: prefer the earliest match, using pattern order for ties. Fall back to bare numbers only if none match.
	chapterRes = compile(
		markOrdinal, markOrdinal, `(第\s*`+numPat+`\s*(?:-\s*([0-9]+)\s*)?[话話回章集节節])`,
		markCE|markDigit, markCE, `(?:^|[^a-z])((?:chapter|chap|ch|episode|ep|e)\s*[.:]?\s*`+arabicPat+`(?:-([0-9]+))?)`,
		markHash|markDigit, markHash, `(#\s*`+arabicPat+`)`,
		markChapter|markDigit, markDigit, `(`+arabicPat+`\s*[话話回])`, // This suffix form takes ASCII digits only; "最后一话" is not chapter 1.
	)
	bareRe = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)(?:-([0-9]+))?`) // In "10-1", 1 is a part index, as in "第10-1话".
	// quantityRe matches what follows a number that counts something else, as in "100万部突破" or "5周年纪念".
	quantityRe = regexp.MustCompile(`^(?:\s*[万萬亿億]\s*[部册冊本]|[周週]年)`)
	// A bracketed part number can follow the chapter number with optional whitespace.
	partNumRe = regexp.MustCompile(`^\s*([(\[【]\s*([0-9]+)\s*[)\]】])`)
	// Parentheses let "(上)" touch the subtitle. Bare "上" needs a delimiter or end of input, so "上半" does not match.
	// Groups 1 and 2 hold the bracketed span and marker; groups 3 and 4 hold their unbracketed counterparts.
	partWordRe = regexp.MustCompile(`^\s*(?:([(\[【]\s*(` + partWords + `)\s*[)\]】])|((` + partWords + `))(?:$|[\s:\-~·、,.!?]))`)
	partTagRes = compile(
		markP|markDigit, markP, `^\s*[-:,]?\s*((?:part|pt)\s*\.?\s*([0-9]+))`,
		markOrdinal|markFen, markOrdinal, `^\s*(第\s*`+numPat+`\s*部分)`,
	)
)

// marks is a set of characters that chapter markers are made of. Checking it takes one pass over a name, while each regex takes
// several times that, and most names contain none of the markers that most patterns look for.
type marks uint16

const (
	markDigit   marks = 1 << iota // ASCII digits.
	markS                         // s, for "season" and "s2".
	markV                         // v, for "vol".
	markCE                        // c or e, for "ch" and "ep".
	markP                         // p, for "part".
	markHash                      // #
	markOrdinal                   // 第
	markSeason                    // 季
	markBu                        // 部
	markVolume                    // 卷巻册冊
	markChapter                   // 话話回
	markFen                       // 分
)

func marksOf(s string) marks {
	var m marks
	for _, r := range s {
		switch r {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			m |= markDigit
		case 's':
			m |= markS
		case 'v':
			m |= markV
		case 'c', 'e':
			m |= markCE
		case 'p':
			m |= markP
		case '#':
			m |= markHash
		case '第':
			m |= markOrdinal
		case '季':
			m |= markSeason
		case '部':
			m |= markBu
		case '卷', '巻', '册', '冊':
			m |= markVolume
		case '话', '話', '回':
			m |= markChapter
		case '分':
			m |= markFen
		}
	}
	return m
}

// pattern is a regex that matches only names with all marks in needs, and whose group 1 always begins with a mark in start.
type pattern struct {
	needs, start marks
	re           *regexp.Regexp
}

// compile takes alternating needs, start and regex values.
func compile(args ...any) []pattern {
	ps := make([]pattern, len(args)/3)
	for i := range ps {
		ps[i] = pattern{needs: args[3*i].(marks), start: args[3*i+1].(marks), re: regexp.MustCompile(args[3*i+2].(string))}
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

// keywordsAt lists the indexes of the keywords that begin with each byte.
var keywordsAt = func() (at [256][]int) {
	for i, k := range keywords {
		at[k.text[0]] = append(at[k.text[0]], i)
	}
	return at
}()

// findKeyword returns the leftmost valid special or prologue marker, using table order for ties.
func findKeyword(s string) (kind Kind, a, b int) {
	for i := range len(s) {
		for _, at := range keywordsAt[s[i]] {
			k := &keywords[at]
			if !strings.HasPrefix(s[i:], k.text) {
				continue
			}
			j := i + len(k.text)
			if k.text[0] < utf8.RuneSelf && (i > 0 && isLower(s[i-1]) || j < len(s) && isLower(s[j])) {
				continue
			}
			return k.kind, i, j
		}
	}
	return Unknown, -1, 0
}

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }

// parse removes a recognized work-title prefix so digits in that prefix do not become a chapter number.
func parse(title, name string) label {
	l, _ := scan(fold(name), fold(title))
	return l
}

// span is a half-open byte range in folded text.
type span struct{ a, b int }

// cuts records the marker spans shown separately from the display title.
// from is the starting byte offset after stripping any work-title prefix.
type cuts struct {
	from int
	n    int
	at   [3]span
}

func (c *cuts) add(a, b int) {
	c.at[c.n] = span{c.from + a, c.from + b}
	c.n++
}

// scan returns the parsed label and the display cuts for a folded chapter name and title.
func scan(name, title string) (label, cuts) {
	s := stripTitle(name, title)
	used := cuts{from: len(name) - len(s)}
	var l label
	// Blank the season and volume markers before looking for a chapter number.
	if h, ok := find(seasonRes, s); ok {
		l.season = small(h.num)
		s = blank(s, h.a, h.b)
	}
	var vol span
	if h, ok := find(volumeRes, s); ok {
		l.volume = small(h.num)
		s = blank(s, h.a, h.b)
		vol = span{h.a, h.b}
	}

	at, end := -1, -1
	var keep span
	if h, ok := chapterNumber(s); ok {
		at, end, l.num, keep = h.a, h.b, h.n, h.keep
		if h.extra != "" {
			l.part = small8(h.extra)
		}
	}
	var part span
	if at >= 0 && l.num%whole == 0 && l.part == 0 {
		s, part = l.readPart(s, end)
	}

	// A special or prologue can precede the chapter number or appear without one. After any part suffix is blanked, only a special can follow the number with just whitespace between them ("12 extra", "第10话 番外").
	// "Ch.1 - Prologue" is chapter 1 with the subtitle Prologue.
	kind, ka, kb := findKeyword(s)
	if ka >= 0 && (at < 0 || ka < at || kind == Special && ka >= end && strings.TrimSpace(s[end:ka]) == "") {
		l.kind, l.num, l.part, l.last = kind, 0, 0, false
		l.title = normTitle(blank(s, ka, kb))
		used.add(ka, kb)
		return l, used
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
		used.add(vol.a, vol.b)
	}
	if at >= 0 {
		if keep.b > keep.a {
			s = blank(s, at, keep.a)
			s = blank(s, keep.b, end)
			used.add(at, keep.a)
			used.add(keep.b, end)
		} else {
			s = blank(s, at, end)
			used.add(at, end)
		}
		if part.b > part.a {
			used.add(part.a, part.b)
		}
	}
	l.title = normTitle(s)
	return l, used
}

// Heading separates a source chapter's displayed number or kind from the remaining name.
type Heading struct {
	Kind Kind
	Num  Num  // Chapter number for Regular, Decimal, or Part; volume number for Volume.
	Part int8 // One-based part index as in Key.Part; an unresolved "下 / 后篇" uses 127.
	// Rest keeps the source text after removing a recognized work-title prefix and the consumed markers. Season and contextual volume markers remain.
	// Rest is empty if no letters or digits remain.
	Rest string
}

// Heads extracts headings for each chapter of one source in a single parse pass and resolves final-part markers such as "下 / 后篇" as in the unified view.
// That resolution uses the other identified parts of the same chapter and season or volume scope.
func Heads(s Source) []Heading {
	_, _, hs, _ := parseSource(s, true)
	return hs
}

// Head parses the number and remaining display text from one name. A final-part marker such as "下" uses 127 until the rest of the source is available.
func Head(title, name string) Heading {
	folded, same := foldMapped(name)
	l, used := scan(folded, fold(title))
	h := Heading{Kind: l.kind, Num: l.num, Part: l.part}
	if l.kind == Part && l.last {
		h.Part = loneLast
	}
	var b strings.Builder
	h.Rest = headingRest(name, folded, same, used, nil, &b)
	return h
}

// headingRest builds the display subtitle from the original chapter name by removing the stripped prefix and marker spans in used.
// When sameOffsets is true, folded byte offsets match name byte offsets directly and rune decoding is skipped.
// When atBuf is non-nil, its backing array is reused across chapters in a source.
func headingRest(name, folded string, sameOffsets bool, used cuts, atBuf *[]int, b *strings.Builder) string {
	cut := used.at[:used.n]
	if len(cut) == 1 && used.from == cut[0].a && cut[0].b == len(folded) {
		return ""
	}
	var rest string
	if len(cut) == 0 && used.from == 0 {
		rest = name
	} else if len(cut) == 1 && sameOffsets && len(folded) == len(name) && (used.from == cut[0].a || cut[0].b == len(folded)) {
		if used.from == cut[0].a {
			rest = name[cut[0].b:]
		} else {
			rest = name[used.from:cut[0].a]
		}
	} else {
		if len(cut) > 1 {
			slices.SortFunc(cut, func(x, y span) int { return x.a - y.a })
		}
		b.Reset()
		from := used.from
		if sameOffsets && len(folded) == len(name) {
			for _, c := range cut {
				b.WriteString(name[from:c.a])
				b.WriteByte(' ')
				from = c.b
			}
			b.WriteString(name[from:])
		} else {
			// fold preserves the rune count, so map its byte offsets back to the original name rune by rune.
			need := len(folded) + 1
			var at []int
			if atBuf != nil {
				at = *atBuf
			}
			if cap(at) < need {
				at = make([]int, need)
			} else {
				at = at[:need]
			}
			for i, j := 0, 0; i < len(name); {
				_, n := utf8.DecodeRuneInString(name[i:])
				_, m := utf8.DecodeRuneInString(folded[j:])
				at[j] = i
				i, j = i+n, j+m
			}
			at[len(folded)] = len(name)
			if atBuf != nil {
				*atBuf = at
			}
			for _, c := range cut {
				b.WriteString(name[at[from]:at[c.a]])
				b.WriteByte(' ')
				from = c.b
			}
			b.WriteString(name[at[from]:])
		}
		rest = b.String()
	}
	if strings.ContainsAny(rest, "([【（［") {
		rest = emptyBrackets.ReplaceAllString(rest, " ")
	}
	rest = collapseSpaces(rest)
	rest = strings.TrimFunc(rest, func(r rune) bool { return strings.ContainsRune(restTrim, r) })
	if strings.ContainsFunc(rest, isWordRune) {
		return rest
	}
	return ""
}

func collapseSpaces(s string) string {
	s = strings.TrimFunc(s, unicode.IsSpace)
	if !strings.ContainsFunc(s, unicode.IsSpace) {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

var emptyBrackets = regexp.MustCompile(`[(\[【（［]\s*[)\]】）］]`)

const restTrim = " \t-–—:：·・|｜_,，.。、~～/"

type hit struct {
	a, b     int
	num      string
	numEnd   int
	extra    string
	extraEnd int
}

// find chooses the earliest first-capture position across the patterns and keeps the earlier pattern on ties.
// "Ch.2 - 第1话的后续" is chapter 2; the later chapter marker is part of the subtitle.
func find(ps []pattern, s string) (hit, bool) {
	var best hit
	found := false
	have := marksOf(s)
	before := have // The marks before the best match.
	for _, p := range ps {
		// Only an earlier match can replace the best one.
		if have&p.needs != p.needs || before&p.start == 0 {
			continue
		}
		if m := p.re.FindStringSubmatchIndex(s); m != nil && (!found || m[2] < best.a) {
			best, found = hit{a: m[2], b: m[3], num: s[m[4]:m[5]], numEnd: m[5]}, true
			before = marksOf(s[:best.a])
			if len(m) >= 8 && m[6] >= 0 {
				best.extra, best.extraEnd = s[m[6]:m[7]], m[7]
			}
		}
	}
	return best, found
}

type numHit struct {
	a, b  int
	n     Num
	extra string
	keep  span // Subspan of [a, b) to keep in the subtitle, such as "-1" inside "第10.5-1话".
}

// chapterNumber tries explicit markers first. Only if none match, ignore quantities (see quantityRe) and accept the first bare number when no letter or digit precedes it or there is just one bare-number match.
func chapterNumber(s string) (numHit, bool) {
	if h, ok := find(chapterRes, s); ok {
		n, ok := parseNum(h.num)
		if !ok {
			return numHit{}, false
		}
		nh := numHit{a: h.a, b: h.b, n: n, extra: h.extra}
		// Hyphenated part numbers only apply to whole chapters; keep the suffix in the subtitle for decimals.
		if nh.extra != "" && n%whole != 0 {
			nh.extra = ""
			if h.extraEnd == h.b {
				nh.b = h.numEnd
			} else {
				_, tail := utf8.DecodeLastRuneInString(s[h.a:h.b])
				nh.keep = span{h.numEnd, h.b - tail}
			}
		}
		return nh, true
	}
	locs := slices.DeleteFunc(bareRe.FindAllStringSubmatchIndex(s, -1), func(m []int) bool { return quantityRe.MatchString(s[m[1]:]) })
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
		if n%whole == 0 {
			h.extra = s[m[4]:m[5]]
		} else {
			h.b = m[3]
		}
	}
	return h, ok
}

// readPart reads a split suffix after the chapter number, blanks the matched span, and returns its location.
func (l *label) readPart(s string, end int) (string, span) {
	rest := s[end:]
	// Both expressions allow only whitespace before the bracket or word.
	next, _ := utf8.DecodeRuneInString(strings.TrimLeft(rest, " \t\n\f\r"))
	bracket := next == '(' || next == '[' || next == '【'
	if bracket {
		if m := partNumRe.FindStringSubmatchIndex(rest); m != nil {
			l.part = small8(rest[m[4]:m[5]])
			return blank(s, end+m[2], end+m[3]), span{end + m[2], end + m[3]}
		}
	}
	var m []int
	if bracket || strings.ContainsRune("上中下前后後", next) {
		m = partWordRe.FindStringSubmatchIndex(rest)
	}
	if m != nil {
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
		return blank(s, end+m[2], end+m[3]), span{end + m[2], end + m[3]}
	}
	if h, ok := find(partTagRes, rest); ok {
		if n, ok := parseNum(h.num); ok && n%whole == 0 {
			l.part = int8(min(n/whole, Num(loneLast)-1))
			return blank(s, end+h.a, end+h.b), span{end + h.a, end + h.b}
		}
	}
	return s, span{}
}

// fold maps fullwidth ASCII forms and the ideographic space to ASCII, then applies Unicode lowercase.
func fold(s string) string {
	folded, _ := foldMapped(s)
	return folded
}

// foldMapped applies fold and reports whether every rune kept its original UTF-8 byte length.
func foldMapped(s string) (string, bool) {
	same := true
	out := strings.Map(func(r rune) rune {
		orig := r
		switch {
		case r >= '！' && r <= '～':
			r -= 0xFEE0
		case r == '\u3000':
			r = ' '
		}
		r = unicode.ToLower(r)
		if r != orig && utf8.RuneLen(r) != utf8.RuneLen(orig) {
			same = false
		}
		return r
	}, s)
	return out, same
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

// normTitle keeps only Unicode letters and digits, in Simplified characters, so punctuation, spacing, and script do not affect subtitle comparisons.
func normTitle(s string) string {
	s = strings.TrimSpace(s) // Often all there is to remove, which saves a copy.
	s = strings.Map(func(r rune) rune {
		if isWordRune(r) {
			return r
		}
		return -1
	}, s)
	if s == "" {
		return ""
	}
	return hanzi.Simplified(s)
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
