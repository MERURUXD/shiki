// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import "slices"

// anchors is the number of distinct units with agreeing subtitles needed to infer an offset or align
// different starting seasons. The required overlap is capped by the smaller unit count.
const anchors = 3

// exact pairs a numbered group with its part for subtitle matching.
type exact struct {
	group
	part int8
}

type seqIndex struct {
	unitAt map[group]int      // Numbered unit (chapter or volume) to its first row.
	titled map[string][]exact // Subtitle to the numbered rows that carry it.
}

func (q *seq) index() seqIndex {
	x := seqIndex{unitAt: make(map[group]int, len(q.rows)), titled: make(map[string][]exact, len(q.rows))}
	unit := unitClass(q.scheme)
	for i, r := range q.rows {
		g := r.group()
		if g.class != unit {
			continue
		}
		if _, seen := x.unitAt[g]; !seen {
			x.unitAt[g] = i
		}
		for _, t := range r.titles {
			x.titled[t] = append(x.titled[t], exact{g, r.part})
		}
	}
	return x
}

// compatible finds a numbering alignment for trying to merge p into q; k is added to p's numbers.
//  1. Reject different numbering schemes and any opaque source.
//  2. Any subtitle agreement at zero keeps zero. Otherwise, adopt a unique best
//     nonzero offset with at least anchors agreements. Different translations are not contradictory evidence.
//  3. Require at least anchors agreements at the chosen offset if the sources start in different seasons.
//  4. Require at least max(1, min(anchors, units in q, units in p)) shared units. Failing that, apply the same test to units
//     and fractional chapters together, so that a source numbered 1.1, 1.2, 2.1, ... can still align.
//
// Check ordering during a trial merge (see settle and tryMerge): splits, fractional numbers,
// and conflict regions can affect the actual row positions.
func (q *seq) compatible(p *profile) (Num, bool) {
	if q.scheme == Opaque || q.scheme != p.scheme {
		return 0, false
	}
	x := q.index()
	var k Num
	if x.agreements(p, 0) == 0 {
		if off, n := x.offset(p); n >= anchors {
			k = off
		}
	}
	if q.season != p.season && x.agreements(p, k) < anchors {
		return 0, false
	}
	if x.overlap(p, k) >= max(1, min(anchors, len(x.unitAt), len(p.unitAt))) {
		return k, true
	}
	shared, ours, theirs := q.numbered(p, k)
	return k, shared >= max(1, min(anchors, ours, theirs))
}

// numbered counts distinct units and fractional chapters in q and p, and those they share at offset k.
func (q *seq) numbered(p *profile, k Num) (shared, ours, theirs int) {
	unit := unitClass(q.scheme)
	has := map[group]bool{}
	for _, r := range q.rows {
		if g := r.group(); g.class == unit || g.class == Decimal {
			has[g] = true
		}
	}
	seen := map[group]bool{}
	for _, l := range p.locals {
		if g := l.group.shift(k, p.scheme); (g.class == unit || g.class == Decimal) && !seen[g] {
			seen[g] = true
			if has[g] {
				shared++
			}
		}
	}
	return shared, len(has), len(seen)
}

// agreements counts numbered units in p with a matching subtitle at offset k
// on the same part. Matching multiple parts of one unit still counts once.
func (x seqIndex) agreements(p *profile, k Num) int {
	agreed := map[group]bool{}
	unit := unitClass(p.scheme)
	for _, l := range p.locals {
		if l.class != unit {
			continue
		}
		want := exact{l.group.shift(k, p.scheme), l.part}
		if slices.ContainsFunc(l.titles, func(t string) bool { return slices.Contains(x.titled[t], want) }) {
			agreed[l.group] = true
		}
	}
	return len(agreed)
}

// offset finds the nonzero offset with the most subtitle agreements across distinct units. A tie for first yields no offset.
func (x seqIndex) offset(p *profile) (Num, int) {
	type vote struct {
		k Num
		g group
	}
	tally := map[Num]int{}
	voted := map[vote]bool{}
	unit := unitClass(p.scheme)
	for _, l := range p.locals {
		if l.class != unit {
			continue
		}
		for _, t := range l.titles {
			for _, e := range x.titled[t] {
				if k := e.num - l.num; k != 0 && e.ctx == l.ctx && e.part == l.part && !voted[vote{k, l.group}] {
					voted[vote{k, l.group}] = true
					tally[k]++
				}
			}
		}
	}
	best, most, tie := Num(0), 0, false
	for k, n := range tally {
		switch {
		case n > most:
			best, most, tie = k, n, false
		case n == most:
			tie = true
		}
	}
	if tie {
		return 0, 0
	}
	return best, most
}

