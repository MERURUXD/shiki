// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// All sample works are fictional; chapter names follow conventions used by real sources.

// source builds a source: work IDs 1, 2, 3, ... render as A, B, C, ...; chapter IDs are work ID*1000 + one-based position.
// Text after "|" in a name is the scanlator group. A leading "-" marks a chapter the source no longer lists.
func source(manga int, title string, names ...string) Source {
	s := Source{Manga: manga, Title: title}
	for i, n := range names {
		name, scan, _ := strings.Cut(n, "|")
		name, missing := strings.CutPrefix(name, "-")
		s.Chapters = append(s.Chapters, Chapter{ID: manga*1000 + i + 1, Name: name, Scanlator: scan, Missing: missing})
	}
	return s
}

// numbered formats chapter names for the inclusive range [from, to].
func numbered(format string, from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf(format, i))
	}
	return out
}

func concat(parts ...[]string) []string { return slices.Concat(parts...) }

// render writes one string per row: "=" marks Same, "?n" marks conflict group n, and versions use "source letter:chapter name".
func render(s Sequence, srcs ...Source) []string {
	names := map[Ref]string{}
	for _, src := range srcs {
		for _, c := range src.Chapters {
			mark := ""
			if c.Missing {
				mark = "-"
			}
			names[Ref{src.Manga, c.ID}] = string(rune('A'+src.Manga-1)) + ":" + mark + c.Name
		}
	}
	out := make([]string, len(s.Entries))
	for i, e := range s.Entries {
		var b strings.Builder
		switch e.Match {
		case Same:
			b.WriteString("= ")
		case Ambiguous:
			fmt.Fprintf(&b, "?%d ", e.Conflict)
		}
		for k, v := range e.Versions {
			if k > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(names[v])
		}
		out[i] = b.String()
	}
	return out
}

func renderAll(u Unified, srcs ...Source) [][]string {
	out := make([][]string, len(u.Sequences))
	for i, s := range u.Sequences {
		out[i] = render(s, srcs...)
	}
	return out
}

func members(u Unified) [][]int {
	out := make([][]int, len(u.Sequences))
	for i, s := range u.Sequences {
		out[i] = s.Members
	}
	return out
}

func check(t *testing.T, got, want [][]string) {
	t.Helper()
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("got\n%s\nwant\n%s", show(got), show(want))
	}
}

func show(seqs [][]string) string {
	var b strings.Builder
	for i, s := range seqs {
		fmt.Fprintf(&b, "  sequence %d:\n", i)
		for _, e := range s {
			fmt.Fprintf(&b, "    %s\n", e)
		}
	}
	return b.String()
}

// matches counts sequence rows by match state.
func matches(s Sequence) (single, same, ambiguous int) {
	for _, e := range s.Entries {
		switch e.Match {
		case Single:
			single++
		case Same:
			same++
		case Ambiguous:
			ambiguous++
		}
	}
	return
}

// 1. With continuous numbering and different update rates, match every chapter the slower source has.
func TestDifferentSpeedsMerge(t *testing.T) {
	a := source(1, "白饭喵喵", numbered("第%d话", 1, 10)...)
	b := source(2, "白饭喵喵", numbered("Ch.%d", 1, 30)...)
	for _, primary := range []int{1, 2} {
		u := Unify(primary, []Source{a, b}, nil)
		if len(u.Sequences) != 1 {
			t.Fatalf("preferred member %d: got %d sequences; want 1\n%s", primary, len(u.Sequences), show(renderAll(u, a, b)))
		}
		s := u.Sequences[0]
		if single, same, amb := matches(s); len(s.Entries) != 30 || same != 10 || single != 20 || amb != 0 {
			t.Errorf("preferred member %d: got %d rows (%d Same, %d Single, %d Ambiguous); want 30 rows and 10 Same", primary, len(s.Entries), same, single, amb)
		}
		for i, e := range s.Entries {
			if e.Key.Kind != Regular || e.Key.Num != Num(i+1)*1000 {
				t.Errorf("preferred member %d: row %d is %+v; want chapter %d", primary, i, e.Key, i+1)
			}
		}
		if units, other := s.Count(); units != 30 || other != 0 {
			t.Errorf("preferred member %d: count %d chapters and %d others; want 30 chapters and 0 others", primary, units, other)
		}
		if s.Members[0] != primary {
			t.Errorf("preferred member %d: members %v; preferred member should come first", primary, s.Members)
		}
	}
	// The preferred source's version comes first within a row.
	if got := render(Unify(2, []Source{a, b}, nil).Sequences[0], a, b)[0]; got != "= B:Ch.1 A:第1话" {
		t.Errorf("unexpected first row with B preferred: %q", got)
	}
}

// 2. Fill an internal gap from another source without reordering chapters.
func TestMidGapIsFilled(t *testing.T) {
	a := source(1, "白饭喵喵", concat(numbered("第%d话", 13, 14), numbered("第%d话", 17, 18))...)
	b := source(2, "白饭喵喵", numbered("第%d話", 13, 18)...)
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第13话 B:第13話",
		"= A:第14话 B:第14話",
		"B:第15話",
		"B:第16話",
		"= A:第17话 B:第17話",
		"= A:第18话 B:第18話",
	}})
}

// 3. Recognize different spellings of Chapter 10 as the same chapter.
func TestFormatVariantsMerge(t *testing.T) {
	for _, v := range []string{
		"第010话", "第10話", "Chapter 10", "Ch.10", "#10", "10话", "第十話", "第１０话",
		"【第10话】出航", "Vol.2 Ch.10 - Setting Sail", "第3卷 第10话", "10", "10 - 出航",
		"Episode 10", "ch10", "第 10 回",
	} {
		a := source(1, "灯塔之歌", "第9话", "第10话", "第11话")
		b := source(2, "灯塔之歌", "Ch.9", v, "Ch.11")
		check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
			"= A:第9话 B:Ch.9",
			"= A:第10话 B:" + v,
			"= A:第11话 B:Ch.11",
		}})
	}
	// Chinese numerals greater than 100.
	a := source(1, "灯塔之歌", "第101话", "第102话", "第103话")
	b := source(2, "灯塔之歌", "第一百零一话", "第一百零二话", "第一百零三话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第101话 B:第一百零一话",
		"= A:第102话 B:第一百零二话",
		"= A:第103话 B:第一百零三话",
	}})
}

// 4. Different scanlators can supply versions of one chapter within a source (as on MangaDex) or across sources. There is no page count to compare.
func TestScanlatorVersions(t *testing.T) {
	a := source(1, "白饭喵喵",
		"Ch.1 - 出门|灯塔汉化", "Ch.1 - 出发|夜航组",
		"Ch.2 - 雨天|灯塔汉化", "Ch.2|夜航组",
		"Ch.3|灯塔汉化")
	b := source(2, "白饭喵喵", "第1话", "第2话", "第3话", "第4话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:Ch.1 - 出门 A:Ch.1 - 出发 B:第1话",
		"= A:Ch.2 - 雨天 A:Ch.2 B:第2话",
		"= A:Ch.3 B:第3话",
		"B:第4话",
	}})
}

// On MangaDex, one group can omit the volume that another group names. Even at a volume boundary, this is not evidence of a numbering reset.
func TestUnmarkedVolumeAtBoundaryIsContinuous(t *testing.T) {
	a := source(1, "白饭喵喵", "Vol.1 Ch.9 - 雨天|灯塔汉化", "Ch.10|夜航组", "Vol.2 Ch.10 - 晴天|灯塔汉化", "Vol.2 Ch.11|灯塔汉化")
	b := source(2, "白饭喵喵", "第9话", "第10话", "第11话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:Vol.1 Ch.9 - 雨天 B:第9话",
		"= A:Ch.10 A:Vol.2 Ch.10 - 晴天 B:第10话",
		"= A:Vol.2 Ch.11 B:第11话",
	}})
}

// 12. When a source repeats a chapter number and the scanlator matches or is missing from both entries, the entries may be reuploads or parts. Keep the ambiguous entries separate.
func TestSameScanlatorDuplicatesAreAmbiguous(t *testing.T) {
	a := source(1, "白饭喵喵", "第1话|灯塔汉化", "第2话|灯塔汉化", "第2话 修正版|灯塔汉化", "第3话", "第3话", "第4话|灯塔汉化")
	b := source(2, "白饭喵喵", "第1话", "第2话", "第3话", "第4话")
	check(t, renderAll(Unify(1, []Source{a}, nil), a), [][]string{{
		"A:第1话",
		"?1 A:第2话",
		"?1 A:第2话 修正版",
		"?2 A:第3话",
		"?2 A:第3话",
		"A:第4话",
	}})
	// The other source's chapter joins the one with the same name. Between two of that name, its counterpart is unknown and it joins the conflict group.
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话",
		"= A:第2话 B:第2话",
		"?1 A:第2话 修正版",
		"?2 A:第3话",
		"?2 A:第3话",
		"?2 B:第3话",
		"= A:第4话 B:第4话",
	}})
}

