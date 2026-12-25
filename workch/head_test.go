// Copyright 2026 MERURUXD. Adapted from Sukimi Desktop internal/workch under Apache-2.0.

package workch

import (
	"math/rand/v2"
	"slices"
	"testing"
)

func TestHead(t *testing.T) {
	cases := []struct {
		title, name string
		want        Heading
	}{
		{"", "第12话 潮汐", Heading{Regular, 12 * whole, 0, "潮汐"}},
		{"", "第029話", Heading{Regular, 29 * whole, 0, ""}},
		{"", "Chapter 29", Heading{Regular, 29 * whole, 0, ""}},
		{"", "Ch.10 - The End", Heading{Regular, 10 * whole, 0, "The End"}},
		{"", "Ｃｈａｐｔｅｒ　１２：Ｔｉｔｌｅ", Heading{Regular, 12 * whole, 0, "Ｔｉｔｌｅ"}},
		{"", "28.5 小插曲", Heading{Decimal, 28500, 0, "小插曲"}},
		{"", "第10.5话 上", Heading{Decimal, 10500, 0, "上"}},
		{"", "第10.5话 下", Heading{Decimal, 10500, 0, "下"}},
		{"", "Ch. 10.5 Part 1", Heading{Decimal, 10500, 0, "Part 1"}},
		{"", "Ch. 10.5 Part 2", Heading{Decimal, 10500, 0, "Part 2"}},
		{"", "第10.5话(1)", Heading{Decimal, 10500, 0, "(1)"}},
		{"", "第10.5话(2)", Heading{Decimal, 10500, 0, "(2)"}},
		{"", "第10.5-1话", Heading{Decimal, 10500, 0, "1"}},
		{"", "第10.5-2话", Heading{Decimal, 10500, 0, "2"}},
		{"", "第10.5-1话 潮汐", Heading{Decimal, 10500, 0, "1 潮汐"}},
		{"", "第10.5-1话 番外", Heading{Special, 0, 0, "第10.5-1话"}},
		{"", "Ch. 10.5-1", Heading{Decimal, 10500, 0, "1"}},
		{"", "Ch. 10.5-2", Heading{Decimal, 10500, 0, "2"}},
		{"", "Ch. 10.5-1 番外", Heading{Special, 0, 0, "Ch. 10.5-1"}},
		{"", "10.5-1", Heading{Decimal, 10500, 0, "1"}},
		{"", "10.5-2", Heading{Decimal, 10500, 0, "2"}},
		{"", "10.5-1 番外", Heading{Special, 0, 0, "10.5-1"}},
		{"", "第10.5话 番外", Heading{Special, 0, 0, "第10.5话"}},
		{"", "第10.5话 上 番外", Heading{Decimal, 10500, 0, "上 番外"}},
		{"", "番外 第10.5话 上", Heading{Special, 0, 0, "第10.5话 上"}},
		{"", "第27话（上）告别", Heading{Part, 27 * whole, 1, "告别"}},
		{"", "第27话 下 告别", Heading{Part, 27 * whole, loneLast, "告别"}},
		{"", "第10-2话", Heading{Part, 10 * whole, 2, ""}},
		{"", "番外 夏日祭", Heading{Special, 0, 0, "夏日祭"}},
		{"", "第10话 番外", Heading{Special, 0, 0, "第10话"}},
		{"", "序章 起点", Heading{Prologue, 0, 0, "起点"}},
		{"", "第3卷", Heading{Volume, 3 * whole, 0, ""}},
		{"", "第3卷 第10话 标题", Heading{Regular, 10 * whole, 0, "第3卷 标题"}},
		{"星海", "星海 第3话 再会", Heading{Regular, 3 * whole, 0, "再会"}},
		{"", "【第10话】标题", Heading{Regular, 10 * whole, 0, "标题"}},
		{"", "单行本附录 · 角色设定集", Heading{Special, 0, 0, "单行本 · 角色设定集"}},
		{"", "公式书 · 角色设定集", Heading{Unknown, 0, 0, "公式书 · 角色设定集"}},
		{"", "最终话", Heading{Unknown, 0, 0, "最终话"}},
	}
	for _, c := range cases {
		if got := Head(c.title, c.name); got != c.want {
			t.Errorf("Head(%q, %q) = %+v, want %+v", c.title, c.name, got, c.want)
		}
	}
}

// Head and unification agree on chapter numbers so the number column cannot diverge from the matching logic.
func TestHeadAgreesWithParse(t *testing.T) {
	for _, name := range []string{"第12话 潮汐", "Vol.2 Ch.3", "10.5", "第4话(上)", "番外", "第3卷", "Chapter 7 Part 2: x"} {
		l := parse("", name)
		h := Head("", name)
		if h.Kind != l.kind || h.Num != l.num {
			t.Errorf("%q：Head %+v，parse %+v", name, h, l)
		}
	}
}

