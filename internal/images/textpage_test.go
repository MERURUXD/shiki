package images

import (
	"bytes"
	"image/png"
	"strings"
	"testing"
)

func TestRenderTextPage(t *testing.T) {
	t.Parallel()
	data, err := RenderTextPage("章末吐槽：", []string{
		"第一条吐槽",
		strings.Repeat("这是一条很长的吐槽用于测试自动换行逻辑，", 6),
		"第三条\n带换行的吐槽",
	})
	if err != nil {
		t.Fatalf("RenderTextPage: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != textPageWidth {
		t.Errorf("width = %d, want %d", b.Dx(), textPageWidth)
	}
	if b.Dy() < textPageMinHeight || b.Dy() > textPageMaxHeight {
		t.Errorf("height = %d, want in [%d, %d]", b.Dy(), textPageMinHeight, textPageMaxHeight)
	}
}

func TestRenderTextPageCapsHeight(t *testing.T) {
	t.Parallel()
	many := make([]string, 200)
	for i := range many {
		many[i] = "这是一条测试溢出的短吐槽"
	}
	data, err := RenderTextPage("章末吐槽：", many)
	if err != nil {
		t.Fatalf("RenderTextPage: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if h := img.Bounds().Dy(); h > textPageMaxHeight {
		t.Errorf("height = %d, want <= %d", h, textPageMaxHeight)
	}
}

func TestRenderTextPageFallbackFont(t *testing.T) {
	t.Parallel()
	data, err := renderTextPageWithFont(nil, "Comments", []string{"hello world"})
	if err != nil {
		t.Fatalf("renderTextPageWithFont(nil): %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if img.Bounds().Dx() != textPageWidth || img.Bounds().Dy() != textPageMinHeight {
		t.Errorf("bounds = %v, want %dx%d", img.Bounds(), textPageWidth, textPageMinHeight)
	}
}

func TestRenderTextPageOversizedSingleEntryNotBlank(t *testing.T) {
	t.Parallel()
	// A single body entry taller than the page must still render its visible
	// portion rather than producing an all-white PNG.
	huge := strings.Repeat("这是一条非常长的吐槽内容用来测试单条超长文本的可见部分渲染。", 120)
	data, err := RenderTextPage("", []string{huge})
	if err != nil {
		t.Fatalf("RenderTextPage: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	b := img.Bounds()
	if b.Dy() > textPageMaxHeight {
		t.Fatalf("height = %d, want <= %d", b.Dy(), textPageMaxHeight)
	}
	hasInk := false
	for y := b.Min.Y; y < b.Max.Y && !hasInk; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r != 0xffff || g != 0xffff || bl != 0xffff {
				hasInk = true
				break
			}
		}
	}
	if !hasInk {
		t.Fatal("oversized single entry rendered an all-white image")
	}
}