// A source that uploads its chapters again lists the new ones and drops the old. The old ones are versions of the new, not repeated numbers.
func TestReplacedUploadsJoinTheirReplacement(t *testing.T) {
	b := source(2, "白饭喵喵", "第01話", "第02話", "第03話")
	want := [][]string{{
		"= A:第1话 A:-第1话 B:第01話",
		"= A:第2话 A:-第2话 B:第02話",
		"= A:第3话 A:-第3话 B:第03話",
	}}
	for name, a := range map[string]Source{
		"without labels":   source(1, "白饭喵喵", "-第1话", "第1话", "-第2话", "第2话", "-第3话", "第3话"),
		"new first":        source(1, "白饭喵喵", "第1话", "-第1话", "第2话", "-第2话", "第3话", "-第3话"),
		"old positions":    source(1, "白饭喵喵", "第1话", "第2话", "-第1话", "第3话", "-第2话", "-第3话"),
		"apart":            source(1, "白饭喵喵", "-第1话", "-第2话", "-第3话", "第1话", "第2话", "第3话"),
		"same label":       source(1, "白饭喵喵", "-第1话|灯塔汉化", "第1话|灯塔汉化", "-第2话|灯塔汉化", "第2话|灯塔汉化", "-第3话|灯塔汉化", "第3话|灯塔汉化"),
		"label added":      source(1, "白饭喵喵", "-第1话", "第1话|灯塔汉化", "-第2话", "第2话|灯塔汉化", "-第3话", "第3话|灯塔汉化"),
		"label since gone": source(1, "白饭喵喵", "-第1话|灯塔汉化", "第1话", "-第2话|灯塔汉化", "第2话", "-第3话|灯塔汉化", "第3话"),
	} {
		t.Run(name, func(t *testing.T) {
			check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), want)
			// Same result when the source joins an existing sequence rather than starting it.
			u := Unify(2, []Source{a, b}, nil)
			if _, same, _ := matches(u.Sequences[0]); len(u.Sequences) != 1 || same != 3 || len(u.Sequences[0].Entries) != 3 {
				t.Errorf("joining an existing sequence:\n%s", show(renderAll(u, a, b)))
			}
		})
	}
}

func TestReplacedUploads(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    []string
		want []string
	}{
		{"uploaded twice", []string{"-第1话", "-第1话", "第1话"}, []string{"= A:第1话 A:-第1话 A:-第1话"}},
		{"withdrawn", []string{"第1话", "-第2话", "第3话"}, []string{"A:第1话", "A:-第2话", "A:第3话"}},
		{"another name", []string{"第1话", "-第2话 雨天", "第2话 晴天"}, []string{"A:第1话", "?1 A:-第2话 雨天", "?1 A:第2话 晴天"}},
		{"version of its own label", []string{"-第1话|甲组", "第1话|甲组", "第1话|乙组"}, []string{"= A:第1话 A:-第1话 A:第1话"}},
		{"named extra", []string{"第1话", "-番外 雨天", "番外 雨天"}, []string{"A:第1话", "= A:番外 雨天 A:-番外 雨天"}},
		{"bare extra", []string{"第1话", "-番外", "番外"}, []string{"A:第1话", "A:-番外", "A:番外"}},
		{"split chapter", []string{"-第1话上", "-第1话下", "第1话上", "第1话下"}, []string{"= A:第1话上 A:-第1话上", "= A:第1话下 A:-第1话下"}},
		// Two listed chapters may belong to different seasons, so the old one could be either.
		{"unmarked reset", []string{"第1话", "-第2话", "第2话", "第1话", "第2话"}, []string{"?1 A:第1话", "?1 A:第1话", "?2 A:-第2话", "?2 A:第2话", "?2 A:第2话"}},
		// The old position of season 1's chapter now falls in season 2.
		{"moved into the next season", []string{"第1话", "第2话", "第二季 第1话", "-第2话", "第二季 第2话"}, []string{"A:第1话", "= A:第2话 A:-第2话", "A:第二季 第1话", "A:第二季 第2话"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := source(1, "白饭喵喵", tc.a...)
			check(t, renderAll(Unify(1, []Source{a}, nil), a), [][]string{tc.want})
		})
	}
}

// When the sources divide a chapter differently, every upload stays visible as its own row.
func TestReplacedUploadInConflict(t *testing.T) {
	a := source(1, "白饭喵喵", "第1话", "-第2话", "第2话", "第3话")
	b := source(2, "白饭喵喵", "第1话", "第2话上", "第2话下", "第3话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话",
		"?1 A:第2话",
		"?1 A:-第2话",
		"?1 B:第2话上",
		"?1 B:第2话下",
		"= A:第3话 B:第3话",
	}})
}

// Folding must not shift the headings, which parallel the source's own list.
func TestHeadsOfReplacedUploads(t *testing.T) {
	a := source(1, "白饭喵喵", "-第1话上", "-第1话下", "第1话上", "第1话下", "第2话 雨天")
	hs := Heads(a)
	for i, want := range []Heading{
		{Kind: Part, Num: 1000, Part: 1},
		{Kind: Part, Num: 1000, Part: 2},
		{Kind: Part, Num: 1000, Part: 1},
		{Kind: Part, Num: 1000, Part: 2},
		{Kind: Regular, Num: 2000, Rest: "雨天"},
	} {
		if hs[i] != want {
			t.Errorf("heading %d = %+v; want %+v", i, hs[i], want)
		}
	}
	if _, heads := UnifyWithHeads(1, []Source{a}, nil); !slices.Equal(heads[0], hs) {
		t.Errorf("UnifyWithHeads = %+v; want %+v", heads[0], hs)
	}
}

// A source may list other entries under a chapter's number. Names tell them apart, and only the chapter itself keeps the numbering key.
func TestSameNumberPairsByName(t *testing.T) {
	a := source(1, "白饭喵喵", "第1话", "第2话", "推图02", "第3话", "推图03", "第4话", "人气投票4", "第5话")
	b := source(2, "白饭喵喵", "第01話", "推圖02", "第02話", "第03話", "第3话机翻", "第04話", "第05話")
	u := Unify(1, []Source{a, b}, nil)
	check(t, renderAll(u, a, b), [][]string{{
		"= A:第1话 B:第01話",
		"= A:第2话 B:第02話",
		"= A:推图02 B:推圖02",
		"= A:第3话 B:第03話",
		"?1 A:推图03",
		"?1 B:第3话机翻",
		"= A:第4话 B:第04話",
		"?2 A:人气投票4",
		"= A:第5话 B:第05話",
	}})
	es := u.Sequences[0].Entries
	if got, want := es[1].Key, (Key{Kind: Regular, Num: 2000}); got != want {
		t.Errorf("chapter key = %+v; want %+v", got, want)
	}
	if es[2].Key.Ref == (Ref{}) {
		t.Error("推图02 has the key of chapter 2")
	}
	// 推图02 is neither a chapter of its own nor a reason to doubt chapter 2.
	if units, _ := u.Sequences[0].Count(); units != 5 {
		t.Errorf("counted %d chapters; want 5", units)
	}
	if c := u.CoverageOf(2); c.Units != 3 || c.Has != 3 || !c.Unsure {
		t.Errorf("coverage = %+v; want 3 of 3 with chapters 3 and 4 unsure", c)
	}
}

// Names settle only what one source lists under a number. They must be unique on both sides, and leave conflicts between sources alone.
func TestSameNumberStaysAmbiguousWithoutUniqueName(t *testing.T) {
	// A's scanlator labels made its two entries versions of one row, but B lists both without labels.
	a := source(1, "白饭喵喵", "第1话|连载", "第2话|连载", "同人集02|同人", "第3话|连载")
	b := source(2, "白饭喵喵", "第1话", "第2话", "同人集02", "第3话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话",
		"?1 A:第2话",
		"?1 A:同人集02",
		"?1 B:第2话",
		"?1 B:同人集02",
		"= A:第3话 B:第3话",
	}})
	// C has the same name as B, but how either relates to A's halves is still unknown.
	a = source(1, "白饭喵喵", "第1话", "第2话 白饭 其一", "第2话 白饭 其二", "第3话")
	b = source(2, "白饭喵喵", "第1话", "第2话", "第3话")
	c := source(3, "白饭喵喵", "第1话", "第2话", "第3话")
	check(t, renderAll(Unify(1, []Source{a, b, c}, nil), a, b, c), [][]string{{
		"= A:第1话 B:第1话 C:第1话",
		"?1 A:第2话 白饭 其一",
		"?1 A:第2话 白饭 其二",
		"?1 B:第2话",
		"?1 C:第2话",
		"= A:第3话 B:第3话 C:第3话",
	}})
	// Split chapters are matched as a whole: a bare number beside 下 may be only the first half.
	a = source(1, "白饭喵喵", "第1话", "第2话", "第2话 下", "第3话")
	b = source(2, "白饭喵喵", "第1话", "第2话", "推图02", "第3话")
	for _, e := range Unify(1, []Source{a, b}, nil).Sequences[0].Entries {
		if e.Key.Num == 2000 && e.Match != Ambiguous {
			t.Errorf("chapter 2 = %+v; want every row ambiguous", e)
		}
	}
}

// Two sources agreeing by name does not settle a chapter for a third that divides or repeats it.
func TestSameNumberMatchCanBeDisputedLater(t *testing.T) {
	a := source(1, "白饭喵喵", "第1话", "第2话", "推图02", "第3话")
	b := source(2, "白饭喵喵", "第1话", "第2话", "推图02", "第3话")
	for name, c := range map[string]Source{
		"split":    source(3, "白饭喵喵", "第1话", "第2话上", "第2话下", "第3话"),
		"repeated": source(3, "白饭喵喵", "第1话", "第2话", "第2话", "第3话"),
		"renamed":  source(3, "白饭喵喵", "第1话", "第2话机翻", "推图02", "第3话"),
	} {
		u := Unify(1, []Source{a, b, c}, nil)
		for _, e := range u.Sequences[0].Entries {
			if e.Key.Num == 2000 && e.Match != Ambiguous && !slices.Contains(e.Versions, Ref{3, 3003}) {
				t.Errorf("%s: %+v is settled without source 3\n%s", name, e, show(renderAll(u, a, b, c)))
			}
		}
	}
	// A third source with nothing but the chapter leaves the other row alone.
	c := source(3, "白饭喵喵", "第1话", "第2话", "第3话")
	check(t, renderAll(Unify(1, []Source{a, b, c}, nil), a, b, c), [][]string{{
		"= A:第1话 B:第1话 C:第1话",
		"= A:第2话 B:第2话 C:第2话",
		"= A:推图02 B:推图02",
		"= A:第3话 B:第3话 C:第3话",
	}})
}

