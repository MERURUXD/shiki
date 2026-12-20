// Package chapternum recognises chapter numbers in chapter names the way
// Mihon's ChapterRecognition reads a name and then the whole list, so
// chapters from sources that give no number get the numbers Mihon users
// know. It also drops Chinese volume and season markers (第3卷, 第2季),
// which Mihon reads as the chapter number, and knows a few Chinese words
// for bonus chapters and prologues.
package chapternum

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const number = `([0-9]+)(\.[0-9]+)?(\.?[a-z]+)?`

var (
	basic = regexp.MustCompile(`ch\. *` + number)
	plain = regexp.MustCompile(number)
	// A volume or season. As in Mihon, the short forms only count right
	// before the number: a spaced "s 2" is too often the end of a word, as
	// in "Mob's 100", so it bounds no filling.
	volume = regexp.MustCompile(`\b(?:(?:vol(?:ume)?|season)[^a-z0-9]? *|[vs]\.?)[0-9]+(?:\.[0-9]+)?\b` +
		`|第? *[0-9]+(?:\.[0-9]+)? *[卷巻季]`)
	part = regexp.MustCompile(`\bpart\.? *([0-9]+|i{1,3}|iv|vi{0,3}|ix|x)\b`)
	// Mihon's tags to drop from a name with several numbers. volume has
	// taken their plain forms already; this also catches "S 2" and "v 3",
	// which volume leaves alone since "Mob's 100" has only one number.
	// Unlike Mihon it also takes "S. 2", which Mihon reads as chapter 2.
	unwanted = regexp.MustCompile(`\b(?:v|ver|vol|version|volume|season|s)(?:[^a-z0-9] *)?[0-9]+`)
	// "1 extra" should parse like "1extra".
	unwantedSpace = regexp.MustCompile(`\s+(extra|special|omake)`)
	romans        = []string{"i", "ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x"}

	anyNumber = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)
	// A number after this is the chapter number even when every similar
	// name shares it. Mihon's, and 第 for Chinese names.
	chapterPrefix = regexp.MustCompile(`(?:\b(?:ch|chap|chapter|ep|episode)[.:,]? *|#|第 *)$`)
	// Explicit chapter markers used when a name has multiple numbers.
	// Unlike chapterPrefix, "#" requires a non-alphanumeric boundary so
	// literal forms like "1#2" keep the leading number.
	explicitChapter    = regexp.MustCompile(`(?:\b(?:ch|chap|chapter|ep|episode)[.:,]? *|(?:^|[^a-z0-9])# *|第 *)` + number)
	leadingColonNumber = regexp.MustCompile(`^\s*` + number + `\s*[:：]`)
	// No-space CJK chapter or volume suffix directly following a manga title.
	cjkChapterSuffix = regexp.MustCompile(`^(?:第 *[0-9]+(?:\.[0-9]+)? *[话話章回卷巻季]|[0-9]+(?:\.[0-9]+)? *[话話章回])`)
	// Mihon's words for bonus chapters and prologues, and Chinese ones.
	// \b does not separate Chinese characters, so those go without.
	bonus    = regexp.MustCompile(`\b(?:extra|bonus|omake|special|side ?story|afterword|interlude)|番外|特[别別]篇|后记|後記|附[录錄]|彩蛋|小[剧劇]场|小[剧劇]場`)
	prologue = regexp.MustCompile(`\b(?:prologue|one.?shot|pilot)\b|序章|序幕|楔子|序[话話]`)
)

// Parse returns the chapter number in name, or -1. The manga title is
// removed when it is a separate prefix, so digits in a title are not
// mistaken for the chapter number.
func Parse(mangaTitle, name string) float64 {
	return ParseList(mangaTitle, []string{name}, nil)[0]
}

