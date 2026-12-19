package card

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"golang.org/x/image/font"

	"github.com/fogleman/gg"
)

func emojiColorPixels(img image.Image) (colored, bright int) {
	bounds := img.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			hi, lo := max(r, g, b), min(r, g, b)
			if hi > 0x8000 && hi-lo > 0x4000 {
				colored++
			}
			if lo > 0xc000 {
				bright++
			}
		}
	}
	return colored, bright
}

// Color emoji are painted from the embedded glyph pack on the same baseline as
// the surrounding text. A fallback back to a monochrome outline font would keep
// the advance but lose the saturated color pixels.
func TestColorEmojiDrawsAndMeasuresWholeClusters(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	face := renderer.face(40, 500)
	const samples = "😀👩🏽‍💻👨‍👩‍👧‍👦🇨🇳❤️1️⃣"
	for _, cluster := range []string{"😀", "👩🏽‍💻", "👨‍👩‍👧‍👦", "🇨🇳", "❤️", "1️⃣"} {
		if got := layoutText(nil, face, cluster, 0, 0, 40); got != 40 {
			t.Fatalf("cluster %q advance = %v, want one em", cluster, got)
		}
	}
	dc := gg.NewContext(720, 72)
	dc.SetColor(color.Black)
	dc.DrawRectangle(0, 0, 720, 72)
	dc.Fill()
	dc.SetColor(color.White)
	dc.SetFontFace(face)
	advance := layoutText(dc, face, "中文"+samples+"中文", 10, 55, 40)
	if advance <= layoutText(nil, face, "中文中文", 10, 55, 40) {
		t.Fatalf("emoji did not add advance: %v", advance)
	}
	colored, bright := emojiColorPixels(dc.Image())
	if colored < 1000 || bright < 100 {
		t.Fatalf("colored=%d bright=%d; emoji or Chinese text missing", colored, bright)
	}
}

func TestLayoutTextMeasureMatchesDrawingAndPlain(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	face := renderer.face(34, 500)
	const plain = "中文 123 #1 © 90% 普通正文"
	if mayHaveEmoji(plain) {
		t.Fatal("ordinary text was routed through the emoji segmenter")
	}
	wantPlain := float64(font.MeasureString(face, plain)) / 64
	if got := layoutText(nil, face, plain, 0, 0, 34); got != wantPlain {
		t.Fatalf("plain measure = %v, want %v", got, wantPlain)
	}
	const mixed = "中文 😀👩🏽‍💻👍🏽🇨🇳❤️1️⃣ 结尾"
	wantMixed := float64(font.MeasureString(face, "中文 "))/64 + 6*34 + float64(font.MeasureString(face, " 结尾"))/64
	measured := layoutText(nil, face, mixed, 0, 0, 34)
	if measured != wantMixed {
		t.Fatalf("mixed measure = %v, want %v", measured, wantMixed)
	}
	dc := gg.NewContext(760, 72)
	dc.SetFontFace(face)
	if drawn := layoutText(dc, face, mixed, 10, 50, 34); drawn != measured {
		t.Fatalf("drawn advance = %v, measured = %v", drawn, measured)
	}
}

func TestEmojiClustersDoNotSplitInNarrowCardText(t *testing.T) {
	renderer := cardRenderer(t)
	for _, cluster := range []string{"👩🏽‍💻", "👨‍👩‍👧‍👦", "🇨🇳", "❤️", "👍🏽", "1️⃣"} {
		const size = 34.0
		width := renderer.measure(cluster, size, 500)
		lines := renderer.wrapText(cluster+cluster, width+1, size, 500)
		if len(lines) != 2 || lines[0] != cluster || lines[1] != cluster {
			t.Fatalf("%q split in narrow wrap: %#v", cluster, lines)
		}
		if got := renderer.truncate(cluster+cluster+"a", size, 500, 2*width); got != cluster+"…" {
			t.Fatalf("%q truncated into a partial cluster: %q", cluster, got)
		}
	}
}

func TestEmbeddedEmojiPackCoversSequencesAndBoundsCache(t *testing.T) {
	index := emojiIndex()
	for _, sequence := range []string{"😀", "❤️", "👍🏽", "👩🏽‍💻", "👨‍👩‍👧‍👦", "🇨🇳", "🇺🇸", "1️⃣", "🏴󠁧󠁢󠁥󠁮󠁧󠁿"} {
		if _, ok := index[sequence]; !ok {
			t.Fatalf("embedded pack missing %q", sequence)
		}
	}
	if length, _, runeSize, ok := emojiPackMatcher().matchAt("❤", 0); !ok || length != runeSize {
		t.Fatalf("bare heart did not resolve through VS16 fallback: %d %d %v", length, runeSize, ok)
	}
	seen := map[uint32]bool{}
	for _, glyph := range index {
		if seen[glyph.offset] {
			continue
		}
		seen[glyph.offset] = true
		img := glyph.image()
		if img == nil || img.Bounds() != image.Rect(0, 0, 48, 48) {
			t.Fatalf("decoded glyph %d has invalid bounds %v: %v", glyph.offset, img.Bounds(), img)
		}
		if len(seen) >= len(emojiCache.order)+16 {
			break
		}
	}
	emojiCache.Lock()
	defer emojiCache.Unlock()
	if len(emojiCache.images) > len(emojiCache.order) {
		t.Fatalf("emoji cache grew to %d images", len(emojiCache.images))
	}
	for offset, img := range emojiCache.images {
		if img == nil || img.Bounds().Dx() > 48 || img.Bounds().Dy() > 48 {
			t.Fatalf("cached glyph %d exceeds 48x48", offset)
		}
	}
}

// A rendered card must include the colored emoji in its exported PNG, not only
// in the isolated text helper. The surrounding author and background stay the
// same, so the extra saturated pixels come from the body emoji.
func TestRenderedCardKeepsColorEmoji(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	render := func(text string) image.Image {
		tweet := testTweet()
		tweet.Text = text
		tweet.Quote = nil
		data, err := renderer.Render(context.Background(), tweet, "")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	plain := render("中文正文")
	colored := render("中文 😀👩🏽‍💻👨‍👩‍👧‍👦🇨🇳❤️ 正文")
	plainColored, plainBright := emojiColorPixels(plain)
	emojiColored, emojiBright := emojiColorPixels(colored)
	if emojiBright < plainBright || emojiColored < plainColored+800 {
		t.Fatalf("plain colored=%d bright=%d, emoji colored=%d bright=%d", plainColored, plainBright, emojiColored, emojiBright)
	}
}
