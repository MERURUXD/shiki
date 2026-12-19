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
	chs, scheme := chaptersOf(s)
	p := &profile{manga: s.Manga, scheme: scheme, season: firstSeason(s.Title, chs)}
	p.locals = localsOf(chs)
	p.unitAt = map[group]int{}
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
	chs := make([]chapter, len(s.Chapters))
	for i, c := range s.Chapters {
		chs[i] = chapter{ref: Ref{Manga: s.Manga, Chapter: c.ID}, scan: strings.TrimSpace(c.Scanlator), label: parse(s.Title, c.Name)}
	}
	scheme := schemeOf(chs)
	resolveParts(chs)
	return chs, scheme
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

func firstSeason(title string, chs []chapter) int16 {
	if h, ok := find(seasonRes, fold(title)); ok {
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
	top := map[key]int8{}
	for _, c := range chs {
		if c.kind == Part && !c.last {
			k := key{c.ctx, c.num}
			top[k] = max(top[k], c.part)
		}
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
	var scattered map[int]bool // Returning to a key other than the last-created local makes its candidates ambiguous. The key includes the part index.
	for i, c := range chs {
		// Most chapters have one version. Limit this subslice of chs to capacity 1 so append allocates rather than overwriting the next chapter.
		one := chs[i : i+1 : i+1]
		g := group{class: classOf(c.kind), ctx: c.ctx, num: c.num}
		if g.class == Unknown {
			ls = append(ls, local{group: g, chs: one})
			continue
		}
		k := key{g, c.part}
		if j, ok := at[k]; ok {
			if j != len(ls)-1 {
				if scattered == nil {
					scattered = map[int]bool{}
				}
				scattered[j] = true
			}
			ls[j].chs = append(ls[j].chs, c)
			continue
		}
		at[k] = len(ls)
		ls = append(ls, local{group: g, part: c.part, chs: one})
	}

	// A subtitle shared by different numbered locals is not evidence; for example, every chapter may repeat the work title.
	owner := make(map[string]int, len(ls))
	for i, l := range ls {
		for _, c := range l.chs {
			if c.title == "" || l.class == Unknown {
				continue
			}
			if o, ok := owner[c.title]; !ok {
				owner[c.title] = i
			} else if o != i {
				owner[c.title] = -1
			}
		}
	}
	mixed := mixedLayouts(ls)
	for i := range ls {
		l := &ls[i]
		l.match = matchOf(l.chs)
		if scattered[i] || mixed[l.group] {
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

// A whole chapter overlaps every part, even under the same scanlator label.
// Different split layouts conflict when they share at least one part.
// The overlapping indices are not interchangeable versions; every part in the group stays ambiguous, as with conflicting splits across sources.
func mixedLayouts(ls []local) map[group]bool {
	layouts := map[group]map[string][]int8{}
	for _, l := range ls {
		if l.class == Unknown {
			continue
		}
		if layouts[l.group] == nil {
			layouts[l.group] = map[string][]int8{}
		}
		for _, c := range l.chs {
			layouts[l.group][c.scan] = append(layouts[l.group][c.scan], l.part)
		}
	}
	mixed := make(map[group]bool)
	for g, byScan := range layouts {
		var seen [][]int8
		var whole, split bool
		for _, parts := range byScan {
			slices.Sort(parts)
			whole = whole || slices.Contains(parts, 0)
			split = split || slices.ContainsFunc(parts, func(p int8) bool { return p != 0 })
			if whole && split {
				mixed[g] = true
				break
			}
			for _, o := range seen {
				if !slices.Equal(o, parts) && slices.ContainsFunc(o, func(x int8) bool { return slices.Contains(parts, x) }) {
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