// 5a. Fractional chapters merge only when both number and name match, including when neither has a subtitle. Different subtitles, or a subtitle on one side only, leave separate rows.
func TestDecimalsNeedEqualName(t *testing.T) {
	a := source(1, "灯塔之歌", "第10话", "第10.5话 海边的约定", "第11话", "第11.5话", "第12话")
	b := source(2, "灯塔之歌", "Ch.10", "Ch.10.5 - 海边的约定", "Ch.11", "Ch.11.5", "Ch.12")
	c := source(3, "灯塔之歌", "第10话", "第10.5话 山中小屋", "第11话", "第12话")
	check(t, renderAll(Unify(1, []Source{a, b, c}, nil), a, b, c), [][]string{{
		"= A:第10话 B:Ch.10 C:第10话",
		"= A:第10.5话 海边的约定 B:Ch.10.5 - 海边的约定",
		"C:第10.5话 山中小屋",
		"= A:第11话 B:Ch.11 C:第11话",
		"= A:第11.5话 B:Ch.11.5",
		"= A:第12话 B:Ch.12 C:第12话",
	}})

	// Script does not matter, and a subtitle shared by several chapters still counts as the same name.
	a = source(1, "灯塔之歌", "第1话", "第1.5话 海边的约定", "第2话", "第2.5话 休息", "第3话", "第3.5话 休息", "第4话", "第4.5话")
	b = source(2, "燈塔之歌", "第01話", "第1.5話 海邊的約定", "第02話", "第2.5話 休息", "第03話", "第3.5話 休息", "第04話", "第4.5話 後日談")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第01話",
		"= A:第1.5话 海边的约定 B:第1.5話 海邊的約定",
		"= A:第2话 B:第02話",
		"= A:第2.5话 休息 B:第2.5話 休息",
		"= A:第3话 B:第03話",
		"= A:第3.5话 休息 B:第3.5話 休息",
		"= A:第4话 B:第04話",
		"A:第4.5话",
		"B:第4.5話 後日談",
	}})
}

// Fractional chapters keep part-like suffixes as subtitle text so distinct parts do not collapse to an empty name and merge across sources.
func TestDecimalPartSuffixesStaySeparate(t *testing.T) {
	for _, tc := range []struct {
		name string
		want Heading
	}{
		{"第10.5话 上", Heading{Decimal, 10500, 0, "上"}},
		{"第10.5话 下", Heading{Decimal, 10500, 0, "下"}},
		{"Ch. 10.5 Part 1", Heading{Decimal, 10500, 0, "Part 1"}},
		{"Ch. 10.5 Part 2", Heading{Decimal, 10500, 0, "Part 2"}},
		{"第10.5话(1)", Heading{Decimal, 10500, 0, "(1)"}},
		{"第10.5话(2)", Heading{Decimal, 10500, 0, "(2)"}},
		{"第10.5-1话", Heading{Decimal, 10500, 0, "1"}},
		{"第10.5-2话", Heading{Decimal, 10500, 0, "2"}},
		{"Ch. 10.5-1", Heading{Decimal, 10500, 0, "1"}},
		{"Ch. 10.5-2", Heading{Decimal, 10500, 0, "2"}},
		{"10.5-1", Heading{Decimal, 10500, 0, "1"}},
		{"10.5-2", Heading{Decimal, 10500, 0, "2"}},
		{"第10.5话 番外", Heading{Special, 0, 0, "第10.5话"}},
		{"第10.5-1话 番外", Heading{Special, 0, 0, "第10.5-1话"}},
		{"Ch. 10.5-1 番外", Heading{Special, 0, 0, "Ch. 10.5-1"}},
		{"10.5-1 番外", Heading{Special, 0, 0, "10.5-1"}},
	} {
		if got := Head("", tc.name); got != tc.want {
			t.Errorf("Head(%q) = %+v; want %+v", tc.name, got, tc.want)
		}
	}

	// Distinct part suffixes on the same decimal chapter stay separate across sources.
	for _, tc := range []struct {
		name   string
		a, b   string
		wantAB []string
	}{
		{
			name:   "Chinese upper/lower",
			a:      "第10.5话 上",
			b:      "第10.5话 下",
			wantAB: []string{"= A:第10话 B:第10话", "A:第10.5话 上", "B:第10.5话 下", "= A:第11话 B:第11话"},
		},
		{
			name:   "English Part 1/Part 2",
			a:      "Ch. 10.5 Part 1",
			b:      "Ch. 10.5 Part 2",
			wantAB: []string{"= A:第10话 B:第10话", "A:Ch. 10.5 Part 1", "B:Ch. 10.5 Part 2", "= A:第11话 B:第11话"},
		},
		{
			name:   "Bracketed (1)/(2)",
			a:      "第10.5话(1)",
			b:      "第10.5话(2)",
			wantAB: []string{"= A:第10话 B:第10话", "A:第10.5话(1)", "B:第10.5话(2)", "= A:第11话 B:第11话"},
		},
		{
			name:   "Chinese hyphenated -1/-2",
			a:      "第10.5-1话",
			b:      "第10.5-2话",
			wantAB: []string{"= A:第10话 B:第10话", "A:第10.5-1话", "B:第10.5-2话", "= A:第11话 B:第11话"},
		},
		{
			name:   "English hyphenated -1/-2",
			a:      "Ch. 10.5-1",
			b:      "Ch. 10.5-2",
			wantAB: []string{"= A:第10话 B:第10话", "A:Ch. 10.5-1", "B:Ch. 10.5-2", "= A:第11话 B:第11话"},
		},
		{
			name:   "Bare hyphenated -1/-2",
			a:      "10.5-1",
			b:      "10.5-2",
			wantAB: []string{"= A:第10话 B:第10话", "A:10.5-1", "B:10.5-2", "= A:第11话 B:第11话"},
		},
	} {
		t.Run("distinct/"+tc.name, func(t *testing.T) {
			a := source(1, "灯塔之歌", "第10话", tc.a, "第11话")
			b := source(2, "灯塔之歌", "第10话", tc.b, "第11话")
			check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{tc.wantAB})
		})
	}

	// Identical part suffixes on the same decimal chapter still merge as Same across sources.
	for _, tc := range []struct {
		name string
		a, b string
	}{
		{"Chinese script variant", "第10.5话 上", "第10.5話 上"},
		{"English Part 1", "Ch. 10.5 Part 1", "Ch. 10.5 Part 1"},
		{"Bracketed (1)", "第10.5话(1)", "第10.5話(1)"},
		{"Chinese hyphenated -1", "第10.5-1话", "第10.5-1話"},
		{"English hyphenated -1", "Ch. 10.5-1", "Ch. 10.5-1"},
		{"Bare hyphenated -1", "10.5-1", "10.5-1"},
	} {
		t.Run("same/"+tc.name, func(t *testing.T) {
			a := source(1, "灯塔之歌", "第10话", tc.a, "第11话")
			b := source(2, "燈塔之歌", "第10話", tc.b, "第11話")
			check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
				"= A:第10话 B:第10話",
				"= A:" + tc.a + " B:" + tc.b,
				"= A:第11话 B:第11話",
			}})
		})
	}
}

// 5b. Prologues, extras and notices never merge across sources. Keep source order, including unnumbered "最终话", whose chapter number is unknown.
// "第0话" is explicitly Chapter 0; two sources that number it can merge it.
func TestProloguesAndSpecialsNeverMerge(t *testing.T) {
	a := source(1, "白饭喵喵", "序章", "第1话", "第2话", "番外 夏日祭", "第3话", "新年特别篇", "第4话", "最终话")
	b := source(2, "白饭喵喵", "Prologue", "Ch.1", "Ch.2", "Extra", "Ch.3", "Omake", "Ch.4", "休刊公告", "单行本附录")
	u := Unify(1, []Source{a, b}, nil)
	check(t, renderAll(u, a, b), [][]string{{
		"A:序章",
		"B:Prologue",
		"= A:第1话 B:Ch.1",
		"= A:第2话 B:Ch.2",
		"A:番外 夏日祭",
		"B:Extra",
		"= A:第3话 B:Ch.3",
		"A:新年特别篇",
		"B:Omake",
		"= A:第4话 B:Ch.4",
		"A:最终话",
		"B:休刊公告",
		"B:单行本附录",
	}})
	if units, other := u.Sequences[0].Count(); units != 4 || other != 9 {
		t.Errorf("count %d chapters and %d others; want 4 chapters and 9 others", units, other)
	}
	kinds := map[string]Kind{"A:序章": Prologue, "B:Extra": Special, "A:最终话": Unknown, "B:休刊公告": Special}
	for i, line := range render(u.Sequences[0], a, b) {
		if want, ok := kinds[line]; ok && u.Sequences[0].Entries[i].Key.Kind != want {
			t.Errorf("%s was classified as %d; want %d", line, u.Sequences[0].Entries[i].Key.Kind, want)
		}
	}

	c := source(3, "白饭喵喵", "楔子", "第0话", "第1话", "第2话")
	d := source(4, "白饭喵喵", "第0话 预告", "Chapter 1 - Prologue", "Chapter 2 - 出发")
	check(t, renderAll(Unify(3, []Source{c, d}, nil), c, d), [][]string{{
		"C:楔子",
		"= C:第0话 D:第0话 预告",
		"= C:第1话 D:Chapter 1 - Prologue",
		"= C:第2话 D:Chapter 2 - 出发",
	}})
}