// ParseList numbers a manga's chapters, named from the most to the least
// recent, the way Mihon reads a whole list: each name as Parse does, but
// numbers that every similar name shares are not the chapter number, and
// chapters without a number are numbered after the chapters around them
// (see fill). given, if not nil, holds the numbers the source gave, -1
// where it gave none; those are kept. It returns -1 for a chapter it
// cannot number.
func ParseList(mangaTitle string, names []string, given []float64) []float64 {
	known := func(i int) bool { return given != nil && given[i] >= 0 }
	cleaned := make([]string, len(names))
	for i, name := range names {
		cleaned[i] = clean(mangaTitle, name)
	}
	// Volume markers go first, whole: a shared volume number taken out
	// alone would leave "vol." to swallow the chapter number after it.
	unmarked := make([]string, len(names))
	for i, n := range cleaned {
		unmarked[i] = volume.ReplaceAllString(n, " ")
	}
	shared := sharedNumbers(unmarked, known)
	nums := make([]*num, len(names))
	volumes := make([]string, len(names))
	for i, n := range cleaned {
		if known(i) {
			nums[i] = &num{base: given[i]}
		} else {
			nums[i] = parseName(removeRanges(unmarked[i], shared[i]))
		}
		// Only from the name: newer chapters may not be in a volume yet.
		volumes[i] = volumeOf(n)
	}
	fill(cleaned, nums, volumes)
	out := make([]float64, len(names))
	for i, n := range nums {
		out[i] = -1
		if n != nil {
			out[i] = n.value()
		}
	}
	return out
}

func clean(mangaTitle, name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if t := strings.ToLower(strings.TrimSpace(mangaTitle)); t != "" {
		if rest, ok := strings.CutPrefix(n, t); ok && rest != "" {
			first, width := utf8.DecodeRuneInString(rest)
			next, _ := utf8.DecodeRuneInString(rest[width:])
			endsWithDigit := t[len(t)-1] >= '0' && t[len(t)-1] <= '9'
			joinsNumbers := endsWithDigit && ((strings.ContainsRune(".,-", first) && unicode.IsDigit(next)) || (first >= '0' && first <= '9'))
			if !joinsNumbers && (unicode.IsSpace(first) || unicode.IsPunct(first) || cjkChapterSuffix.MatchString(rest)) {
				n = rest
			}
		}
	}
	return n
}

// parseName reads the chapter number of one cleaned name.
func parseName(n string) *num {
	n = volume.ReplaceAllString(n, " ")
	if loc := part.FindStringSubmatchIndex(n); loc != nil {
		// "Chapter 12 Part 3" is 12c; a name with nothing but the part is
		// numbered by it.
		p := partNumber(n[loc[2]:loc[3]])
		if m := parseNumber(n[:loc[0]] + n[loc[1]:]); m != nil {
			if m.letter == 0 && p >= 1 && p <= 26 {
				m.letter = byte('a' + p - 1)
			}
			return m.num()
		}
		return &num{base: float64(p)}
	}
	if m := parseNumber(n); m != nil {
		return m.num()
	}
	return nil
}

// volumeOf returns the volume and season markers of n as one key, "" for
// none. All of them count, each by its kind and value whatever their
// order: "Season 1 Vol.2" and "Season 1 Vol.1" are apart, "Vol.2 Season
// 1" and "Season 1 Vol.2" are not, and "Season 001" is season 1.
func volumeOf(n string) string {
	var key []string
	for _, m := range volume.FindAllString(n, -1) {
		v, err := strconv.ParseFloat(anyNumber.FindString(m), 64)
		if err != nil {
			return ""
		}
		kind := "v"
		if strings.HasPrefix(m, "s") || strings.Contains(m, "季") {
			kind = "s"
		}
		key = append(key, kind+strconv.FormatFloat(v, 'f', -1, 64))
	}
	slices.Sort(key)
	return strings.Join(key, "/")
}

// removeRanges blanks out ranges of n, which do not overlap.
func removeRanges(n string, ranges [][]int) string {
	for i := len(ranges) - 1; i >= 0; i-- {
		n = n[:ranges[i][0]] + " " + n[ranges[i][1]:]
	}
	return n
}

