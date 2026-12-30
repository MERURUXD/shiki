// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import (
	"cmp"
	"slices"
)

// Source contains the chapters from one member of a work.
type Source struct {
	Manga int
	// Title is stripped from the start of chapter names and can supply the starting season (see profile.season).
	Title    string
	Chapters []Chapter // Chapters are ordered oldest to newest within the source.
}

// Chapter supplies the name and scanlator for matching. Server chapter numbers may be interpolated; page counts and release or fetch times are not evidence.
type Chapter struct {
	ID        int
	Name      string
	Scanlator string
	// Missing means the source no longer lists the chapter. If the source lists it again as a new upload, this one only becomes
	// another version of that upload; see foldReplaced. Without such a replacement it is matched like any other chapter.
	Missing bool
}

// Ref identifies a concrete version for page positions, bookmarks, downloads, and history. A unified row is only a projection.
type Ref struct{ Manga, Chapter int }

// MatchKind describes a unified row. The UI combines version state only for Same.
type MatchKind uint8

const (
	// Single is a row with one version and no known conflict.
	Single MatchKind = iota
	// Same is a row with multiple versions confidently identified as the same chapter.
	Same
	// Ambiguous is one version in a conflict region; do not aggregate it with neighboring rows.
	Ambiguous
)

// Key identifies a row within a sequence. Unambiguous whole chapters, parts, and volumes
// use structural numbering without a version Ref, so the key can survive a rebuild.
// Other rows use their first version's Ref, including rows such as "推图06" that share a number with a chapter
// and were matched by name: they are not that chapter. Identical keys across sequences do not imply a match.
type Key struct {
	Kind   Kind
	Season int16 // Season and Volume are numbering scopes; an unused scope is zero.
	Volume int16
	Num    Num  // Number aligned to the sequence's first source.
	Part   int8 // Zero for a whole chapter; an unresolved final part (「下 / 后篇」) uses 127, outside the explicit part range.
	Ref    Ref
}

// Entry is one row in a unified sequence.
type Entry struct {
	Key   Key
	Match MatchKind
	// Versions follow source insertion order (preferred source first where present), then each source's own chapter order.
	// Uploads that a source has replaced directly follow their replacement.
	// Single and Ambiguous have one version; Same has at least two.
	Versions []Ref
	// Conflict is zero outside a conflict region. Region IDs start at one in order of first appearance; rows in a region need not be adjacent.
	Conflict int
}

// Sequence contains logical chapters in reading order.
type Sequence struct {
	Members []int // Member manga IDs in source insertion order.
	Scheme  Scheme
	Entries []Entry
	index   map[Ref]int
}

// Unified contains the chapter sequences for one work.
type Unified struct {
	// Sequences starts with the preferred source's sequence, or the sequence of the first source with chapters in insertion order.
	// Each later sequence was started by a source that could not merge into any earlier sequence.
	Sequences []Sequence
	Partial   bool // At least one member was not loaded.
}

// Unify merges sources in deterministic order: preferred first, then by decreasing
// recognized unit count, then by increasing manga ID. Missing members only set Partial.
// Sources without chapters do not create a sequence.
func Unify(primary int, sources []Source, missing []int) Unified {
	ps := make([]*profile, 0, len(sources))
	for _, s := range sources {
		if len(s.Chapters) > 0 {
			ps = append(ps, profileOf(s))
		}
	}
	return unifyProfiles(primary, ps, missing)
}

// SingleEntry summarizes one logical chapter from a single source without
// constructing multi-source alignment structures.
type SingleEntry struct {
	Match    MatchKind
	Versions []Ref
}

// SingleEntries parses one source and returns its logical chapter groups.
// For a single source with chapters, ambiguity and version grouping match
// Unify(s.Manga, []Source{s}, nil). Returns nil when s has no chapters.
func SingleEntries(s Source) []SingleEntry {
	if len(s.Chapters) == 0 {
		return nil
	}
	chs, _, _, _ := parseSource(s, false)
	ls := localsOf(chs)
	total := 0
	for _, l := range ls {
		for _, c := range l.chs {
			total += 1 + len(c.replaced)
		}
	}
	buf := make([]Ref, 0, total)
	out := make([]SingleEntry, len(ls))
	for i, l := range ls {
		start := len(buf)
		for _, c := range l.chs {
			buf = append(buf, c.ref)
			buf = append(buf, c.replaced...)
		}
		vs := buf[start:len(buf):len(buf)]
		m := l.match
		if m != Ambiguous && len(vs) > 1 {
			m = Same
		}
		out[i] = SingleEntry{Match: m, Versions: vs}
	}
	return out
}