// 6. A whole chapter and its upper/lower halves are separate rows in one conflict group. Equivalent two-part labels (上 / 下, 前后篇,
// 10-1 / 10-2, (1) / (2)) match part by part; a two-part split conflicts with a three-part split.
func TestWholeVersusParts(t *testing.T) {
	whole := source(1, "灯塔之歌", "第9话", "第10话", "第11话")
	halves := source(2, "灯塔之歌", "第9话", "第10话上", "第10话下", "第11话")
	u := Unify(1, []Source{whole, halves}, nil)
	check(t, renderAll(u, whole, halves), [][]string{{
		"= A:第9话 B:第9话",
		"?1 A:第10话",
		"?1 B:第10话上",
		"?1 B:第10话下",
		"= A:第11话 B:第11话",
	}})
	if units, other := u.Sequences[0].Count(); units != 3 || other != 0 {
		t.Errorf("conflict region counts %d chapters and %d others; want 3 chapters and 0 others", units, other)
	}

	for _, pair := range [][2]string{
		{"第10话 前篇", "第10话 后篇"},
		{"第10-1话", "第10-2话"},
		{"第10话(1)", "第10话(2)"},
		{"Chapter 10 Part 1", "Chapter 10 Part 2"},
		{"10上", "10下"},
	} {
		other := source(3, "灯塔之歌", "第9话", pair[0], pair[1], "第11话")
		check(t, renderAll(Unify(2, []Source{halves, other}, nil), halves, other), [][]string{{
			"= B:第9话 C:第9话",
			"= B:第10话上 C:" + pair[0],
			"= B:第10话下 C:" + pair[1],
			"= B:第11话 C:第11话",
		}})
	}

	thirds := source(3, "灯塔之歌", "第9话", "第10话 上", "第10话 中", "第10话 下", "第11话")
	check(t, renderAll(Unify(2, []Source{halves, thirds}, nil), halves, thirds), [][]string{{
		"= B:第9话 C:第9话",
		"?1 B:第10话上",
		"?1 B:第10话下",
		"?1 C:第10话 上",
		"?1 C:第10话 中",
		"?1 C:第10话 下",
		"= B:第11话 C:第11话",
	}})
}

// A lone "下" means the last part without giving its number. Put it and an explicit "上" in the same conflict group, not the same row.
func TestLoneFinalPartStaysApart(t *testing.T) {
	upper := source(1, "灯塔之歌", "第9话", "第10话上", "第11话")
	lower := source(2, "灯塔之歌", "第9话", "第10话下", "第11话")
	check(t, renderAll(Unify(1, []Source{upper, lower}, nil), upper, lower), [][]string{{
		"= A:第9话 B:第9话",
		"?1 A:第10话上",
		"?1 B:第10话下",
		"= A:第11话 B:第11话",
	}})
	// A lone "下" can match a lone "后篇": both mark the final part.
	other := source(3, "灯塔之歌", "第9话", "第10话 后篇", "第11话")
	check(t, renderAll(Unify(2, []Source{lower, other}, nil), lower, other), [][]string{{
		"= B:第9话 C:第9话",
		"= B:第10话下 C:第10话 后篇",
		"= B:第11话 C:第11话",
	}})
}

// "10-1" and "10-2" are split parts even without "第" or "话"; they conflict with another source's whole chapter.
func TestBareHyphenatedParts(t *testing.T) {
	whole := source(1, "灯塔之歌", "第9话", "第10话", "第11话")
	bare := source(2, "灯塔之歌", "9", "10-1|甲组", "10-2|乙组", "11")
	check(t, renderAll(Unify(1, []Source{whole, bare}, nil), whole, bare), [][]string{{
		"= A:第9话 B:9",
		"?1 A:第10话",
		"?1 B:10-1",
		"?1 B:10-2",
		"= A:第11话 B:11",
	}})
}

// Detect season numbering resets even when every chapter is split; same-numbered parts in different seasons are not versions of each other.
func TestSplitOnlySeasonResetIsPerVolume(t *testing.T) {
	split := source(1, "灯塔之歌", "S1 E1 Part 1|甲组", "S1 E1 Part 2|甲组", "S2 E1 Part 1|乙组", "S2 E1 Part 2|乙组")
	u := Unify(1, []Source{split}, nil)
	if len(u.Sequences) != 1 || u.Sequences[0].Scheme != PerVolume {
		t.Fatalf("want one season-based sequence; got %d\n%s", len(u.Sequences), show(renderAll(u, split)))
	}
	if got := len(u.Sequences[0].Entries); got != 4 {
		t.Errorf("want 4 rows (two parts for each of two seasons); got %d\n%s", got, show(renderAll(u, split)))
	}
	for _, e := range u.Sequences[0].Entries {
		if e.Match != Single {
			t.Errorf("same-numbered parts from different seasons were treated as one chapter: %v\n%s", e, show(renderAll(u, split)))
		}
	}
}

// Parts listed in the opposite order are strays: they still pair up, in the first source's order.
func TestReversedPartsFollowFirstSource(t *testing.T) {
	forward := source(1, "灯塔之歌", "Ch.9", "Ch.10 Part 1", "Ch.10 Part 2", "Ch.11")
	reversed := source(2, "灯塔之歌", "Ch.9", "Ch.10 Part 2", "Ch.10 Part 1", "Ch.11")
	check(t, renderAll(Unify(1, []Source{forward, reversed}, nil), forward, reversed), [][]string{{
		"= A:Ch.9 B:Ch.9",
		"= A:Ch.10 Part 1 B:Ch.10 Part 1",
		"= A:Ch.10 Part 2 B:Ch.10 Part 2",
		"= A:Ch.11 B:Ch.11",
	}})
}

// Subtitle evidence counts whole chapters. Three subtitles on one split chapter still give only one match, not enough to merge a season-2-only source.
func TestSplitSubtitlesCountOnce(t *testing.T) {
	parts := []string{"第1话 上 归来", "第1话 中 旧灯塔", "第1话 下 潮声", "第2话", "第3话"}
	whole := source(1, "灯塔之歌", parts...)
	second := source(2, "灯塔之歌 第二季", parts...)
	u := Unify(1, []Source{whole, second}, nil)
	if got := members(u); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("members %v; want [[1] [2]]\n%s", got, show(renderAll(u, whole, second)))
	}
}

// Detect both season and volume resets. Same-numbered chapters from different volumes are not treated as versions.
func TestVolumeResetWithinSeasons(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 Vol.1 Ch.1|甲组", "S1 Vol.2 Ch.1|乙组", "S2 Vol.1 Ch.1|丙组", "S2 Vol.2 Ch.1|丁组")
	u := Unify(1, []Source{src}, nil)
	if len(u.Sequences) != 1 || len(u.Sequences[0].Entries) != 4 {
		t.Fatalf("want one sequence with 4 rows\n%s", show(renderAll(u, src)))
	}
	if units, _ := u.Sequences[0].Count(); units != 4 {
		t.Errorf("count %d chapters; want 4", units)
	}
	for _, e := range u.Sequences[0].Entries {
		if e.Match != Single {
			t.Errorf("same-numbered chapters from different volumes were treated as one chapter: %+v\n%s", e, show(renderAll(u, src)))
		}
	}
}

// Collected editions can restart at Volume 1 each season; equal volume numbers in different seasons are not versions.
func TestVolumesResetBySeason(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 Vol.1|甲组", "S1 Vol.2|甲组", "S2 Vol.1|乙组", "S2 Vol.2|乙组")
	u := Unify(1, []Source{src}, nil)
	if len(u.Sequences) != 1 || u.Sequences[0].Scheme != Volumes {
		t.Fatalf("want one volume sequence\n%s", show(renderAll(u, src)))
	}
	if units, _ := u.Sequences[0].Count(); units != 4 {
		t.Errorf("count %d volumes; want 4\n%s", units, show(renderAll(u, src)))
	}
}

// Keep an extra between two parts even after the parts enter a conflict group.
func TestAttachedPartsKeepInterveningChapter(t *testing.T) {
	whole := source(1, "灯塔之歌", "Ch.9", "Ch.10", "Ch.11")
	split := source(2, "灯塔之歌", "Ch.9", "Ch.10 Part 1", "番外 灯塔守", "Ch.10 Part 2", "Ch.11")
	check(t, renderAll(Unify(1, []Source{whole, split}, nil), whole, split), [][]string{{
		"= A:Ch.9 B:Ch.9",
		"?1 A:Ch.10",
		"?1 B:Ch.10 Part 1",
		"B:番外 灯塔守",
		"?1 B:Ch.10 Part 2",
		"= A:Ch.11 B:Ch.11",
	}})
}

