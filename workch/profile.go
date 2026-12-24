// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import (
	"cmp"
	"slices"
	"strings"
)

// Scheme is the numbering system inferred from a whole source or sequence. Sources with different schemes do not merge.
type Scheme uint8

const (
	// Opaque means more than half the entries have kind Unknown. Such a source stays in its own sequence.
	Opaque Scheme = iota
	// Continuous means no season or volume numbering reset was detected.
	Continuous
	// PerVolume indicates a numbering reset: the same numbered group occurs in different seasons or volumes.
	PerVolume
	// Volumes means volume-only entries outnumber numbered chapters, including parts and fractional chapters.
	Volumes
)

type chapter struct {
	ref  Ref
	scan string
	label
	ctx scope // Season and volume scope for PerVolume; season scope only for Volumes. Opaque keeps any inferred scope for grouping within the source.
	// replaced lists uploads of this chapter that the source no longer lists; see foldReplaced.
	replaced []Ref
}

// scope records the season and volume that participate in numbering resets. An unused dimension is 0.
// Separate fields support resets within seasons and distinguish season-only from volume-only numbering.
type scope struct{ season, volume int16 }

func (a scope) cmp(b scope) int {
	return cmp.Or(cmp.Compare(a.season, b.season), cmp.Compare(a.volume, b.volume))
}

// group is the unit of comparison across sources. Whole chapters and their parts share a group so both split layouts can be compared together.
// Fractional chapters and volumes have their own numbers. Class Unknown (specials, prologues, or unrecognized names) never merges.
type group struct {
	class Kind
	ctx   scope
	num   Num
}

func classOf(k Kind) Kind {
	switch k {
	case Regular, Part:
		return Regular
	case Decimal, Volume:
		return k
	}
	return Unknown
}

// shift applies offset k only to known classes using the scheme's numbering unit.
// Chapter offsets leave occasional volume numbers alone; volume offsets likewise leave chapter numbers alone.
func (g group) shift(k Num, s Scheme) group {
	if g.class == Unknown || (g.class == Volume) != (s == Volumes) {
		return g
	}
	g.num += k
	return g
}

// unitClass selects the counted unit: a volume for Volumes, or a whole-chapter group otherwise.
func unitClass(s Scheme) Kind {
	if s == Volumes {
		return Volume
	}
	return Regular
}

// local groups equal numbered keys and part indices within one source; its candidates are not necessarily interchangeable versions.
type local struct {
	group
	part  int8
	match MatchKind
	chs   []chapter
	// titles holds normalized subtitles used only by this numbered local within the source.
	titles []string
	// pair is one more than the row that this entry of a conflicting group matches by name; see splitNames.
	pair int
}

func (l local) kind() Kind { return l.chs[0].kind }

type profile struct {
	manga  int
	scheme Scheme
	// season comes from a valid marker in the work title. Otherwise use the first numbered entry's season, or 1 if that entry has none.
	// Sources starting in different seasons need matching subtitles for at least anchors counted groups.
	season int16
	locals []local
	// unitAt maps whole-chapter groups (or volumes) to their first position in locals.
	unitAt map[group]int
}

func profileOf(s Source) *profile {
	chs, scheme, _, foldedTitle := parseSource(s, false)
	return profileFromParsed(s.Manga, foldedTitle, chs, scheme)
}

func profileFromParsed(manga int, foldedTitle string, chs []chapter, scheme Scheme) *profile {
	p := &profile{manga: manga, scheme: scheme, season: firstSeason(foldedTitle, chs)}
	p.locals = localsOf(chs)
	p.unitAt = make(map[group]int, len(p.locals))
	unit := unitClass(p.scheme)
	for i, l := range p.locals {
		if _, seen := p.unitAt[l.group]; l.class == unit && !seen {
			p.unitAt[l.group] = i
		}
	}
	return p
}

// chaptersOf parses chapter names, derives numbering scopes and the scheme, and resolves final-part markers such as "下 / 后篇".
func chaptersOf(s Source) ([]chapter, Scheme) {
	chs, scheme, _, _ := parseSource(s, false)
	return chs, scheme
}

