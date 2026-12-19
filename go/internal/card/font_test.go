package card

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// fallbackFontPaths mirrors app.fallbackFonts: NotoSansSC must come before
// NotoSansKR so CJK punctuation resolves before the Korean-only face.
func fallbackFontPaths(t *testing.T) (medium, semibold string, fallbacks []string) {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "assets", "fonts")
	paths := []string{
		filepath.Join(dir, "PingFangSC-Medium.ttf"),
		filepath.Join(dir, "PingFangSC-Semibold.ttf"),
		filepath.Join(dir, "NotoSansSC-Medium.ttf"),
		filepath.Join(dir, "NotoSansKR-Regular.ttf"),
		filepath.Join(dir, "NotoSansArabic-Regular.ttf"),
		filepath.Join(dir, "NotoSansThai-Regular.ttf"),
		filepath.Join(dir, "NotoSansDevanagari-Regular.ttf"),
		filepath.Join(dir, "NotoSansKannada-Regular.ttf"),
		filepath.Join(dir, "NotoEmoji-Regular.ttf"),
	}
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Skipf("font asset not available: %v", err)
		}
	}
	return paths[0], paths[1], paths[2:]
}

func fallbackTestRenderer(t *testing.T) *Renderer {
	t.Helper()
	medium, semibold, fallbacks := fallbackFontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold, FallbackFiles: fallbacks})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	return renderer
}

// TestCJKPunctuationFallback pins the characters the design relies on: PingFang
// lacks the middle dot and wave dash, so the chain has to supply them.
func TestCJKPunctuationFallback(t *testing.T) {
	face := fallbackTestRenderer(t).face(28, 500)
	if face == nil {
		t.Fatal("face is nil")
	}
	for _, ch := range "・〜「」『』…—–①→↑" {
		if _, ok := face.GlyphAdvance(ch); !ok {
			t.Errorf("missing glyph U+%04X %q", ch, ch)
		}
	}
}

// TestGlyphCoverage requires a real mask, not just an advance: a fallback that
// reports metrics but draws nothing would still lose the character.
func TestGlyphCoverage(t *testing.T) {
	face := fallbackTestRenderer(t).face(28, 500)
	for _, ch := range "・〜" {
		bounds, mask, _, _, ok := face.Glyph(fixed.P(0, 0), ch)
		if !ok || mask == nil || bounds.Empty() {
			t.Errorf("U+%04X %q: ok=%v mask=%v bounds=%v", ch, ch, ok, mask != nil, bounds)
			continue
		}
		opaque := false
		maskBounds := mask.Bounds()
		for y := maskBounds.Min.Y; y < maskBounds.Max.Y && !opaque; y++ {
			for x := maskBounds.Min.X; x < maskBounds.Max.X; x++ {
				if _, _, _, alpha := mask.At(x, y).RGBA(); alpha != 0 {
					opaque = true
					break
				}
			}
		}
		if !opaque {
			t.Errorf("U+%04X %q: mask is blank", ch, ch)
		}
	}
}

// TestGlyphCoverageTable records the measured cmap coverage. The strings after
// each font are the runes it maps; every other rune in the probe set must be
// absent. Cards must not use runes missing from the whole chain (⤷, ❝).
func TestGlyphCoverageTable(t *testing.T) {
	const probe = "・〜「」『』…—–①→↑⤷❝"
	rows := []struct {
		file    string
		covered string
	}{
		{"PingFangSC-Medium.ttf", "「」『』…—–①→↑"},
		{"PingFangSC-Semibold.ttf", "「」『』…—–①→↑"},
		{"NotoSansSC-Medium.ttf", "・〜「」『』…—–①→↑"},
		{"NotoSansKR-Regular.ttf", "…—–↑"},
		{"NotoSansArabic-Regular.ttf", "…—–"},
		{"NotoSansThai-Regular.ttf", ""},
		{"NotoSansDevanagari-Regular.ttf", ""},
		{"NotoSansKannada-Regular.ttf", ""},
		{"NotoEmoji-Regular.ttf", ""},
	}
	dir := filepath.Join("..", "..", "..", "assets", "fonts")
	var buf sfnt.Buffer
	for _, row := range rows {
		path := filepath.Join(dir, row.file)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Skipf("font asset not available: %v", err)
		}
		parsed, err := opentype.Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", row.file, err)
		}
		for _, ch := range probe {
			index, err := parsed.GlyphIndex(&buf, ch)
			if err != nil {
				t.Fatalf("%s U+%04X: %v", row.file, ch, err)
			}
			want := strings.ContainsRune(row.covered, ch)
			if got := index != 0; got != want {
				t.Errorf("%s U+%04X %q: covered=%v, want %v", row.file, ch, ch, got, want)
			}
		}
	}
}