// A fractional chapter listed out of place joins its counterpart, whether or not the chapters around it conflict.
func TestStrayDecimalJoins(t *testing.T) {
	a := source(1, "灯塔之歌", "Ch.1", "Ch.1.5 - 灯塔守", "Ch.2", "Ch.3")
	b := source(2, "灯塔之歌", "Ch.1", "Ch.2", "Ch.1.5 - 灯塔守", "Ch.3")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:Ch.1 B:Ch.1",
		"= A:Ch.1.5 - 灯塔守 B:Ch.1.5 - 灯塔守",
		"= A:Ch.2 B:Ch.2",
		"= A:Ch.3 B:Ch.3",
	}})

	a = source(1, "灯塔之歌", "Ch.9", "Ch.10", "Ch.10.5 灯塔守", "Ch.11")
	b = source(2, "灯塔之歌", "Ch.9", "Ch.10.5 灯塔守", "Ch.10 Part 1", "Ch.10 Part 2", "Ch.11")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:Ch.9 B:Ch.9",
		"?1 A:Ch.10",
		"?1 B:Ch.10 Part 1",
		"?1 B:Ch.10 Part 2",
		"= A:Ch.10.5 灯塔守 B:Ch.10.5 灯塔守",
		"= A:Ch.11 B:Ch.11",
	}})
}

// Detect numbering resets when one season splits its chapters and another keeps them whole.
func TestSeasonResetAcrossSplitLayouts(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 E1 Part 1", "S1 E1 Part 2", "S2 E1")
	u := Unify(1, []Source{src}, nil)
	if units, _ := u.Sequences[0].Count(); u.Sequences[0].Scheme != PerVolume || units != 2 {
		t.Errorf("numbering plan %d, count %d chapters; want season-based with 2 chapters\n%s", u.Sequences[0].Scheme, units, show(renderAll(u, src)))
	}
}

// Apply the inferred offset to chapter numbers only; occasional volumes in a serial still match by their original numbers.
func TestOffsetLeavesVolumesAlone(t *testing.T) {
	a := source(1, "灯塔之歌", "Vol.1", "Ch.101 - 出航", "Ch.102 - 雾中信号", "Ch.103 - 旧灯塔")
	b := source(2, "灯塔之歌 第二季", "Vol.1", "Ch.1 - 出航", "Ch.2 - 雾中信号", "Ch.3 - 旧灯塔")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:Vol.1 B:Vol.1",
		"= A:Ch.101 - 出航 B:Ch.1 - 出航",
		"= A:Ch.102 - 雾中信号 B:Ch.2 - 雾中信号",
		"= A:Ch.103 - 旧灯塔 B:Ch.3 - 旧灯塔",
	}})
}

// Use the first chapter marker, not a later chapter reference in the subtitle such as "第1话的后续".
func TestLeadingChapterMarkerWins(t *testing.T) {
	src := source(1, "灯塔之歌", "Ch.1|甲组", "Ch.2 - 第1话的后续|乙组", "Ch.3|甲组")
	u := Unify(1, []Source{src}, nil)
	if units, _ := u.Sequences[0].Count(); units != 3 {
		t.Errorf("count %d chapters; want 3\n%s", units, show(renderAll(u, src)))
	}
}

// Recognize parenthesized 上 / 下 followed directly by a subtitle as split markers, not two versions of a whole chapter.
func TestBracketedPartBeforeSubtitle(t *testing.T) {
	src := source(1, "灯塔之歌", "第9话", "第10话（上）出航|甲组", "第10话（下）返航|乙组", "第11话")
	u := Unify(1, []Source{src}, nil)
	for _, e := range u.Sequences[0].Entries {
		if e.Match != Single {
			t.Fatalf("the first and second halves merged into one row\n%s", show(renderAll(u, src)))
		}
	}
	if e := u.Sequences[0].Entries[1]; e.Key.Kind != Part {
		t.Errorf("unexpected interpretation of chapter 10 (first half): %d", e.Key.Kind)
	}
}

// When both season and volume reset, do not carry the last volume into an unmarked chapter at the start of the new season.
func TestVolumeInheritanceResetsEachSeason(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 Vol.1 Ch.1|甲组", "S1 Vol.2 Ch.1|甲组", "S2 Ch.1|甲组", "S2 Vol.2 Ch.1|乙组")
	u := Unify(1, []Source{src}, nil)
	if units, _ := u.Sequences[0].Count(); units != 4 {
		t.Errorf("count %d chapters; want 4\n%s", units, show(renderAll(u, src)))
	}
}

// Even if most names in a source are unrecognized, explicit season labels still distinguish equal chapter numbers.
func TestOpaqueKeepsSeasons(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 E1|甲组", "海边", "灯塔", "S2 E1|乙组", "归来")
	u := Unify(1, []Source{src}, nil)
	for _, e := range u.Sequences[0].Entries {
		if e.Match == Same {
			t.Fatalf("same-numbered chapters from different seasons were treated as one chapter\n%s", show(renderAll(u, src)))
		}
	}
}

// Treat nonadjacent, same-numbered entries as ambiguous rather than alternate translations. Adjacent versions still group normally.
func TestScatteredDuplicatesAreAmbiguous(t *testing.T) {
	src := source(1, "灯塔之歌", "第1话|甲组", "第2话|甲组", "第1话|乙组", "第3话|甲组", "第3话|乙组")
	u := Unify(1, []Source{src}, nil)
	var got []MatchKind
	for _, e := range u.Sequences[0].Entries {
		got = append(got, e.Match)
	}
	if want := []MatchKind{Ambiguous, Ambiguous, Single, Same}; !slices.Equal(got, want) {
		t.Errorf("got %v，want %v\n%s", got, want, show(renderAll(u, src)))
	}
}

// Some sources list all chapters under one label, then all under the next. Repeated names are then versions of one chapter,
// placed where the longest run has them.
func TestLabelRunsAreVersions(t *testing.T) {
	a := source(1, "灯塔之歌",
		"第3话|甲组", "第4话|甲组", "第5话|甲组",
		"第1话|乙组", "第2话|乙组", "第3话|乙组", "第4话|乙组", "番外 灯塔守|乙组", "第5话|乙组", "第6话|乙组")
	b := source(2, "灯塔之歌", numbered("Ch.%d", 1, 6)...)
	u := Unify(1, []Source{a, b}, nil)
	check(t, renderAll(u, a, b), [][]string{{
		"= A:第1话 B:Ch.1",
		"= A:第2话 B:Ch.2",
		"= A:第3话 A:第3话 B:Ch.3",
		"= A:第4话 A:第4话 B:Ch.4",
		"A:番外 灯塔守",
		"= A:第5话 A:第5话 B:Ch.5",
		"= A:第6话 B:Ch.6",
	}})
	if got, want := u.Sequences[0].Entries[2].Versions[0], (Ref{1, 1006}); got != want {
		t.Errorf("first version of chapter 3 is %v; want %v from the longest run", got, want)
	}
}

// Whichever chapters the shorter run holds, the longer run decides the order and the preferred versions.
func TestLabelRunKeepsLongestRunOrder(t *testing.T) {
	for set := 1; set < 1<<6-1; set++ {
		var names []string
		for n := range 6 {
			if set&(1<<n) != 0 {
				names = append(names, fmt.Sprintf("第%d话|甲组", n+1))
			}
		}
		early := len(names)
		names = append(names, numbered("第%d话|乙组", 1, 6)...)
		src := source(1, "灯塔之歌", names...)
		u := Unify(1, []Source{src}, nil)
		var got []Ref
		for _, e := range u.Sequences[0].Entries {
			got = append(got, e.Versions[0])
		}
		var want []Ref
		for n := range 6 {
			want = append(want, Ref{1, 1001 + early + n})
		}
		if !slices.Equal(got, want) {
			t.Errorf("early run of %v: first versions %v; want %v\n%s", names[:early], got, want, show(renderAll(u, src)))
		}
	}
}

// Chapters without a label form a run too, in either position.
func TestUnlabelledRunIsVersion(t *testing.T) {
	b := source(2, "灯塔之歌", numbered("Ch.%d", 1, 4)...)
	want := [][]string{{
		"= A:第1话 B:Ch.1",
		"= A:第2话 A:第2话 B:Ch.2",
		"= A:第3话 A:第3话 B:Ch.3",
		"= A:第4话 B:Ch.4",
	}}
	for name, a := range map[string]Source{
		"longer":  source(1, "灯塔之歌", "第2话|甲组", "第3话|甲组", "第1话", "第2话", "第3话", "第4话"),
		"shorter": source(1, "灯塔之歌", "第2话", "第3话", "第1话|甲组", "第2话|甲组", "第3话|甲组", "第4话|甲组"),
	} {
		u := Unify(1, []Source{a, b}, nil)
		check(t, renderAll(u, a, b), want)
		if got, want := u.Sequences[0].Entries[1].Versions[0], (Ref{1, 1004}); got != want {
			t.Errorf("%s: first version of chapter 2 is %v; want %v from the longest run", name, got, want)
		}
	}
}

// Label runs are not enough when only the chapter where they meet repeats without a label, the names differ, or the chapter is split.
func TestLabelRunsStayAmbiguousWithoutEvidence(t *testing.T) {
	for name, src := range map[string]Source{
		"meeting runs": source(1, "灯塔之歌", "第1话|甲组", "第2话|甲组", "第2话", "第3话"),
		"same label":   source(1, "灯塔之歌", "第2话", "第1话", "第2话", "第3话"),
		"other name":   source(1, "灯塔之歌", "第2话 出航|甲组", "第1话|乙组", "第2话 归来|乙组", "第3话|乙组"),
		"split":        source(1, "灯塔之歌", "第2话|甲组", "第2话 下|甲组", "第1话|乙组", "第2话|乙组", "第3话|乙组"),
	} {
		for _, e := range Unify(1, []Source{src}, nil).Sequences[0].Entries {
			if e.Key.Num == 2000 && e.Match == Same {
				t.Errorf("%s: chapter 2 was merged: %+v", name, e)
			}
		}
	}
}