// parseSource folds s.Title once and runs scan once per chapter, folds replaced uploads, then derives the numbering scheme and resolves final-part markers.
// When withHeads is true, it also builds display headings from the same scan pass without re-scanning.
func parseSource(s Source, withHeads bool) ([]chapter, Scheme, []Heading, string) {
	if len(s.Chapters) == 0 {
		var hs []Heading
		if withHeads {
			hs = []Heading{}
		}
		return nil, Continuous, hs, ""
	}
	foldedTitle := fold(s.Title)
	chs := make([]chapter, len(s.Chapters))
	var hs []Heading
	var at []int
	var b strings.Builder
	if withHeads {
		hs = make([]Heading, len(s.Chapters))
	}
	for i, c := range s.Chapters {
		folded, same := foldMapped(c.Name)
		l, used := scan(folded, foldedTitle)
		chs[i] = chapter{ref: Ref{Manga: s.Manga, Chapter: c.ID}, scan: strings.TrimSpace(c.Scanlator), label: l}
		if withHeads {
			hs[i] = Heading{
				Kind: l.kind,
				Num:  l.num,
				Part: l.part,
				Rest: headingRest(c.Name, folded, same, used, &at, &b),
			}
		}
	}
	chs, kept := foldReplaced(chs, s.Chapters)
	scheme := schemeOf(chs)
	resolveParts(chs)
	if withHeads {
		for i := range hs {
			if hs[i].Kind == Part {
				j := i
				if kept != nil {
					j = kept[i]
				}
				hs[i].Part = chs[j].part
			}
		}
	}
	return chs, scheme, hs, foldedTitle
}

// foldReplaced moves each missing chapter into the listed chapter that replaced it, so that a source which uploads its chapters again
// does not seem to repeat their numbers. chs parallels src. It returns the remaining chapters and, for each original chapter, the index
// of the one that now stands for it; the indices are nil if nothing was folded.
//
// The replacement must have the same parsed name and be the only such chapter with the same scanlator or, failing that, the only one where
// either label is absent. More than one candidate suggests an unmarked numbering reset or separate parts, so leave the chapter to the usual matching.
// Fold before deriving numbering scopes: a missing chapter keeps its old position, which may now fall in another season.
func foldReplaced(chs []chapter, src []Chapter) ([]chapter, []int) {
	if !slices.ContainsFunc(src, func(c Chapter) bool { return c.Missing }) {
		return chs, nil
	}
	listed := make(map[label][]int, len(chs))
	for i, c := range chs {
		// Without a number or a name, as in a bare "番外", nothing tells one chapter from the next.
		if !src[i].Missing && (classOf(c.kind) != Unknown || c.title != "") {
			listed[c.label] = append(listed[c.label], i)
		}
	}
	only := func(is []int, ok func(scan string) bool) (at, n int) {
		for _, i := range is {
			if ok(chs[i].scan) {
				at, n = i, n+1
			}
		}
		return at, n
	}
	by := make([]int, len(chs)) // The replacement of each chapter, or itself.
	folded := false
	for i, c := range chs {
		by[i] = i
		if !src[i].Missing {
			continue
		}
		at, n := only(listed[c.label], func(scan string) bool { return scan == c.scan })
		if n == 0 {
			at, n = only(listed[c.label], func(scan string) bool { return scan == "" || c.scan == "" })
		}
		if n == 1 {
			by[i], folded = at, true
			chs[at].replaced = append(chs[at].replaced, c.ref)
		}
	}
	if !folded {
		return chs, nil
	}
	out := make([]chapter, 0, len(chs))
	kept := make([]int, len(chs))
	for i, c := range chs {
		if by[i] == i {
			kept[i] = len(out)
			out = append(out, c)
		}
	}
	for i, at := range by {
		kept[i] = kept[at] // Replacements are never folded themselves.
	}
	return out, kept
}