// sharedNumbers finds, per name, the numbers that are the same in every
// name of a group of at least three names that differ only in their
// numbers, such as the 2 in "Group 2 Chapter 385", when reading them one
// by one mistakes it for the chapter number. Fewer names could share a
// number by chance, and something must be left to tell them apart. A
// number after a chapter prefix stays: parts of one chapter share it.
// Chapters numbered by the source are left out.
func sharedNumbers(names []string, known func(int) bool) [][][]int {
	matches := make([][][]int, len(names))
	groups := map[string][]int{}
	var keys []string
	for i, n := range names {
		matches[i] = anyNumber.FindAllStringIndex(n, -1)
		if known(i) {
			continue
		}
		// The text between the numbers, quoted so that a "#" or any other
		// text in a name cannot pass for a number's place.
		parts := anyNumber.Split(n, -1)
		for k, p := range parts {
			parts[k] = strconv.Quote(p)
		}
		key := strings.Join(parts, "#")
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], i)
	}
	out := make([][][]int, len(names))
	for _, key := range keys {
		group := groups[key]
		// The same name twice is one chapter from two releases, so it
		// neither adds to the group nor stops its names reading apart.
		var distinct []string
		for _, i := range group {
			if !slices.Contains(distinct, names[i]) {
				distinct = append(distinct, names[i])
			}
		}
		if len(distinct) < 3 {
			continue
		}
		// Names that read as different numbers one by one are read right
		// already; a shared number in them is part of the chapter number,
		// such as the 1 of "Chapter 14 Part 1" or "Chapter 14-1".
		if readApart(distinct) {
			continue
		}
		first := group[0]
		at := func(i, slot int) string { return names[i][matches[i][slot][0]:matches[i][slot][1]] }
		var removable []int
		differ := false
		for slot := range matches[first] {
			same := true
			for _, i := range group[1:] {
				if at(i, slot) != at(first, slot) {
					same = false
					break
				}
			}
			switch {
			case !same:
				differ = true
			case !chapterPrefix.MatchString(names[first][:matches[first][slot][0]]):
				removable = append(removable, slot)
			}
		}
		if !differ {
			continue
		}
		for _, i := range group {
			for _, slot := range removable {
				out[i] = append(out[i], matches[i][slot])
			}
		}
	}
	return out
}

// readApart reports whether names, read one by one, all have a number and
// no two the same.
func readApart(names []string) bool {
	seen := map[float64]bool{}
	for _, name := range names {
		n := parseName(name)
		if n == nil || seen[n.value()] {
			return false
		}
		seen[n.value()] = true
	}
	return true
}

// fill numbers runs of chapters without a number after the chapters
// around them, only within a volume since chapter numbers may start over
// in the next one:
//   - between two chapters, the missing whole numbers when they fit (2, ?,
//     4 gives 3), or else numbers after the older one (10, ?, 11 gives 10.5)
//   - after the newest chapter, only bonus chapters (100, Afterword gives
//     100.5): newer chapters without a number may be announcements
//   - before the oldest chapter, only a prologue, which gets 0, and volume
//     0 when the chapter after it has a volume
func fill(names []string, nums []*num, volumes []string) {
	numbered := func(i int) *num {
		if i < 0 || i >= len(nums) || nums[i] == nil || nums[i].base < 0 {
			return nil
		}
		return nums[i]
	}
	volumeAt := func(i int) string {
		if i < 0 || i >= len(volumes) {
			return ""
		}
		return volumes[i]
	}
	withinVolume := func(first, last int, v string) bool {
		for i := first; i <= last; i++ {
			if volumes[i] != "" && volumes[i] != v {
				return false
			}
		}
		return true
	}
	for first := 0; first < len(nums); first++ {
		if nums[first] != nil {
			continue
		}
		last := first
		for last+1 < len(nums) && nums[last+1] == nil {
			last++
		}
		// The same name twice in a run is one chapter from two releases:
		// it takes one number, not two.
		var distinct []string
		slot := make([]int, last-first+1)
		for i := first; i <= last; i++ {
			k := slices.Index(distinct, names[i])
			if k < 0 {
				k = len(distinct)
				distinct = append(distinct, names[i])
			}
			slot[i-first] = k
		}
		count := len(distinct)
		set := func(values []float64) { // newest first, one per distinct name
			for i := first; i <= last; i++ {
				nums[i] = &num{base: values[slot[i-first]]}
			}
		}
		newer, older := numbered(first-1), numbered(last+1)
		olderVolume := volumeAt(last + 1)
		bonuses := 0
		for _, n := range distinct {
			if bonus.MatchString(n) {
				bonuses++
			}
		}
		switch {
		case newer != nil && older != nil:
			// Out of order chapters tell nothing about the ones between.
			if newer.value() <= older.value() || volumes[first-1] != olderVolume || !withinVolume(first, last, olderVolume) {
				break
			}
			whole := newer.letter == 0 && older.letter == 0 && isWhole(newer.base) && isWhole(older.base)
			// Bonus chapters are not missing chapters even when they fit.
			if bonuses == 0 && whole && newer.base-older.base-1 == float64(count) {
				values := make([]float64, count)
				for k := range values {
					values[k] = older.base + float64(count-k)
				}
				set(values)
				break
			}
			// Never past the next whole number, which may be a chapter to come.
			// Bounds count sub-chapter letters: 10i is 10.9.
			set(between(count, older.value(), min(newer.value(), math.Floor(older.value())+1)))
		case older != nil:
			if bonuses == count && withinVolume(first, last, olderVolume) {
				set(between(count, older.value(), math.Floor(older.value())+1))
			}
		case newer != nil && newer.base > 0:
			// When the first chapter is already 0, that is the prologue.
			for i := first; i <= last; i++ {
				if prologue.MatchString(names[i]) {
					nums[i] = &num{base: 0}
					if volumes[i] == "" && volumes[first-1] != "" {
						volumes[i] = "0"
					}
				}
			}
		}
		first = last
	}
}