// overlap counts the numbered units shared at offset k, ignoring their parts.
func (x seqIndex) overlap(p *profile, k Num) int {
	n := 0
	for g := range p.unitAt {
		if _, ok := x.unitAt[g.shift(k, p.scheme)]; ok {
			n++
		}
	}
	return n
}

// tryMerge merges p into a copy of q and rejects it if p's logical chapters would be reordered, apart from a minority of strays (see settle).
// Existing rows keep their order; check the first version of each incoming logical chapter, in first-occurrence order.
func (q *seq) tryMerge(p *profile, k Num) *seq {
	c := q.clone()
	locals, acts, ok := c.merge(p, k)
	if !ok {
		return nil
	}
	at := make(map[Ref]int, len(c.rows))
	for i, r := range c.rows {
		for _, v := range r.versions {
			at[v] = i
		}
	}
	last := -1
	for j, l := range locals {
		if acts[j].stray {
			continue
		}
		i := at[l.chs[0].ref]
		if i < last {
			return nil
		}
		last = i
	}
	return c
}

func (q *seq) clone() *seq {
	c := *q
	c.members = slices.Clone(q.members)
	c.rows = make([]*row, len(q.rows))
	for i, r := range q.rows {
		rc := *r
		rc.versions, rc.titles, rc.names = slices.Clone(r.versions), slices.Clone(r.titles), slices.Clone(r.names)
		c.rows[i] = &rc
	}
	return &c
}

type how uint8

const (
	free   how = iota // Insert new rows into a gap.
	join              // Add versions to an existing row.
	attach            // Add separate rows after at in a conflict region.
)

type act struct {
	how    how
	at     int  // Existing row for join or attach.
	region int  // Conflict region for attach, or for a stray left free.
	stray  bool // Out of order with the rest of its source; see settle.
}

// merge applies k where the numbering scheme permits, matching each incoming group against the existing sequence.
//   - For whole chapters, parts, and volumes, merge matching parts when the part layouts agree.
//     Different layouts (e.g. a whole chapter vs. 10上 / 10下) or existing ambiguity put the group in conflict,
//     apart from whole chapters whose names tell them apart (see splitNames).
//   - Fractional chapters merge only when their number and name agree and the rows are not ambiguous.
//   - Specials, prologues, and unrecognized chapters are placed without merging.
//
// It returns p's logical chapters as matched, with an action for each, or false, leaving the rows unplaced, if the two orders disagree too much.
func (q *seq) merge(p *profile, k Num) ([]local, []act, bool) {
	q.members = append(q.members, p.manga)
	locals := slices.Clone(p.locals)
	for i := range locals {
		locals[i].group = locals[i].group.shift(k, p.scheme)
	}
	rowsOf := make(map[group][]int, len(q.rows))
	for i, r := range q.rows {
		if g := r.group(); g.class != Unknown {
			rowsOf[g] = append(rowsOf[g], i)
		}
	}
	locals = q.splitNames(locals, rowsOf)
	localsOf := make(map[group][]int, len(locals))
	var order []group
	for i, l := range locals {
		if l.class == Unknown {
			continue
		}
		if _, seen := localsOf[l.group]; !seen {
			order = append(order, l.group)
		}
		localsOf[l.group] = append(localsOf[l.group], i)
	}

	acts := make([]act, len(locals))
	for _, g := range order {
		rs, ls := rowsOf[g], localsOf[g]
		switch {
		case len(rs) == 0:
		case slices.ContainsFunc(ls, func(i int) bool { return locals[i].pair > 0 }):
			// The rows matched here are settled for this source, whatever else it lists under the number.
			// Its remaining entries may still correspond to any other row, even one that earlier sources agreed on.
			others := slices.Clone(rs)
			rest := -1
			for _, i := range ls {
				at := locals[i].pair - 1
				if at < 0 {
					rest = i
					continue
				}
				acts[i] = act{how: join, at: at}
				q.rows[at].region, q.rows[at].byName = 0, true
				others = slices.DeleteFunc(others, func(r int) bool { return r == at })
			}
			if rest >= 0 {
				if g.class == Decimal {
					others = nil // Fractional chapters under different names are different chapters.
				}
				acts[rest] = act{how: attach, at: rs[len(rs)-1], region: q.toRegion(others)}
			}
		case g.class == Decimal:
			for _, i := range ls {
				if r, ok := q.sameDecimal(rs, locals[i]); ok {
					acts[i] = act{how: join, at: r}
				}
			}
		case q.conflicts(rs, ls, locals):
			id := q.toRegion(rs)
			for _, i := range ls {
				acts[i] = act{how: attach, at: rs[len(rs)-1], region: id}
			}
		default:
			for _, i := range ls {
				r := slices.IndexFunc(rs, func(r int) bool { return q.rows[r].part == locals[i].part })
				acts[i] = act{how: join, at: rs[r]}
			}
		}
	}
	if !q.settle(locals, acts, rowsOf, localsOf, k) {
		return nil, nil, false
	}
	q.rows = q.place(locals, acts)
	return locals, acts, true
}