// schemeOf detects numbering and records season and volume scope in ctx.
// Only a strict majority of Unknown entries makes a source Opaque. Recognized prologues and specials are not Unknown, although they do not merge.
func schemeOf(chs []chapter) Scheme {
	unknown, numbered, vols := 0, 0, 0
	for _, c := range chs {
		switch c.kind {
		case Unknown:
			unknown++
		case Regular, Part, Decimal:
			numbered++
		case Volume:
			numbered++
			vols++
		}
	}
	// Keep numbering scopes even for Opaque sources so equal-numbered chapters in different scopes stay separate within a source.
	scheme := numberedScheme(chs, numbered, vols)
	if unknown*2 > len(chs) {
		return Opaque
	}
	return scheme
}

// numberedScheme derives a scheme from numbered entries and records the season and volume scopes in ctx.
func numberedScheme(chs []chapter, numbered, vols int) Scheme {
	season := func(c *chapter) int16 { return c.season }
	volume := func(c *chapter) int16 { return c.volume }
	none := make([]int16, len(chs))
	seasons := ctxOf(chs, season, true, nil)
	bySeason := repeats(chs, none, seasons)
	if !bySeason {
		seasons = none
	}
	if vols*2 > numbered {
		// Volumes may restart at volume 1 each season. Keep the season scope so equal volume numbers in different seasons do not become versions of one volume.
		for i := range chs {
			chs[i].ctx = scope{season: seasons[i]}
		}
		return Volumes
	}
	// Inherit season markers to detect resets such as "第1话 … 第二季 第1话" when season 1 is omitted. For volume resets, use only explicit volume markers.
	// On MangaDex, versions of the same chapter may omit volume numbers. Inheriting one at a volume boundary can falsely indicate a reset.
	// Compare volumes within a season: starting at volume 1 in a new season is not itself a chapter numbering reset by volume.
	byVolume := repeats(chs, seasons, ctxOf(chs, volume, false, nil))
	if !bySeason && !byVolume {
		return Continuous
	}
	volumes := none
	if byVolume {
		volumes = ctxOf(chs, volume, true, seasons)
	}
	for i := range chs {
		chs[i].ctx = scope{seasons[i], volumes[i]}
	}
	return PerVolume
}

// ctxOf returns each chapter's season or volume. With inherit, use the latest marker starting at 1; without it, missing markers stay 0.
// If within is non-nil, any change resets the inherited value to 1 so the previous season's volume does not carry over.
func ctxOf(chs []chapter, marker func(*chapter) int16, inherit bool, within []int16) []int16 {
	ctx := make([]int16, len(chs))
	cur := int16(1)
	for i := range chs {
		if within != nil && i > 0 && within[i] != within[i-1] {
			cur = 1
		}
		m := marker(&chs[i])
		if !inherit {
			ctx[i] = m
			continue
		}
		if m > 0 {
			cur = m
		}
		ctx[i] = cur
	}
	return ctx
}

// repeats detects the same numbered class and number within one outer scope and across different nonzero inner scopes.
// Whole chapters and their parts count together: "S1 E1 Part 1" and "S2 E1" are evidence of a reset.
func repeats(chs []chapter, outer, inner []int16) bool {
	var seen int16
	distinct := false
	for _, v := range inner {
		if v == 0 {
			continue
		}
		if seen == 0 {
			seen = v
		} else if v != seen {
			distinct = true
			break
		}
	}
	if !distinct {
		return false
	}
	type key struct {
		outer int16
		class Kind
		num   Num
	}
	first := make(map[key]int16, len(chs))
	for i, c := range chs {
		if classOf(c.kind) == Unknown || inner[i] == 0 {
			continue
		}
		k := key{outer[i], classOf(c.kind), c.num}
		if was, ok := first[k]; !ok {
			first[k] = inner[i]
		} else if was != inner[i] {
			return true
		}
	}
	return false
}

func firstSeason(foldedTitle string, chs []chapter) int16 {
	if h, ok := find(seasonRes, foldedTitle); ok {
		if n := small(h.num); n > 0 {
			return n
		}
	}
	for _, c := range chs {
		if classOf(c.kind) != Unknown {
			return max(c.season, 1)
		}
	}
	return 1
}