func isWhole(v float64) bool { return v == math.Trunc(v) }

// between returns count numbers between lower and upper, newest first and
// the least recent lowest: .5, .6 and so on after the whole number (10,
// ?, ?, 11 gives 10.6, 10.5), or evenly spread when those do not fit.
func between(count int, lower, upper float64) []float64 {
	var tenths []float64
	for d := 5; d <= 9; d++ {
		// Rounded: tenths are not exact doubles.
		if t := math.Round((math.Floor(lower)+float64(d)/10)*10) / 10; t > lower && t < upper {
			tenths = append(tenths, t)
		}
	}
	if len(tenths) >= count {
		values := tenths[:count]
		slices.Reverse(values)
		return values
	}
	step := (upper - lower) / float64(count+1)
	values := make([]float64, count)
	for k := range values {
		values[k] = lower + step*float64(count-k) // newest first
	}
	// Three decimals read well, but close bounds such as 10.999 and 11
	// would round onto a bound or onto each other; then full precision
	// keeps each chapter strictly between its neighbours.
	rounded := make([]float64, count)
	prev := upper
	for k, v := range values {
		rounded[k] = math.Round(v*1000) / 1000
		if !(rounded[k] > lower && rounded[k] < prev) {
			rounded = values
			break
		}
		prev = rounded[k]
	}
	return rounded
}

// num is a recognized chapter number with the letter of a sub-chapter,
// kept apart so that chapters can be compared and numbered after each
// other.
type num struct {
	base   float64
	letter byte
	// written says the number was written with a decimal or a suffix
	// ("12.0", "12.extra"): its letter then does not count, as in Mihon.
	written bool
}

// value is the number as a float. A letter counts in tenths, "19a" being
// 19.1, but only on a number written whole and only up to "i".
func (n *num) value() float64 {
	if n.letter < 'a' || n.letter > 'i' || n.written || !isWhole(n.base) {
		return n.base
	}
	v, err := strconv.ParseFloat(strconv.FormatFloat(n.base, 'f', -1, 64)+"."+string('1'+n.letter-'a'), 64)
	if err != nil {
		return n.base
	}
	return v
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
		if !leadingColonNumber.MatchString(n) {
			if m := explicitChapter.FindStringSubmatch(n); m != nil {
				return toRecognized(m[1:])
			}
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

func (r *recognized) num() *num {
	v, err := strconv.ParseFloat(r.whole+r.decimal+r.suffix, 64)
	if err != nil {
		return nil
	}
	return &num{base: v, letter: r.letter, written: r.decimal != "" || r.suffix != ""}
}
