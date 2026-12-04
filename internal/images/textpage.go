package images

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	textPageWidth     = 1080
	textPageMinHeight = 1080
	textPageMaxHeight = 1920
	textPagePadX      = 50
	textPagePadY      = 36

	headingFontSize = 36
	bodyFontSize    = 30
	paragraphGap    = 24
)

var (
	textInk      = color.RGBA{R: 0x1A, G: 0x1A, B: 0x1A, A: 0xFF}
	dividerInk   = color.RGBA{R: 0xE0, G: 0xE0, B: 0xE0, A: 0xFF}
	fontOnce     sync.Once
	cachedFont   *opentype.Font
	noFontWarned sync.Once
)

// RenderTextPage renders a title and list of text lines into a PNG image
// suitable for manga readers (1080px wide, height between 1080 and 1920 so
// double-page splitters treat it as a single portrait page).
func RenderTextPage(title string, lines []string) ([]byte, error) {
	return renderTextPageWithFont(defaultSystemFont(), title, lines)
}

func renderTextPageWithFont(sf *opentype.Font, title string, lines []string) ([]byte, error) {
	var headingFace, bodyFace font.Face
	if sf != nil {
		var err error
		headingFace, err = opentype.NewFace(sf, &opentype.FaceOptions{Size: headingFontSize, DPI: 72, Hinting: font.HintingFull})
		if err == nil {
			defer headingFace.Close()
		}
		bodyFace, err = opentype.NewFace(sf, &opentype.FaceOptions{Size: bodyFontSize, DPI: 72, Hinting: font.HintingFull})
		if err == nil {
			defer bodyFace.Close()
		}
	}
	if headingFace == nil {
		headingFace = basicfont.Face7x13
	}
	if bodyFace == nil {
		bodyFace = basicfont.Face7x13
	}

	maxW := fixed.I(textPageWidth - 2*textPagePadX)
	headMetrics := headingFace.Metrics()
	bodyMetrics := bodyFace.Metrics()
	headLineH := max(headMetrics.Height.Ceil()+8, headingFontSize+10)
	bodyLineH := max(bodyMetrics.Height.Ceil()+8, bodyFontSize+10)
	if sf == nil {
		headLineH = headMetrics.Height.Ceil() + 6
		bodyLineH = bodyMetrics.Height.Ceil() + 6
	}

	y := textPagePadY
	limitY := textPageMaxHeight - textPagePadY
	var headingLines []string
	dividerY := -1
	if title = strings.TrimSpace(title); title != "" {
		wrapped := wrapText(headingFace, title, maxW)
		maxHeadLines := (limitY - y) / headLineH
		if maxHeadLines > 0 {
			if len(wrapped) > maxHeadLines {
				wrapped = wrapped[:maxHeadLines]
			}
			headingLines = wrapped
			y += len(headingLines) * headLineH
			if y+28 <= limitY {
				dividerY = y + 8
				y += 28
			}
		}
	}

	type block struct {
		lines []string
		y     int
	}
	var blocks []block
	for _, raw := range lines {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		wrapped := wrapText(bodyFace, text, maxW)
		if len(wrapped) == 0 {
			continue
		}
		h := len(wrapped) * bodyLineH
		if y+h <= limitY {
			blocks = append(blocks, block{lines: wrapped, y: y})
			y += h + paragraphGap
			continue
		}
		fit := (limitY - y) / bodyLineH
		if fit > 0 {
			blocks = append(blocks, block{lines: wrapped[:fit], y: y})
			y += fit * bodyLineH
		}
		break
	}

	height := min(max(y+textPagePadY, textPageMinHeight), textPageMaxHeight)
	img := image.NewRGBA(image.Rect(0, 0, textPageWidth, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)

	d := &font.Drawer{Dst: img, Src: &image.Uniform{C: textInk}}
	if len(headingLines) > 0 {
		d.Face = headingFace
		ascent := headMetrics.Ascent.Ceil()
		curY := textPagePadY
		for _, line := range headingLines {
			d.Dot = fixed.P(textPagePadX, curY+ascent)
			d.DrawString(line)
			curY += headLineH
		}
		if dividerY >= 0 && dividerY < height {
			draw.Draw(img, image.Rect(textPagePadX, dividerY, textPageWidth-textPagePadX, dividerY+2),
				&image.Uniform{C: dividerInk}, image.Point{}, draw.Src)
		}
	}

	d.Face = bodyFace
	bodyAscent := bodyMetrics.Ascent.Ceil()
	for _, b := range blocks {
		curY := b.y
		for _, line := range b.lines {
			d.Dot = fixed.P(textPagePadX, curY+bodyAscent)
			d.DrawString(line)
			curY += bodyLineH
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func wrapText(face font.Face, text string, maxWidth fixed.Int26_6) []string {
	var out []string
	for para := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if para == "" {
			continue
		}
		var line strings.Builder
		var width fixed.Int26_6
		prev := rune(-1)
		for _, r := range para {
			adv, ok := face.GlyphAdvance(r)
			if !ok {
				adv, _ = face.GlyphAdvance('?')
			}
			var kern fixed.Int26_6
			if prev >= 0 {
				kern = face.Kern(prev, r)
			}
			if line.Len() > 0 && width+kern+adv > maxWidth {
				out = append(out, line.String())
				line.Reset()
				width = 0
				kern = 0
			}
			line.WriteRune(r)
			width += kern + adv
			prev = r
		}
		if line.Len() > 0 {
			out = append(out, line.String())
		}
	}
	return out
}

func defaultSystemFont() *opentype.Font {
	fontOnce.Do(func() {
		for _, path := range candidateFontPaths() {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			f, err := parseFontData(data)
			if err != nil {
				continue
			}
			cachedFont = f
			return
		}
		noFontWarned.Do(func() {
			slog.Warn("no system font found for text pages; falling back to ASCII basicfont (set SHIKI_FONT_PATH to a CJK font)")
		})
	})
	return cachedFont
}

func parseFontData(data []byte) (*opentype.Font, error) {
	if f, err := opentype.Parse(data); err == nil {
		return f, nil
	}
	col, err := opentype.ParseCollection(data)
	if err != nil {
		return nil, err
	}
	return col.Font(0)
}

func candidateFontPaths() []string {
	var paths []string
	if env := strings.TrimSpace(os.Getenv("SHIKI_FONT_PATH")); env != "" {
		paths = append(paths, env)
	}
	switch runtime.GOOS {
	case "windows":
		windir := os.Getenv("WINDIR")
		if windir == "" {
			windir = `C:\Windows`
		}
		dir := filepath.Join(windir, "Fonts")
		for _, name := range []string{"msyh.ttc", "simhei.ttf", "simsun.ttc", "Deng.ttf", "arial.ttf"} {
			paths = append(paths, filepath.Join(dir, name))
		}
	case "darwin":
		paths = append(paths,
			"/System/Library/Fonts/PingFang.ttc",
			"/System/Library/Fonts/STHeiti Medium.ttc",
			"/System/Library/Fonts/Hiragino Sans GB.ttc",
			"/Library/Fonts/Arial Unicode.ttf",
		)
	default:
		paths = append(paths,
			"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/noto-cjk/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/google-noto-cjk/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
			"/usr/share/fonts/truetype/wqy/wqy-microhei.ttc",
			"/usr/share/fonts/opentype/noto/NotoSansSC-Regular.otf",
			"/usr/share/fonts/truetype/noto/NotoSansSC-Regular.ttf",
			"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		)
	}
	return paths
}