// loneLast is the part index for an unresolved "下 / 后篇". It sorts after every explicit part, whose index is capped below it.
const loneLast int8 = 127

// resolveParts sets "下 / 后篇" after the largest non-final part in that chapter and scope: "上 / 下" is 1, 2; "上 / 中 / 下" is 1, 2, 3.
// If the chapter and scope have no positive non-final part index, use loneLast so it cannot match an explicit part.
// Otherwise a source with only "10上" could be merged with one containing only "10下".
func resolveParts(chs []chapter) {
	type key struct {
		ctx scope
		num Num
	}
	var top map[key]int8
	hasLast := false
	for _, c := range chs {
		if c.kind != Part {
			continue
		}
		if c.last {
			hasLast = true
			continue
		}
		if top == nil {
			top = map[key]int8{}
		}
		k := key{c.ctx, c.num}
		top[k] = max(top[k], c.part)
	}
	if !hasLast {
		return
	}
	for i := range chs {
		if c := &chs[i]; c.kind == Part && c.last {
			c.part = loneLast
			if n := top[key{c.ctx, c.num}]; n > 0 {
				c.part = n + 1
			}
		}
	}
}

// localsOf groups equal numbered keys and part indices in first-seen order, leaving nonmergeable names separate.
func localsOf(chs []chapter) []local {
	type key struct {
		group
		part int8
	}
	at := make(map[key]int, len(chs))
	ls := make([]local, 0, len(chs))
	repeated := false
	prev := -1 // The local of the preceding chapter.
	for i, c := range chs {
		// Most chapters have one version. Limit this subslice of chs to capacity 1 so append allocates rather than overwriting the next chapter.
		one := chs[i : i+1 : i+1]
		g := group{class: classOf(c.kind), ctx: c.ctx, num: c.num}
		if g.class == Unknown {
			prev = len(ls)
			ls = append(ls, local{group: g, chs: one})
			continue
		}
		k := key{g, c.part}
		if j, ok := at[k]; ok {
			if j != prev {
				ls[j].match = Ambiguous // Gathered from nonadjacent chapters; joinLabelled may still accept it.
			}
			ls[j].chs = append(ls[j].chs, c)
			prev, repeated = j, true
			continue
		}
		prev = len(ls)
		at[k] = prev
		ls = append(ls, local{group: g, part: c.part, chs: one})
	}
	if repeated {
		ls = joinLabelled(chs, ls)
	}

	// A subtitle shared by different numbered locals is not evidence; for example, every chapter may repeat the work title.
	var owner map[string]int
	for i, l := range ls {
		if l.class == Unknown {
			continue
		}
		for _, c := range l.chs {
			if c.title == "" {
				continue
			}
			if owner == nil {
				owner = make(map[string]int, len(ls))
			}
			if o, ok := owner[c.title]; !ok {
				owner[c.title] = i
			} else if o != i {
				owner[c.title] = -1
			}
		}
	}
	mixed := mixedLayouts(ls)
	// A whole chapter overlaps every part, even under the same label.
	for _, l := range ls {
		if l.part != 0 {
			if _, ok := at[key{group: l.group}]; ok {
				if mixed == nil {
					mixed = map[group]bool{}
				}
				mixed[l.group] = true
			}
		}
	}
	for i := range ls {
		l := &ls[i]
		if l.match == Single {
			l.match = matchOf(l.chs)
		}
		if mixed[l.group] {
			l.match = Ambiguous
		}
		for _, c := range l.chs {
			if c.title != "" && owner[c.title] == i && !slices.Contains(l.titles, c.title) {
				l.titles = append(l.titles, c.title)
			}
		}
	}
	return ls
}