// When two scanlators in one source split a chapter differently, their same-numbered parts are not interchangeable versions.
func TestMixedSplitLayoutsInOneSource(t *testing.T) {
	src := source(1, "灯塔之歌", "Ch.9|甲组", "Ch.10 Part 1|甲组", "Ch.10 Part 1|乙组", "Ch.10 Part 2|甲组", "Ch.10 Part 2|乙组", "Ch.10 Part 3|乙组", "Ch.11|甲组")
	u := Unify(1, []Source{src}, nil)
	for _, e := range u.Sequences[0].Entries {
		if e.Match == Same {
			t.Fatalf("parts split differently were treated as versions of the same chapter\n%s", show(renderAll(u, src)))
		}
	}
	// Equivalent splits still match as versions.
	same := source(2, "灯塔之歌", "Ch.10 Part 1|甲组", "Ch.10 Part 1|乙组", "Ch.10 Part 2|甲组", "Ch.10 Part 2|乙组")
	for _, e := range Unify(2, []Source{same}, nil).Sequences[0].Entries {
		if e.Match != Same {
			t.Errorf("parts split the same way did not merge: %+v", e)
		}
	}
}

// Detect a season reset even when only fractional numbers repeat; Chapter 1.5 in two seasons is not the same chapter.
func TestDecimalRepeatsMarkSeasonReset(t *testing.T) {
	src := source(1, "灯塔之歌", "S1 E1|甲组", "S1 E1.5 出航|甲组", "S2 E1.5 返航|乙组", "S2 E2|乙组")
	u := Unify(1, []Source{src}, nil)
	for _, e := range u.Sequences[0].Entries {
		if e.Match == Same {
			t.Fatalf("chapter 1.5 from two seasons merged into one row\n%s", show(renderAll(u, src)))
		}
	}
}

// 7. Per-season numbering and work-wide numbering stay in separate sequences. Sources using the same season numbering can still merge.
func TestPerSeasonNumberingStaysApart(t *testing.T) {
	continuous := source(1, "灯塔之歌", numbered("第%d话", 1, 16)...)
	perSeason := source(2, "灯塔之歌", concat(numbered("第%d话", 1, 12), numbered("第二季 第%d话", 1, 4))...)
	english := source(3, "灯塔之歌", concat(numbered("Season 1 Chapter %d", 1, 12), numbered("Season 2 Chapter %d", 1, 4))...)
	short := source(4, "灯塔之歌", concat(numbered("S1 E%d", 1, 12), numbered("S2 E%d", 1, 3))...)
	u := Unify(1, []Source{continuous, perSeason, english, short}, nil)
	if got := members(u); !slices.EqualFunc(got, [][]int{{1}, {2, 3, 4}}, slices.Equal) {
		t.Fatalf("members %v; want [[1] [2 3 4]]\n%s", got, show(renderAll(u, continuous, perSeason, english, short)))
	}
	if u.Sequences[0].Scheme != Continuous || u.Sequences[1].Scheme != PerVolume {
		t.Errorf("unexpected numbering plans: %d, %d", u.Sequences[0].Scheme, u.Sequences[1].Scheme)
	}
	got := render(u.Sequences[1], continuous, perSeason, english, short)
	if len(got) != 16 || got[12] != "= B:第二季 第1话 C:Season 2 Chapter 1 D:S2 E1" || got[0] != "= B:第1话 C:Season 1 Chapter 1 D:S1 E1" {
		t.Errorf("unexpected sequence with per-season numbering:\n%s", strings.Join(got, "\n"))
	}
	if units, _ := u.Sequences[1].Count(); units != 16 {
		t.Errorf("per-season sequence counts %d chapters; want 16", units)
	}

	// A source starting at S2 E1 does not share Chapter 1 with the continuous source unless subtitles establish a match.
	s2 := source(5, "灯塔之歌", numbered("S2 E%d", 1, 4)...)
	if got := members(Unify(1, []Source{continuous, s2}, nil)); !slices.EqualFunc(got, [][]int{{1}, {5}}, slices.Equal) {
		t.Errorf("source has only season 2: members %v; want [[1] [5]]", got)
	}
}

// 8. Infer one offset: B numbers continuously into Season 2 at 101, while A starts that season at Chapter 1.
func TestWholeSeriesOffset(t *testing.T) {
	subtitles := []string{"归来", "旧灯塔", "雾中信号", "潮汐表", "最后的守夜人"}
	withTitles := func(format string, from int) []string {
		var out []string
		for i, s := range subtitles {
			out = append(out, fmt.Sprintf(format, from+i, s))
		}
		return out
	}
	b := source(2, "灯塔之歌", concat([]string{"第99话 告别", "第100话 第一季完"}, withTitles("第%d话 %s", 101))...)

	// At least three subtitles match at +100 and none at zero, so infer the offset and merge.
	a := source(1, "灯塔之歌 第二季", withTitles("第%d话 %s", 1)...)
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"B:第99话 告别",
		"B:第100话 第一季完",
		"= A:第1话 归来 B:第101话 归来",
		"= A:第2话 旧灯塔 B:第102话 旧灯塔",
		"= A:第3话 雾中信号 B:第103话 雾中信号",
		"= A:第4话 潮汐表 B:第104话 潮汐表",
		"= A:第5话 最后的守夜人 B:第105话 最后的守夜人",
	}})
	// The inferred offset does not depend on which source is preferred.
	if got := members(Unify(2, []Source{a, b}, nil)); !slices.EqualFunc(got, [][]int{{2, 1}}, slices.Equal) {
		t.Errorf("B preferred: members %v; want [[2 1]]", got)
	}

	// Two matching subtitles are insufficient. A explicitly says Season 2, so keep the sources separate.
	two := source(1, "灯塔之歌 第二季", "第1话 归来", "第2话 旧灯塔", "第3话", "第4话", "第5话")
	if got := members(Unify(1, []Source{two, b}, nil)); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("two subtitle clues: members %v; want [[1] [2]]", got)
	}

	// Neither source has subtitles to establish an offset.
	bare := source(2, "灯塔之歌", numbered("第%d话", 99, 105)...)
	noTitles := source(1, "灯塔之歌 第二季", numbered("第%d话", 1, 5)...)
	if got := members(Unify(1, []Source{noTitles, bare}, nil)); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("no subtitles, A indicates season 2: members %v; want [[1] [2]]", got)
	}
	// Without season labels, B starting at 101 still leaves no overlapping numbers, so do not merge.
	onlyS2 := source(2, "灯塔之歌", numbered("第%d话", 101, 105)...)
	plain := source(1, "灯塔之歌", numbered("第%d话", 1, 5)...)
	if got := members(Unify(1, []Source{plain, onlyS2}, nil)); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("no subtitles and no overlapping chapter numbers: members %v; want [[1] [2]]", got)
	}
	// Known limitation: no season or subtitle evidence and B starts at Chapter 1. This is indistinguishable from different update rates,
	// so merge at zero offset (A Chapter 1 matches B Chapter 1). Keep this limitation visible in the test.
	full := source(2, "灯塔之歌", numbered("第%d话", 1, 105)...)
	u := Unify(1, []Source{plain, full}, nil)
	if got := members(u); !slices.EqualFunc(got, [][]int{{1, 2}}, slices.Equal) || u.Sequences[0].Entries[0].Match != Same {
		t.Errorf("no season clues: members %v; want a zero-offset merge into [[1 2]]", got)
	}
}

// 9. Collected volumes and serial chapters are separate sequences. Collected editions match and count by volume.
func TestVolumesStayApartFromSerial(t *testing.T) {
	serial := source(1, "白饭喵喵", numbered("第%d话", 1, 20)...)
	tankobon := source(2, "白饭喵喵", numbered("第%d卷", 1, 4)...)
	english := source(3, "白饭喵喵", concat(numbered("Vol.%d", 1, 3), []string{"Vol.3 Extra"})...)
	u := Unify(1, []Source{serial, tankobon, english}, nil)
	if got := members(u); !slices.EqualFunc(got, [][]int{{1}, {2, 3}}, slices.Equal) {
		t.Fatalf("members %v; want [[1] [2 3]]", got)
	}
	check(t, [][]string{render(u.Sequences[1], serial, tankobon, english)}, [][]string{{
		"= B:第1卷 C:Vol.1",
		"= B:第2卷 C:Vol.2",
		"= B:第3卷 C:Vol.3",
		"C:Vol.3 Extra",
		"B:第4卷",
	}})
	if units, other := u.Sequences[1].Count(); u.Sequences[1].Scheme != Volumes || units != 4 || other != 1 {
		t.Errorf("volume sequence plan %d, count %d volumes and %d others; want 4 volumes and 1 other", u.Sequences[1].Scheme, units, other)
	}
}

// 10. Without chapter content, same-numbered remakes still merge at zero offset; different subtitles alone do not prevent it.
func TestRemakeMergesByNumber(t *testing.T) {
	original := source(1, "灯塔之歌", "第1话 灯塔", "第2话 少年", "第3话 风暴")
	remake := source(2, "灯塔之歌（重制版）", "第1话 新的开始", "第2话 重逢", "第3话 风暴前夜")
	u := Unify(1, []Source{original, remake}, nil)
	if single, same, _ := matches(u.Sequences[0]); len(u.Sequences) != 1 || same != 3 || single != 0 {
		t.Errorf("unexpected remake sequence:\n%s", show(renderAll(u, original, remake)))
	}
}