// splitNames separates the entries of a source that share a number, such as "第6话" and "推图06", where names can match them to q's rows.
// A name must belong to one entry in the source and one row in q. Other entries of the group stay together, as ambiguous as before.
// Leave split chapters alone: a source's "第10话" may be only the first half when "第10话下" follows.
func (q *seq) splitNames(locals []local, rowsOf map[group][]int) []local {
	var out []local // Allocated at the first split.
	parted := map[group]bool{}
	for _, l := range locals {
		if l.part != 0 {
			parted[l.group] = true
		}
	}
	for i, l := range locals {
		rs := rowsOf[l.group]
		if len(rs) == 0 || len(rs) == 1 && l.match != Ambiguous || l.class == Decimal && l.match != Ambiguous || parted[l.group] ||
			slices.ContainsFunc(rs, func(r int) bool { return q.rows[r].part != 0 }) {
			if out != nil {
				out = append(out, l)
			}
			continue
		}
		// A row may already hold versions under several names. Two entries for one row show that they are not versions after all.
		at, taken := make([]int, len(l.chs)), map[int]int{}
		for j, c := range l.chs {
			at[j] = q.onlyNamed(rs, c.title)
			if at[j] >= 0 && q.disputed(rs, at[j]) {
				at[j] = -1
			}
			taken[at[j]]++
		}
		var pairs []local
		var rest []chapter
		for j, c := range l.chs {
			if at[j] < 0 || taken[at[j]] > 1 {
				rest = append(rest, c)
				continue
			}
			one := l
			one.match, one.chs, one.pair = Single, []chapter{c}, at[j]+1
			pairs = append(pairs, one)
		}
		if len(pairs) == 0 {
			if out != nil {
				out = append(out, l)
			}
			continue
		}
		if out == nil {
			out = append(make([]local, 0, len(locals)+len(pairs)), locals[:i]...)
		}
		// The group is already gathered at its first entry, so follow q's order within it.
		slices.SortFunc(pairs, func(a, b local) int { return a.pair - b.pair })
		out = append(out, pairs...)
		if len(rest) > 0 {
			l.match, l.chs = Ambiguous, rest
			out = append(out, l)
		}
	}
	if out == nil {
		return locals
	}
	return out
}

// disputed reports whether the conflict of row at involves rows of another source among rs.
// Names tell apart what one source lists under a number, but not how two sources that divide it differently correspond.
func (q *seq) disputed(rs []int, at int) bool {
	a := q.rows[at]
	return a.region != 0 && slices.ContainsFunc(rs, func(r int) bool {
		b := q.rows[r]
		return b.region == a.region && b.versions[0].Manga != a.versions[0].Manga
	})
}

// onlyNamed returns the row among rs with a version called name, or -1 if there is none or more than one.
func (q *seq) onlyNamed(rs []int, name string) int {
	at := -1
	for _, r := range rs {
		if slices.Contains(q.rows[r].names, name) {
			if at >= 0 {
				return -1
			}
			at = r
		}
	}
	return at
}

// settle handles matches that run against q's order. Sources often list a few chapters or volumes out of place, which says
// nothing about the rest, so mark those as strays instead of rejecting the source. The matches must mostly agree on order,
// and an inferred offset k needs full agreement because it is weaker evidence than equal numbers.
//   - A stray with the same name as its counterpart still joins it, taking the existing row's position.
//   - Otherwise the number may mean something else. Leave the stray in its own source's position, in conflict with its counterpart.
//
// Where matches cross, names help decide which one is the stray: "人气投票2" listed after "第3话" is less likely to be chapter 2 than
// "第3话" is to be chapter 3. If neither order nor names decide, a match under another name is in conflict even if it is not a stray.
func (q *seq) settle(locals []local, acts []act, rowsOf, localsOf map[group][]int, k Num) bool {
	var placed []int
	for i, a := range acts {
		if a.how != free {
			placed = append(placed, i)
		}
	}
	at := func(i int) int { return acts[i].at }
	if slices.IsSortedFunc(placed, func(a, b int) int { return at(a) - at(b) }) {
		return true
	}
	if k != 0 {
		return false
	}
	named := make(map[int]bool, len(placed))
	for _, i := range placed {
		if sharesName(q.rows[acts[i].at], locals[i]) {
			named[i] = true
		}
	}
	// If most matches agree by name, one that does not is suspect, so keep as many named matches as possible.
	// Otherwise the sources name chapters differently, so keep as many matches as possible and use names only to break ties.
	n := len(placed)
	same, other := n+2, n+1
	if 2*len(named) > n {
		same, other = n+1, 1
	}
	strays, unsure := outOfOrder(placed, at, func(i int) int {
		if named[i] {
			return same
		}
		return other
	})
	if 2*len(strays) >= n {
		return false
	}
	for _, i := range strays {
		acts[i].stray = true
	}
	for _, i := range slices.Concat(strays, unsure) {
		if acts[i].how != join || named[i] {
			continue
		}
		g := locals[i].group
		id := q.toRegion(rowsOf[g])
		for _, j := range localsOf[g] {
			if acts[j].stray {
				acts[j] = act{how: free, region: id, stray: true}
			} else {
				acts[j].how, acts[j].region = attach, id
			}
		}
	}
	return true
}