// UnifyWithHeads runs Unify and computes per-source chapter headings in a single parse pass per source.
// The returned headings slice parallels sources, with headings[i] matching Heads(sources[i]).
func UnifyWithHeads(primary int, sources []Source, missing []int) (Unified, [][]Heading) {
	ps := make([]*profile, 0, len(sources))
	heads := make([][]Heading, len(sources))
	for i, s := range sources {
		if len(s.Chapters) == 0 {
			heads[i] = []Heading{}
			continue
		}
		chs, scheme, hs, foldedTitle := parseSource(s, true)
		heads[i] = hs
		ps = append(ps, profileFromParsed(s.Manga, foldedTitle, chs, scheme))
	}
	return unifyProfiles(primary, ps, missing), heads
}

func unifyProfiles(primary int, ps []*profile, missing []int) Unified {
	slices.SortFunc(ps, func(a, b *profile) int {
		if (a.manga == primary) != (b.manga == primary) {
			if a.manga == primary {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(len(b.unitAt), len(a.unitAt)); c != 0 {
			return c
		}
		return cmp.Compare(a.manga, b.manga)
	})

	var seqs []*seq
next:
	for _, p := range ps {
		for i, q := range seqs {
			if k, ok := q.compatible(p); ok {
				if c := q.tryMerge(p, k); c != nil {
					seqs[i] = c
					continue next
				}
			}
		}
		q := &seq{scheme: p.scheme, season: p.season}
		q.merge(p, 0)
		seqs = append(seqs, q)
	}

	u := Unified{Partial: len(missing) > 0}
	for _, q := range seqs {
		u.Sequences = append(u.Sequences, q.sequence())
	}
	return u
}

// IndexOf returns the row containing r, or -1 when absent.
func (s Sequence) IndexOf(r Ref) int {
	if i, ok := s.index[r]; ok {
		return i
	}
	return -1
}

// Count returns unique numbered units (whole chapters, or volumes for a volume sequence), grouping parts and conflict rows by number within their scope.
// Other counts remaining rows individually, including fractional chapters, extras, prologues, and unknown entries.
func (s Sequence) Count() (units, other int) {
	unit := unitClass(s.Scheme)
	seen := map[group]bool{}
	for _, e := range s.Entries {
		g := group{class: classOf(e.Key.Kind), ctx: scope{e.Key.Season, e.Key.Volume}, num: e.Key.Num}
		if g.class != unit {
			other++
			continue
		}
		if !seen[g] {
			seen[g] = true
			units++
		}
	}
	return units, other
}

// Coverage measures how much of a sequence a source contains, for the UI's missing-unit count.
// It uses the same unit type as Count and excludes other rows, such as extras, fractional chapters, and entries that only share a chapter's number.
type Coverage struct {
	// In is true if the source belongs to the sequence being measured.
	In bool
	// Units counts reliable numbered units; Has counts those with at least one version from this source.
	Units, Has int
	// Unsure means conflicting units were excluded from both Units and Has.
	Unsure bool
	Scheme Scheme
}

// Missing counts reliable numbered units not represented by the source.
func (c Coverage) Missing() int { return c.Units - c.Has }

// CoverageOf measures manga against the first sequence. It omits an entire numbered
// unit from both counts if any row in that unit is ambiguous, rather than guessing whether it is missing.
func (u Unified) CoverageOf(manga int) Coverage {
	if len(u.Sequences) == 0 {
		return Coverage{}
	}
	s := u.Sequences[0]
	if !slices.Contains(s.Members, manga) {
		return Coverage{}
	}
	c := Coverage{In: true, Scheme: s.Scheme}
	unit := unitClass(s.Scheme)
	has, unsure := map[group]bool{}, map[group]bool{}
	var beside []group // Units with entries that only share the number.
	for _, e := range s.Entries {
		g := group{class: classOf(e.Key.Kind), ctx: scope{e.Key.Season, e.Key.Volume}, num: e.Key.Num}
		if g.class != unit {
			continue
		}
		if e.Match == Ambiguous || e.Conflict != 0 {
			unsure[g] = true
			continue
		}
		if e.Key.Ref != (Ref{}) {
			beside = append(beside, g)
			continue
		}
		has[g] = has[g] || slices.ContainsFunc(e.Versions, func(r Ref) bool { return r.Manga == manga })
	}
	for _, g := range beside {
		if _, ok := has[g]; !ok {
			unsure[g] = true
		}
	}
	c.Unsure = len(unsure) > 0
	for g, ok := range has {
		if unsure[g] {
			continue
		}
		c.Units++
		if ok {
			c.Has++
		}
	}
	return c
}

// seq is a sequence under construction.
type seq struct {
	members []int
	scheme  Scheme
	season  int16 // Starting season of the first source; see profile.season.
	rows    []*row
	regions int // Highest conflict-region ID allocated so far.
}

type row struct {
	kind     Kind
	ctx      scope
	num      Num
	part     int8
	match    MatchKind
	region   int
	versions []Ref
	titles   []string // Subtitles retained as evidence from the row's versions.
	names    []string // The normalized subtitle of each version; "" stands for a chapter with nothing but its number.
	byName   bool     // Matched by name in a group where the number alone was ambiguous. This decides the key only; a later source can still dispute the row.
}

func (r *row) group() group { return group{class: classOf(r.kind), ctx: r.ctx, num: r.num} }

func (r *row) key() Key {
	k := Key{Kind: r.kind}
	if r.group().class != Unknown {
		k.Season, k.Volume, k.Num, k.Part = r.ctx.season, r.ctx.volume, r.num, r.part
	}
	if r.region != 0 || r.byName && !slices.Contains(r.names, "") || r.kind != Regular && r.kind != Part && r.kind != Volume {
		k.Ref = r.versions[0]
	}
	return k
}

// pos orders numbered rows within a gap.
type pos struct {
	ctx  scope
	num  Num
	part int8
}

func (a pos) cmp(b pos) int {
	return cmp.Or(a.ctx.cmp(b.ctx), cmp.Compare(a.num, b.num), cmp.Compare(a.part, b.part))
}

// place keeps existing rows as the backbone. Join and attach locations that advance
// through the backbone act as anchors; free entries go in the gaps between them.
// Strays join or attach where their counterpart is, without becoming anchors.
func (q *seq) place(locals []local, acts []act) []*row {
	n := len(q.rows)
	anchor := make([]bool, n)
	after := make([][]int, n) // Incoming logical chapters attached after existing rows.
	gaps := map[int][]int{}   // Free entries by preceding anchor row; -1 is the initial gap.
	last := -1
	// If two parts attach after the same row with a free entry between them (「10 Part 1、番外、10 Part 2」),
	// move that entry between the attached parts. since marks the start of that segment of the gap; -1 means none.
	since := -1
	for i, a := range acts {
		switch a.how {
		case free:
			gaps[last] = append(gaps[last], i)
			continue
		case join:
			r := q.rows[a.at]
			r.versions = append(r.versions, refs(locals[i].chs)...)
			r.titles = append(r.titles, locals[i].titles...)
			r.names = append(r.names, names(locals[i].chs)...)
			r.match = Same
		case attach:
			if !a.stray && a.at == last && since >= 0 {
				after[last] = append(after[last], gaps[last][since:]...)
				gaps[last] = gaps[last][:since]
			}
			after[a.at] = append(after[a.at], i)
		}
		if a.stray {
			continue
		}
		since = -1
		if a.how == attach && a.at >= last {
			since = len(gaps[a.at])
		}
		if a.at > last {
			anchor[a.at] = true
			last = a.at
		}
	}

	out := make([]*row, 0, n+len(locals))
	emitRow := func(r int) {
		out = append(out, q.rows[r])
		for _, i := range after[r] {
			out = append(out, q.newRows(locals[i], acts[i].region)...)
		}
	}
	emitLocal := func(i int) { out = append(out, q.newRows(locals[i], acts[i].region)...) }
	prev := -1
	for r := 0; r <= n; r++ {
		if r < n && !anchor[r] {
			continue
		}
		gap := gaps[prev]
		interleave(r-prev-1, len(gap),
			func(i int) (pos, bool) { return q.rows[prev+1+i].pos() },
			func(j int) (pos, bool) { return locals[gap[j]].pos() },
			func(i int) { emitRow(prev + 1 + i) },
			func(j int) { emitLocal(gap[j]) })
		if r < n {
			emitRow(r)
		}
		prev = r
	}
	return splitRegions(out)
}

func (r *row) pos() (pos, bool) {
	return pos{r.ctx, r.num, r.part}, r.group().class != Unknown
}

func (l local) pos() (pos, bool) {
	return pos{l.ctx, l.num, l.part}, l.class != Unknown
}

// interleave preserves each side's order and compares the next numbered positions, favoring existing rows on ties.
// Unnumbered entries follow their own side's preceding entry (or are emitted at the start).
func interleave(g, n int, gPos, nPos func(int) (pos, bool), emitG, emitN func(int)) {
	// Emit the unnumbered run starting at k, stopping before the next numbered entry.
	unnumbered := func(k, end int, at func(int) (pos, bool), emit func(int)) int {
		for ; k < end; k++ {
			if _, ok := at(k); ok {
				break
			}
			emit(k)
		}
		return k
	}
	i := unnumbered(0, g, gPos, emitG)
	j := unnumbered(0, n, nPos, emitN)
	for i < g || j < n {
		takeG := j == n
		if i < g && j < n {
			gp, _ := gPos(i)
			np, _ := nPos(j)
			takeG = gp.cmp(np) <= 0
		}
		if takeG {
			emitG(i)
			i = unnumbered(i+1, g, gPos, emitG)
		} else {
			emitN(j)
			j = unnumbered(j+1, n, nPos, emitN)
		}
	}
}

// newRows emits a new logical chapter. In a conflict region, each version gets its own row.
func (q *seq) newRows(l local, region int) []*row {
	base := row{kind: l.kind(), ctx: l.ctx, num: l.num, part: l.part, titles: l.titles}
	if region == 0 && l.match != Ambiguous {
		r := base
		r.match, r.versions, r.names = l.match, refs(l.chs), names(l.chs)
		if len(r.versions) > 1 {
			r.match = Same // A chapter on its own may still have replaced uploads.
		}
		return []*row{&r}
	}
	if region == 0 {
		q.regions++
		region = q.regions
	}
	versions, titles := refs(l.chs), names(l.chs)
	rows := make([]*row, len(versions))
	for i, v := range versions {
		r := base
		r.match, r.region, r.versions, r.names = Ambiguous, region, []Ref{v}, []string{titles[i]}
		rows[i] = &r
	}
	return rows
}

// splitRegions separates previously merged versions in rows that have entered a conflict region.
func splitRegions(rows []*row) []*row {
	if !slices.ContainsFunc(rows, func(r *row) bool { return r.region != 0 && len(r.versions) > 1 }) {
		return rows
	}
	out := make([]*row, 0, len(rows))
	for _, r := range rows {
		if r.region == 0 || len(r.versions) == 1 {
			out = append(out, r)
			continue
		}
		for i, v := range r.versions {
			c := *r
			c.versions, c.names = []Ref{v}, []string{r.names[i]}
			out = append(out, &c)
		}
	}
	return out
}

// refs lists the versions chs stand for, each followed by the uploads it replaced.
func refs(chs []chapter) []Ref {
	out := make([]Ref, 0, len(chs))
	for _, c := range chs {
		out = append(append(out, c.ref), c.replaced...)
	}
	return out
}

// names parallels refs. A replaced upload has the same name as its replacement.
func names(chs []chapter) []string {
	out := make([]string, 0, len(chs))
	for _, c := range chs {
		for range 1 + len(c.replaced) {
			out = append(out, c.title)
		}
	}
	return out
}

// sequence finalizes the rows and renumbers conflict regions by first appearance.
func (q *seq) sequence() Sequence {
	refsCount := 0
	for _, r := range q.rows {
		refsCount += len(r.versions)
	}
	s := Sequence{Members: q.members, Scheme: q.scheme, Entries: make([]Entry, len(q.rows)), index: make(map[Ref]int, refsCount)}
	var ids map[int]int
	for i, r := range q.rows {
		e := Entry{Key: r.key(), Match: r.match, Versions: r.versions}
		if r.region != 0 {
			if ids == nil {
				ids = map[int]int{}
			}
			if _, ok := ids[r.region]; !ok {
				ids[r.region] = len(ids) + 1
			}
			e.Conflict = ids[r.region]
		}
		s.Entries[i] = e
		for _, v := range r.versions {
			s.index[v] = i
		}
	}
	return s
}