// 11. Keep unrecognized names in source order. Give a source its own sequence if most names are unrecognized.
func TestUnparseableNamesKeepOrder(t *testing.T) {
	opaque := source(1, "雨夜书店", "勇者归来", "第?话", "雨夜", "★★★", "终章之后")
	mixed := source(2, "雨夜书店", "第1话", "雨夜", "第2话", "第??话", "第3话")
	other := source(3, "雨夜书店", "Ch.1", "Ch.2", "Ch.3")
	u := Unify(1, []Source{opaque, mixed, other}, nil)
	check(t, renderAll(u, opaque, mixed, other), [][]string{
		{"A:勇者归来", "A:第?话", "A:雨夜", "A:★★★", "A:终章之后"},
		{"= B:第1话 C:Ch.1", "B:雨夜", "= B:第2话 C:Ch.2", "B:第??话", "= B:第3话 C:Ch.3"},
	})
	if u.Sequences[0].Scheme != Opaque {
		t.Errorf("unparseable source uses numbering plan %d; want Opaque", u.Sequences[0].Scheme)
	}
}

// 13. Strip the work title before parsing so its digits cannot become a chapter number.
func TestTitleDigitsAreNotChapterNumbers(t *testing.T) {
	a := source(1, "2001夜物语", "2001夜物语 1", "2001夜物语 2", "2001夜物语 3")
	b := source(2, "2001夜物语", "2001 夜物语 第1话", "2001 夜物语 第2话", "2001 夜物语 第3话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:2001夜物语 1 B:2001 夜物语 第1话",
		"= A:2001夜物语 2 B:2001 夜物语 第2话",
		"= A:2001夜物语 3 B:2001 夜物语 第3话",
	}})
}

// A few chapters or volumes listed out of place do not keep the rest of the source apart; rows follow the first source.
func TestStraysDoNotBlockMerge(t *testing.T) {
	a := source(1, "灯塔之歌", concat(numbered("第%d卷", 1, 2), numbered("第%d话", 1, 6))...)
	b := source(2, "灯塔之歌", "第01話", "第02話", "第04話", "番外 雨夜", "第03話", "第05話", "第06話", "第01卷", "第02卷")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1卷 B:第01卷",
		"= A:第2卷 B:第02卷",
		"= A:第1话 B:第01話",
		"= A:第2话 B:第02話",
		"B:番外 雨夜",
		"= A:第3话 B:第03話",
		"= A:第4话 B:第04話",
		"= A:第5话 B:第05話",
		"= A:第6话 B:第06話",
	}})
}

// A stray under another name may only share the number by accident. Keep it where its source lists it, in conflict with its counterpart.
func TestStrayUnderAnotherNameConflicts(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 6)...)
	b := source(2, "灯塔之歌", "第1话", "人气投票5", "第2话", "第3话", "第4话", "第6话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话",
		"?1 B:人气投票5",
		"= A:第2话 B:第2话",
		"= A:第3话 B:第3话",
		"= A:第4话 B:第4话",
		"?1 A:第5话",
		"= A:第6话 B:第6话",
	}})
}

// When a chapter and an entry under another name cross, the entry is the stray even if dropping either one leaves as many matches,
// or if several such entries cross one chapter.
func TestNamesDecideWhichMatchIsStray(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 6)...)
	b := source(2, "灯塔之歌", "第1话", "第3话", "人气投票2", "第4话", "第5话", "第6话")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话",
		"?1 A:第2话",
		"= A:第3话 B:第3话",
		"?1 B:人气投票2",
		"= A:第4话 B:第4话",
		"= A:第5话 B:第5话",
		"= A:第6话 B:第6话",
	}})
	c := source(3, "灯塔之歌", "第1话", "第4话", "人气投票2", "人气投票3", "第5话", "第6话")
	check(t, renderAll(Unify(1, []Source{a, c}, nil), a, c), [][]string{{
		"= A:第1话 C:第1话",
		"?1 A:第2话",
		"?2 A:第3话",
		"= A:第4话 C:第4话",
		"?1 C:人气投票2",
		"?2 C:人气投票3",
		"= A:第5话 C:第5话",
		"= A:第6话 C:第6话",
	}})
}

// If the sources name every chapter differently, names cannot tell which of two crossing matches is wrong, so neither is trusted.
// One misplaced entry that does agree by name must not outweigh the rest.
func TestCrossingWithoutNameEvidence(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 5)...)
	b := source(2, "灯塔之歌", "第1话 出航", "第3话 旧灯塔", "人气投票2", "第4话 潮汐表", "第5话 守夜人")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1话 B:第1话 出航",
		"?1 B:第3话 旧灯塔",
		"?2 A:第2话",
		"?2 B:人气投票2",
		"?1 A:第3话",
		"= A:第4话 B:第4话 潮汐表",
		"= A:第5话 B:第5话 守夜人",
	}})
	c := source(3, "灯塔之歌", concat([]string{"第0.5话"}, numbered("第%d话", 1, 5))...)
	d := source(4, "灯塔之歌", "第1话 出航", "第2话 雾中信号", "第3话 旧灯塔", "第4话 潮汐表", "第5话 守夜人", "第0.5话")
	u := Unify(3, []Source{c, d}, nil)
	if single, same, amb := matches(u.Sequences[0]); len(u.Sequences) != 1 || same != 6 || single != 0 || amb != 0 {
		t.Errorf("want 6 merged rows\n%s", show(renderAll(u, c, d)))
	}
}

// Sources whose orders mostly disagree stay apart, as do sources aligned by an inferred offset that disagree at all.
func TestCrossingOrderStaysApart(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 6)...)
	b := source(2, "灯塔之歌", "第4话", "第5话", "第6话", "第1话", "第2话", "第3话")
	if got := members(Unify(1, []Source{a, b}, nil)); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("members %v; want [[1] [2]]", got)
	}
	a = source(1, "灯塔之歌", "第11话 出航", "第12话 雾中信号", "第13话 旧灯塔", "第14话 潮汐表", "第15话 守夜人")
	b = source(2, "灯塔之歌", "第1话 出航", "第2话 雾中信号", "第4话 潮汐表", "第3话 旧灯塔", "第5话 守夜人")
	if got := members(Unify(1, []Source{a, b}, nil)); !slices.EqualFunc(got, [][]int{{1}, {2}}, slices.Equal) {
		t.Errorf("offset members %v; want [[1] [2]]", got)
	}
}

// A number that counts volumes or copies is not a chapter number, so it neither conflicts with that chapter nor crosses it.
func TestCountsAreNotChapterNumbers(t *testing.T) {
	a := source(1, "灯塔之歌", concat([]string{"100万部突破", "第1卷"}, numbered("第%d话", 1, 3), []string{"01卷附录", "5周年纪念"}, numbered("第%d话", 4, 5))...)
	b := source(2, "燈塔之歌", concat([]string{"第01卷"}, numbered("第%02d話", 1, 4), []string{"100萬部突破", "第05話", "1卷附錄"})...)
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"A:100万部突破",
		"= A:第1卷 B:第01卷",
		"= A:第1话 B:第01話",
		"= A:第2话 B:第02話",
		"= A:第3话 B:第03話",
		"A:01卷附录",
		"A:5周年纪念",
		"= A:第4话 B:第04話",
		"B:100萬部突破",
		"= A:第5话 B:第05話",
		"B:1卷附錄",
	}})
	for name, want := range map[string]label{
		"12卷末附录":    {kind: Regular, num: 12 * whole, title: "卷末附录"},
		"3万圣节":      {kind: Regular, num: 3 * whole, title: "万圣节"},
		"第12话 卷末附录": {kind: Regular, num: 12 * whole, title: "卷末附录"},
	} {
		if got := parse("", name); got != want {
			t.Errorf("parse(%q) = %+v; want %+v", name, got, want)
		}
	}
}

// Merge only with at least min(3, the shorter source's whole-chapter count) overlapping whole chapters.
func TestOverlapThreshold(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 10)...)
	for _, c := range []struct {
		from, to int
		merged   bool
	}{
		{11, 20, false}, // No overlap.
		{10, 20, false}, // One overlapping chapter.
		{8, 20, true},   // Three overlapping chapters.
		{1, 2, true},    // Both chapters in the shorter source overlap.
	} {
		b := source(2, "灯塔之歌", numbered("Ch.%d", c.from, c.to)...)
		if got := len(Unify(1, []Source{a, b}, nil).Sequences) == 1; got != c.merged {
			t.Errorf("B covers chapters %d–%d: merged %v; want %v", c.from, c.to, got, c.merged)
		}
	}
}

// Sources that number every chapter as a fraction have no whole chapters to overlap; their fractions align them instead.
func TestFractionOnlySourcesMerge(t *testing.T) {
	a := source(1, "灯塔之歌", "第1.1话", "第1.2话", "第2.1话", "第2.2话")
	b := source(2, "灯塔之歌", "第01話", "第1.2話", "第2.1話", "第2.2話", "第3.1話")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"B:第01話",
		"A:第1.1话",
		"= A:第1.2话 B:第1.2話",
		"= A:第2.1话 B:第2.1話",
		"= A:第2.2话 B:第2.2話",
		"B:第3.1話",
	}})
	c := source(3, "灯塔之歌", "第2.2话", "第3.1话", "第3.2话", "第4.1话")
	if got := members(Unify(1, []Source{a, c}, nil)); !slices.EqualFunc(got, [][]int{{1}, {3}}, slices.Equal) {
		t.Errorf("one shared fraction: members %v; want [[1] [3]]", got)
	}
}