// Parse the full sequence: "下" follows the named parts of its chapter and still means final part when it appears alone.
func TestHeadsResolveLastPart(t *testing.T) {
	check := func(s Source, want []int8) {
		t.Helper()
		for i, h := range Heads(s) {
			if h.Part != want[i] {
				t.Errorf("%q part number = %d, want %d", s.Chapters[i].Name, h.Part, want[i])
			}
		}
	}
	check(source(1, "灯塔之歌", "第9话", "第10话上", "第10话下", "第11话 下", "第12话 上", "第12话 中", "第12话 下"),
		[]int8{0, 1, 2, loneLast, 1, 2, 3})
	// Only Season 1's explicit parts determine its Chapter 10 "下"; Season 2 splitting Chapter 10 into three parts cannot make it part 3.
	check(source(1, "灯塔之歌", "第1季 第9话", "第1季 第10话 上", "第1季 第10话 下",
		"第2季 第9话", "第2季 第10话 上", "第2季 第10话 中", "第2季 第10话 下"),
		[]int8{0, 1, 2, 0, 1, 2, 3})
}

func TestHeadMixedByteLengthFolding(t *testing.T) {
	// 'Ⱥ' (2 bytes -> 'ⱥ' 3 bytes) twice (+2) and '！' (3 bytes -> '!' 1 byte) (-2) keep total byte length equal while shifting intermediate offsets.
	name := "ȺȺ第12话！潮汐"
	got := Head("", name)
	want := Heading{Kind: Regular, Num: 12 * whole, Part: 0, Rest: "ȺȺ ！潮汐"}
	if got != want {
		t.Errorf("Head(%q) = %+v, want %+v", name, got, want)
	}
	hs := Heads(source(1, "", name, "Ｃｈａｐｔｅｒ　１２：Ｔｉｔｌｅ"))
	if len(hs) != 2 || hs[0] != want || hs[1] != (Heading{Regular, 12 * whole, 0, "Ｔｉｔｌｅ"}) {
		t.Errorf("Heads returned %+v", hs)
	}
}

func TestUnifyWithHeadsMatchesSeparateCalls(t *testing.T) {
	verify := func(label string, primary int, srcs []Source, missing []int) {
		t.Helper()
		wantU := Unify(primary, srcs, missing)
		gotU, gotH := UnifyWithHeads(primary, srcs, missing)
		if !equalUnified(gotU, wantU) {
			t.Fatalf("%s: UnifyWithHeads Unified differs from Unify", label)
		}
		if len(gotH) != len(srcs) {
			t.Fatalf("%s: got %d heading slices, want %d", label, len(gotH), len(srcs))
		}
		for i, s := range srcs {
			wantH := Heads(s)
			if !slices.Equal(gotH[i], wantH) {
				t.Fatalf("%s: source %d headings = %+v, want %+v", label, i, gotH[i], wantH)
			}
		}
	}

	verify("empty", 1, []Source{{Manga: 1, Title: "灯塔之歌"}, {Manga: 2, Title: "灯塔之歌"}}, []int{3})
	verify("multi-source-parts-and-conflicts", 1, []Source{
		source(1, "灯塔之歌", "序章 起点", "第1话 出航", "第2话 上", "第2话 下", "第3话 下", "Ｃｈａｐｔｅｒ　４：Ｔｉｔｌｅ", "番外 夏日祭"),
		source(2, "灯塔之歌", "Ch.1 - 出航", "Ch.2 (1)|甲组", "Ch.2 (2)|甲组", "Ch.2 (1)|乙组", "Ch.2 (2)|乙组", "Ch.2 (3)|乙组", "Ch.4 Title"),
		{Manga: 3, Title: "灯塔之歌"},
	}, nil)

	for seed := range uint64(100) {
		r := rand.New(rand.NewPCG(seed+1000, 0))
		srcs := make([]Source, 1+r.IntN(4))
		for i := range srcs {
			srcs[i] = randomSource(r, i+1)
		}
		verify("random", 1+r.IntN(len(srcs)), srcs, nil)
	}
}

func TestMixedLayoutsFastPath(t *testing.T) {
	// Single-entry and single-scanlator groups must return nil without allocating.
	single := localsOf(func() []chapter {
		chs, _ := chaptersOf(source(1, "灯塔之歌", "第1话", "第2话 上", "第2话 中", "第2话 下", "第3话|甲组", "第4话 上|甲组", "第4话 下|乙组"))
		return chs
	}())
	if got := mixedLayouts(single); len(got) != 0 {
		t.Fatalf("mixedLayouts(single) = %v, want empty", got)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = mixedLayouts(single) }); allocs != 0 {
		t.Errorf("mixedLayouts(single) allocated %.1f times, want 0", allocs)
	}

	// Overlapping unequal split layouts across distinct scanlators must still be flagged.
	overlapping, _ := chaptersOf(source(1, "灯塔之歌",
		"第10话 上|甲组", "第10话 下|甲组",
		"第10话 上|乙组", "第10话 中|乙组", "第10话 下|乙组",
		"第11话 上|甲组", "第11话 下|甲组",
		"第11话 上|乙组", "第11话 下|乙组",
	))
	got := mixedLayouts(localsOf(overlapping))
	g10 := group{class: Regular, num: 10 * whole}
	g11 := group{class: Regular, num: 11 * whole}
	if !got[g10] {
		t.Errorf("expected chapter 10 to be flagged as mixed layout, got %v", got)
	}
	if got[g11] {
		t.Errorf("expected chapter 11 (equal layouts) not to be flagged, got %v", got)
	}
}