// joinLabelled accepts nonadjacent candidates as versions of one chapter when the source lists its chapters label by label,
// for example "第24话" and "第25话" from one scanlator, then "第1话" onward from another. Equal numbers are then never adjacent.
// The names must match, the labels must be distinct, and the chapter must not be split. Otherwise a missed numbering reset
// is still the likelier explanation. Chapters without a label form a run like any other, provided that some chapter does repeat
// at a distance: a repeat only where two runs meet may just be missing its label. The version from the longest run comes first and sets the position, so a few early translations
// do not move their chapters to the front. This includes the chapter where two runs meet, whose versions happen to be adjacent.
func joinLabelled(chs []chapter, ls []local) []local {
	run := map[string]int{} // Chapters per label.
	for i, c := range chs {
		if run[c.scan] > 0 && chs[i-1].scan != c.scan {
			return ls // This label has more than one run.
		}
		run[c.scan]++
	}
	split := map[group]bool{}
	apart := false
	for _, l := range ls {
		if l.part != 0 {
			split[l.group] = true
		}
		apart = apart || l.match == Ambiguous
	}
	distinct := func(vs []chapter) bool {
		seen := map[string]bool{}
		for _, c := range vs {
			if seen[c.scan] || c.scan == "" && !apart {
				return false
			}
			seen[c.scan] = true
		}
		return true
	}
	at := make(map[Ref]int, len(chs))
	for i, c := range chs {
		at[c.ref] = i
	}
	moved := false
	for i := range ls {
		l := &ls[i]
		if len(l.chs) < 2 || split[l.group] || !distinct(l.chs) ||
			slices.ContainsFunc(l.chs, func(c chapter) bool { return c.title != l.chs[0].title }) {
			continue
		}
		l.match = Same
		slices.SortStableFunc(l.chs, func(a, b chapter) int { return run[b.scan] - run[a.scan] })
		moved = true
	}
	if moved {
		slices.SortStableFunc(ls, func(a, b local) int { return at[a.chs[0].ref] - at[b.chs[0].ref] })
	}
	return ls
}

// mixedLayouts flags groups where distinct scanlator labels have unequal sorted part lists with one or more common indices.
// The overlapping indices are not interchangeable versions; every part in the group stays ambiguous, as with conflicting splits across sources.
// Disjoint part lists do not trigger this rule because their parts could not be treated as alternate versions.
func mixedLayouts(ls []local) map[group]bool {
	// Two scanlators can share a common part index only if both appear in the same (group, part) local.
	// Skip all nested allocations for groups without such a multi-scanlator overlap.
	var cand map[group]bool
	for _, l := range ls {
		if l.class == Unknown || len(l.chs) < 2 {
			continue
		}
		first := l.chs[0].scan
		for _, c := range l.chs[1:] {
			if c.scan != first {
				if cand == nil {
					cand = map[group]bool{}
				}
				cand[l.group] = true
				break
			}
		}
	}
	if len(cand) == 0 {
		return nil
	}
	layouts := make(map[group]map[string][]int8, len(cand))
	for _, l := range ls {
		if !cand[l.group] {
			continue
		}
		byScan := layouts[l.group]
		if byScan == nil {
			byScan = map[string][]int8{}
			layouts[l.group] = byScan
		}
		for _, c := range l.chs {
			byScan[c.scan] = append(byScan[c.scan], l.part)
		}
	}
	var mixed map[group]bool
	for g, byScan := range layouts {
		var seen [][]int8
		for _, parts := range byScan {
			slices.Sort(parts)
			for _, o := range seen {
				if !slices.Equal(o, parts) && slices.ContainsFunc(o, func(x int8) bool { return slices.Contains(parts, x) }) {
					if mixed == nil {
						mixed = map[group]bool{}
					}
					mixed[g] = true
				}
			}
			seen = append(seen, parts)
		}
	}
	return mixed
}

// matchOf treats candidates with the same key as versions of one chapter only when their scanlator labels are present and distinct.
// A missing or repeated label makes the match ambiguous: these may be reuploads or differently split parts.
func matchOf(chs []chapter) MatchKind {
	if len(chs) == 1 {
		return Single
	}
	seen := map[string]bool{}
	for _, c := range chs {
		if c.scan == "" || seen[c.scan] {
			return Ambiguous
		}
		seen[c.scan] = true
	}
	return Same
}