// Merging is not transitive: in insertion order, add each source to the first compatible sequence without revisiting earlier merges.
func TestMergeIsNotTransitive(t *testing.T) {
	a := source(1, "灯塔之歌", numbered("第%d话", 1, 10)...)
	b := source(2, "灯塔之歌", numbered("第%d话", 15, 30)...)
	c := source(3, "灯塔之歌", numbered("第%d话", 8, 20)...)
	// Start with preferred A, then B (16 chapters), then C (13). B does not overlap A, so it starts a new sequence.
	// C overlaps A at Chapters 8–10 and joins A. C also matches B, but that does not merge the two existing sequences.
	u := Unify(1, []Source{a, b, c}, nil)
	if got := members(u); !slices.EqualFunc(got, [][]int{{1, 3}, {2}}, slices.Equal) {
		t.Errorf("members %v; want [[1 3] [2]]", got)
	}
}

// 14. Reordering the source inputs must not change the result.
func TestMemberOrderDoesNotMatter(t *testing.T) {
	srcs := []Source{
		source(1, "灯塔之歌", concat([]string{"序章"}, numbered("第%d话", 1, 12), []string{"番外"})...),
		source(2, "灯塔之歌", concat(numbered("Ch.%d", 1, 9), []string{"Ch.9.5 - 灯塔日常"}, numbered("Ch.%d", 10, 20))...),
		source(3, "灯塔之歌", concat(numbered("第%d话", 1, 9), []string{"第10话上", "第10话下"}, numbered("第%d话", 11, 15))...),
		source(4, "灯塔之歌", numbered("第%d卷", 1, 3)...),
		source(5, "灯塔之歌", "雨夜", "勇者归来"),
	}
	want := Unify(1, srcs, nil)
	for perm := range permutations(len(srcs)) {
		shuffled := make([]Source, len(srcs))
		for i, p := range perm {
			shuffled[i] = srcs[p]
		}
		if got := Unify(1, shuffled, nil); !equalUnified(got, want) {
			t.Fatalf("order %v changed the result:\n%s\nwant\n%s", perm, show(renderAll(got, srcs...)), show(renderAll(want, srcs...)))
		}
	}
}

func permutations(n int) func(func([]int) bool) {
	return func(yield func([]int) bool) {
		p := make([]int, n)
		for i := range p {
			p[i] = i
		}
		var rec func(k int) bool
		rec = func(k int) bool {
			if k == n {
				return yield(slices.Clone(p))
			}
			for i := k; i < n; i++ {
				p[k], p[i] = p[i], p[k]
				if !rec(k + 1) {
					return false
				}
				p[k], p[i] = p[i], p[k]
			}
			return true
		}
		rec(0)
	}
}

func equalUnified(a, b Unified) bool {
	return a.Partial == b.Partial && slices.EqualFunc(a.Sequences, b.Sequences, func(x, y Sequence) bool {
		return x.Scheme == y.Scheme && slices.Equal(x.Members, y.Members) && slices.EqualFunc(x.Entries, y.Entries, func(e, f Entry) bool {
			return e.Key == f.Key && e.Match == f.Match && e.Conflict == f.Conflict && slices.Equal(e.Versions, f.Versions)
		})
	})
}

// 15. Mark the result Partial when members are unavailable, but still merge the loaded sources.
func TestMissingMemberOnlySetsPartial(t *testing.T) {
	a := source(1, "白饭喵喵", numbered("第%d话", 1, 10)...)
	b := source(2, "白饭喵喵", numbered("Ch.%d", 1, 30)...)
	c := source(3, "白饭喵喵", numbered("第%d卷", 1, 3)...)
	full := Unify(1, []Source{a, c}, nil)
	partial := Unify(1, []Source{a, c}, []int{2})
	if full.Partial || !partial.Partial {
		t.Errorf("Partial: all loaded %v, missing one %v", full.Partial, partial.Partial)
	}
	partial.Partial = false
	if !equalUnified(full, partial) {
		t.Errorf("missing member changed the merge:\n%s\nwant\n%s", show(renderAll(partial, a, b, c)), show(renderAll(full, a, b, c)))
	}
	// If the preferred source is unavailable, start with the first loaded source in merge order.
	if got := members(Unify(2, []Source{a, c}, []int{2})); !slices.EqualFunc(got, [][]int{{1}, {3}}, slices.Equal) {
		t.Errorf("preferred member did not load: members %v", got)
	}
}

func TestIndexOf(t *testing.T) {
	a := source(1, "白饭喵喵", "序章", "第1话", "第2话")
	b := source(2, "白饭喵喵", "Ch.1", "Ch.2", "Ch.3")
	s := Unify(1, []Source{a, b}, nil).Sequences[0]
	for ref, want := range map[Ref]int{{1, 1001}: 0, {1, 1002}: 1, {2, 2001}: 1, {2, 2003}: 3, {3, 3001}: -1} {
		if got := s.IndexOf(ref); got != want {
			t.Errorf("IndexOf(%v) = %d，want %d", ref, got, want)
		}
	}
}

func TestWholeAndPartsInOneSourceConflict(t *testing.T) {
	for _, scan := range []string{"A", "B"} {
		s := source(1, "Test", "Ch.10|A", "Ch.10 Part 1|"+scan, "Ch.10 Part 2|"+scan, "Ch.11|A")
		u := Unify(1, []Source{s}, nil)
		if len(u.Sequences) != 1 || len(u.Sequences[0].Entries) != 4 {
			t.Fatalf("unexpected rows: %+v", u)
		}
		for i, e := range u.Sequences[0].Entries {
			if (e.Match == Ambiguous || e.Conflict != 0) != (i < 3) {
				t.Fatalf("scan %s row %d: %+v", scan, i, e)
			}
		}
	}
}

func TestJapaneseVolumeMarkerAndVolResetMerge(t *testing.T) {
	gotCh := parse("虚构之月", "第2巻 第15話")
	if gotCh.volume != 2 || gotCh.kind != Regular || gotCh.num != 15000 {
		t.Fatalf("parse(第2巻 第15話) = %+v, want volume=2 kind=Regular num=15000", gotCh)
	}
	gotVol := parse("虚构之月", "第2巻")
	if gotVol.volume != 2 || gotVol.kind != Volume || gotVol.num != 2000 {
		t.Fatalf("parse(第2巻) = %+v, want volume=2 kind=Volume num=2000", gotVol)
	}

	a := source(1, "虚构之月", "第1卷 第1话", "第1卷 第2话", "第2卷 第1话", "第2卷 第2话")
	b := source(2, "虚构之月", "第1巻 第1話", "第1巻 第2話", "第2巻 第1話", "第2巻 第2話")
	check(t, renderAll(Unify(1, []Source{a, b}, nil), a, b), [][]string{{
		"= A:第1卷 第1话 B:第1巻 第1話",
		"= A:第1卷 第2话 B:第1巻 第2話",
		"= A:第2卷 第1话 B:第2巻 第1話",
		"= A:第2卷 第2话 B:第2巻 第2話",
	}})
}

func TestSingleEntriesEquivalence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  Source
	}{
		{
			name: "empty",
			src:  Source{Manga: 1, Title: "Empty"},
		},
		{
			name: "simple_numbered",
			src:  source(1, "Simple", "Ch. 1", "Ch. 2", "Ch. 3"),
		},
		{
			name: "adjacent_multi_scanlator",
			src:  source(1, "MultiScan", "第1话|甲组", "第1话|乙组", "第2话|甲组"),
		},
		{
			name: "separate_scanlator_runs",
			src:  source(1, "Runs", "第1话|甲组", "第2话|甲组", "第1话|乙组", "第2话|乙组"),
		},
		{
			name: "replaced_missing_upload",
			src:  source(1, "Replaced", "-第1话|甲组", "第1话|甲组", "第2话|甲组"),
		},
		{
			name: "ambiguous_duplicate",
			src:  source(1, "Dup", "第1话", "第1话", "第2话"),
		},
		{
			name: "ambiguous_mixed_parts",
			src:  source(1, "Parts", "第1话", "第1话 上", "第1话 下", "第2话"),
		},
		{
			name: "opaque_unnumbered",
			src:  source(1, "Opaque", "序章", "番外篇", "后记"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SingleEntries(tc.src)
			u := Unify(tc.src.Manga, []Source{tc.src}, nil)
			if len(tc.src.Chapters) == 0 {
				if len(got) != 0 || len(u.Sequences) != 0 {
					t.Fatalf("empty source: got=%+v unify=%+v", got, u)
				}
				return
			}
			if len(u.Sequences) != 1 {
				t.Fatalf("unexpected sequence count: %d", len(u.Sequences))
			}
			wantEntries := u.Sequences[0].Entries
			wantAmbiguous := slices.ContainsFunc(wantEntries, func(e Entry) bool {
				return e.Match == Ambiguous || e.Conflict != 0
			})
			gotAmbiguous := slices.ContainsFunc(got, func(e SingleEntry) bool {
				return e.Match == Ambiguous
			})
			if gotAmbiguous != wantAmbiguous {
				t.Fatalf("ambiguous = %v, want %v (got=%+v, unify=%+v)", gotAmbiguous, wantAmbiguous, got, wantEntries)
			}
			if wantAmbiguous {
				return
			}
			if len(got) != len(wantEntries) {
				t.Fatalf("len(got) = %d, want %d", len(got), len(wantEntries))
			}
			for i := range got {
				if got[i].Match != wantEntries[i].Match || !slices.Equal(got[i].Versions, wantEntries[i].Versions) {
					t.Fatalf("entry[%d] = %+v, want Match=%v Versions=%+v", i, got[i], wantEntries[i].Match, wantEntries[i].Versions)
				}
			}
		})
	}
}