// TestFallbackOrderPrefersNotoSansSC resolves a rune that NotoSansSC and
// NotoSansKR both map but advance differently; the first fallback must win.
func TestFallbackOrderPrefersNotoSansSC(t *testing.T) {
	renderer := fallbackTestRenderer(t)
	_, _, fallbacks := fallbackFontPaths(t)
	renderer.mu.Lock()
	emoji := renderer.fallbackFaceLocked(fallbacks[6], 28)
	sc := renderer.fallbackFaceLocked(fallbacks[0], 28)
	kr := renderer.fallbackFaceLocked(fallbacks[1], 28)
	renderer.mu.Unlock()
	if emoji == nil || sc == nil || kr == nil {
		t.Fatal("fallback faces did not load")
	}
	chain := fallbackFace{primary: emoji, fallbacks: []font.Face{sc, kr}}
	const probe = '@' // NotoEmoji does not map ASCII; SC and KR advances differ.
	got, ok := chain.GlyphAdvance(probe)
	scAdvance, scOK := sc.GlyphAdvance(probe)
	krAdvance, krOK := kr.GlyphAdvance(probe)
	if !scOK || !krOK || scAdvance == krAdvance {
		t.Fatalf("probe rune is not discriminating: sc=%v/%v kr=%v/%v", scAdvance, scOK, krAdvance, krOK)
	}
	if !ok || got != scAdvance {
		t.Fatalf("chain advance = %v (ok=%v), want NotoSansSC advance %v", got, ok, scAdvance)
	}
}

// TestFallbackGlyphMiddleDot covers the target post text: PingFang has no
// U+30FB, and after the chain resolves it the glyph index must be non-zero.
func TestFallbackGlyphMiddleDot(t *testing.T) {
	renderer := fallbackTestRenderer(t)
	medium, _, fallbacks := fallbackFontPaths(t)
	face := renderer.face(28, 500)
	for _, ch := range "考察・注意点" {
		if _, ok := face.GlyphAdvance(ch); !ok {
			t.Fatalf("missing glyph U+%04X %q in %q", ch, ch, "考察・注意点")
		}
	}
	if _, mask, _, _, ok := face.Glyph(fixed.P(0, 0), '・'); !ok || mask == nil {
		t.Fatalf("U+30FB has no mask through the fallback chain")
	}
	index, source := firstGlyphIndex(t, append([]string{medium}, fallbacks...), '・')
	if index == 0 {
		t.Fatalf("U+30FB glyph index is 0 after fallback")
	}
	if filepath.Base(source) != "NotoSansSC-Medium.ttf" {
		t.Fatalf("U+30FB resolved from %s, want NotoSansSC-Medium.ttf", filepath.Base(source))
	}
}

func firstGlyphIndex(t *testing.T, paths []string, r rune) (sfnt.GlyphIndex, string) {
	t.Helper()
	var buf sfnt.Buffer
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		parsed, err := opentype.Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		index, err := parsed.GlyphIndex(&buf, r)
		if err != nil {
			t.Fatalf("%s U+%04X: %v", path, r, err)
		}
		if index != 0 {
			return index, path
		}
	}
	return 0, ""
}