// outOfOrder keeps a non-decreasing subsequence of at with the greatest total weight, and returns the other items in their original order.
// It also returns the kept items that another subsequence of equal weight would drop. Weights must be positive.
func outOfOrder[T any](items []T, at, weight func(T) int) (out, unsure []T) {
	n, top := len(items), 0
	for _, it := range items {
		top = max(top, at(it))
	}
	// upTo[i] and from[i] are the greatest weights of a subsequence that ends or starts at item i, including it.
	upTo, from := make([]int, n), make([]int, n)
	best := make(prefixMax, top+2)
	total := 0
	for i, it := range items {
		upTo[i] = best.get(at(it)) + weight(it)
		best.set(at(it), upTo[i])
		total = max(total, upTo[i])
	}
	clear(best)
	for i := n - 1; i >= 0; i-- {
		from[i] = best.get(top-at(items[i])) + weight(items[i])
		best.set(top-at(items[i]), from[i])
	}
	// Every best subsequence covers the weights from 0 to total exactly once, so items covering the same weight are alternatives.
	cover := make([]int, 0, n) // Items on some best subsequence.
	for i, it := range items {
		if upTo[i]+from[i]-weight(it) == total {
			cover = append(cover, i)
		}
	}
	kept := make([]bool, n)
	last, need := top, total
	for i := n - 1; i >= 0; i-- {
		if a := at(items[i]); need > 0 && upTo[i] == need && a <= last {
			kept[i] = true
			last, need = a, need-weight(items[i])
		}
	}
	slices.SortStableFunc(cover, func(a, b int) int { return (upTo[a] - weight(items[a])) - (upTo[b] - weight(items[b])) })
	tied := make([]bool, n)
	reach, holder := 0, -1 // The greatest weight covered so far, and the item covering it.
	for _, i := range cover {
		if upTo[i]-weight(items[i]) < reach {
			tied[i], tied[holder] = true, true
		}
		if upTo[i] > reach {
			reach, holder = upTo[i], i
		}
	}
	for i, it := range items {
		switch {
		case !kept[i]:
			out = append(out, it)
		case tied[i]:
			unsure = append(unsure, it)
		}
	}
	return out, unsure
}

// prefixMax is a Fenwick tree for the greatest value set at or below an index.
type prefixMax []int

func (t prefixMax) set(i, v int) {
	for i++; i < len(t); i += i & -i {
		t[i] = max(t[i], v)
	}
}

func (t prefixMax) get(i int) int {
	v := 0
	for i++; i > 0; i -= i & -i {
		v = max(v, t[i])
	}
	return v
}

// sharesName reports whether some version of r and l have the same name apart from the number, including no name at all.
func sharesName(r *row, l local) bool {
	return slices.ContainsFunc(l.chs, func(c chapter) bool { return slices.Contains(r.names, c.title) })
}

// conflicts reports a difference in part layouts, an existing conflict, or ambiguity within the incoming source.
func (q *seq) conflicts(rs, ls []int, locals []local) bool {
	var qp, sp []int8
	for _, r := range rs {
		if q.rows[r].region != 0 {
			return true
		}
		qp = append(qp, q.rows[r].part)
	}
	for _, i := range ls {
		if locals[i].match == Ambiguous {
			return true
		}
		sp = append(sp, locals[i].part)
	}
	slices.Sort(qp)
	slices.Sort(sp)
	return !slices.Equal(qp, sp)
}

// toRegion marks the given rows as ambiguous, reusing the highest existing region ID or allocating one.
func (q *seq) toRegion(rs []int) int {
	id := 0
	for _, r := range rs {
		id = max(id, q.rows[r].region)
	}
	if id == 0 {
		q.regions++
		id = q.regions
	}
	for _, r := range rs {
		q.rows[r].region, q.rows[r].match = id, Ambiguous
	}
	return id
}

// sameDecimal finds a non-conflicting row with the same name among rows of the same fractional group.
func (q *seq) sameDecimal(rs []int, l local) (int, bool) {
	if l.match == Ambiguous {
		return 0, false
	}
	for _, r := range rs {
		if q.rows[r].region == 0 && sharesName(q.rows[r], l) {
			return r, true
		}
	}
	return 0, false
}
