package card

import (
	"context"
	"encoding/json"
	"image"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/fogleman/gg"
	"github.com/go-text/typesetting/di"
	shapefont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/language"
	"github.com/go-text/typesetting/shaping"
	"golang.org/x/image/math/fixed"

	"xpost/internal/model"
)

// The shaping layer must agree with HarfBuzz itself on every sample: glyphs,
// advances and mark offsets. scripts/build-card-fonts.py writes the reference.
func TestShapingMatchesHarfBuzz(t *testing.T) {
	data, err := os.ReadFile("testdata/shaping.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples []struct {
		Font, Text string
		RTL        bool
		Glyphs     [][4]int
	}
	if err := json.Unmarshal(data, &samples); err != nil || len(samples) < 20 {
		t.Fatalf("samples = %d, err = %v", len(samples), err)
	}
	for _, sample := range samples {
		text := []rune(sample.Text)
		// The line layout has to pick this family for the entire run.
		for _, piece := range visualPieces(text) {
			used := "the plain path"
			if piece.font != nil {
				used = piece.font.name
			}
			if used != sample.Font || piece.rtl != sample.RTL {
				t.Errorf("%q: piece %q uses %s, want %s", sample.Text, string(text[piece.start:piece.end]), used, sample.Font)
			}
		}
		family := fontPack().byName(sample.Font)
		family.withFace(func(face *shapefont.Face) {
			direction := di.DirectionLTR
			if sample.RTL {
				direction = di.DirectionRTL
			}
			output := new(shaping.HarfbuzzShaper).ShapeNoExtents(shaping.Input{
				Text: text, RunEnd: len(text), Direction: direction, Face: face,
				Size: fixed.I(int(face.Upem())), Script: runScript(text), Language: language.NewLanguage("und"),
			})
			var got [][4]int
			for _, glyph := range output.Glyphs {
				got = append(got, [4]int{int(glyph.GlyphID), glyph.Advance.Round(), glyph.XOffset.Round(), glyph.YOffset.Round()})
			}
			if len(got) != len(sample.Glyphs) {
				t.Errorf("%q: %d glyphs, want %d", sample.Text, len(got), len(sample.Glyphs))
				return
			}
			for i := range got {
				if got[i] != sample.Glyphs[i] {
					t.Errorf("%q glyph %d = %v, want %v", sample.Text, i, got[i], sample.Glyphs[i])
				}
			}
		})
	}
}

// No visible character may vanish. Every assigned graphic code point, drawn
// through the real chain, must leave ink; large uniform ideograph blocks are
// sampled.
func TestEveryVisibleCharacterLeavesInk(t *testing.T) {
	face := fallbackTestRenderer(t).face(bodySizeMain, 500)
	// Blank by definition: an empty Braille cell, two Egyptian blanks, the Khitan
	// filler, and signs that only act on the letter before them.
	blank := map[rune]bool{0x2800: true, 0x13441: true, 0x13442: true, 0x11d45: true, 0x11d97: true, 0x16fe4: true}
	dc := gg.NewContext(110, 90)
	dc.SetRGB(1, 1, 1)
	dc.SetFontFace(face)
	pixels := dc.Image().(*image.RGBA).Pix
	var lost []rune
	for r := rune(0x21); r <= unicode.MaxRune; r++ {
		if r >= 0x20000 && r < 0xe0000 && r%16 != 0 {
			continue
		}
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) || unicode.Is(unicode.Zs, r) || invisible(r) || blank[r] {
			continue
		}
		if r >= 0x1bc00 && r <= 0x1bc9f {
			continue // Duployan shorthand strokes get their shape from neighbours.
		}
		clear(pixels)
		width := layoutText(dc, face, string(r), 40, 55, bodySizeMain)
		inked := false
		for _, value := range pixels {
			if value != 0 {
				inked = true
				break
			}
		}
		if !inked || width < 0 || math.IsNaN(width) {
			lost = append(lost, r)
		}
	}
	if len(lost) > 0 {
		t.Fatalf("%d visible characters draw nothing: %U", len(lost), lost[:min(len(lost), 40)])
	}
}

// The code point box is a last resort. Scripts in use today have real glyphs.
func TestLivingScriptsHaveRealGlyphs(t *testing.T) {
	chain := fallbackTestRenderer(t).face(bodySizeMain, 500).(*fallbackFace)
	for name, sample := range map[string]string{
		"Hangul": "가뷁힣한국어", "Hebrew": "אבגדה", "Arabic": "ابتثڭے", "Armenian": "Հայերեն", "Georgian": "ქართული",
		"Ethiopic": "አማርኛ", "Devanagari": "कखग", "Bengali": "কখগ", "Gurmukhi": "ਕਖਗ", "Gujarati": "કખગ", "Oriya": "କଖଗ",
		"Tamil": "கஙச", "Telugu": "కఖగ", "Kannada": "ಕಖಗ", "Malayalam": "കഖഗ", "Sinhala": "කඛග", "Thai": "กขค", "Lao": "ກຂຄ",
		"Tibetan": "ཀཁག", "Myanmar": "ကခဂ", "Khmer": "កខគ", "Mongolian": "ᠠᠡᠢ", "Cherokee": "ᏣᎳᎩ", "Canadian": "ᐃᓄᒃ", "Yi": "ꆈꌠ",
		"Greek": "άέήίόύώἀᾧ", "Cyrillic": "ЀѐѢѣӘә", "Latin": "ẞƏəɐʔḿ", "Kana": "ゔヿㇰ", "Han": "㐂䶮𠮷𡃁𨋢龘",
		"Braille": "⠁⣿", "Math": "𝐀𝓐𝕬𝔸∮⨌", "Symbols": "◕◤➜⌘⏎♘⚙", "Box": "─│┌▀▄█░",
	} {
		for _, r := range sample {
			if _, missing := chain.source(r).(codePointFace); missing {
				t.Errorf("%s: U+%04X %c has no glyph", name, r, r)
			}
		}
	}
}

func TestUnknownCharacterShowsItsCodePoint(t *testing.T) {
	face := codePointFace{size: bodySizeMain}
	masks := map[string]rune{}
	for _, r := range []rune{0xe000, 0xe001, 0x2a6a5, 0x10fffd} {
		_, mask, _, advance, ok := face.Glyph(fixed.P(0, 0), r)
		if !ok || advance <= 0 {
			t.Fatalf("U+%04X is not drawn", r)
		}
		key := string(mask.(*image.Alpha).Pix)
		if other, seen := masks[key]; seen {
			t.Fatalf("U+%04X and U+%04X look the same", r, other)
		}
		masks[key] = r
	}
	for _, r := range []rune{'\u200d', '\ufe0f', '\u202e', '\u3164', '\x07'} {
		if _, ok := face.GlyphAdvance(r); ok {
			t.Errorf("invisible U+%04X would be drawn as a box", r)
		}
	}
}

// Text order on screen, left to right, including digits, Latin words, emoji and
// brackets inside right-to-left text.
func TestVisualOrderOfMixedDirections(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"abc שלום def", "abc |שלום| def"},
		{"שלום abc 12", "abc 12|שלום "}, // digits after a Latin word belong to it
		{"גיל 12 שנים", "שנים| |12|גיל "},
		{"שלום 😀 עולם", " עולם|😀|שלום "},
		{"हिन्दी abc", "हिन्दी |abc"},
	} {
		text := []rune(tc.text)
		var got []string
		for _, piece := range visualPieces(text) {
			got = append(got, string(text[piece.start:piece.end]))
		}
		if joined := strings.Join(got, "|"); joined != tc.want {
			t.Errorf("%q = %q, want %q", tc.text, joined, tc.want)
		}
	}
}

// A wrapped right-to-left paragraph keeps its direction on a line that happens
// to start with a Latin word.
func TestWrappedLinesKeepParagraphDirection(t *testing.T) {
	lines := keepDirection("שלום iPhone שלום", []string{"שלום", "iPhone שלום", "iPhone"})
	if lines[0] != "שלום" || lines[1] != "\u200fiPhone שלום" {
		t.Fatalf("lines = %+q", lines)
	}
	if plain := keepDirection("Hello world", []string{"Hello", "world"}); plain[0] != "Hello" || plain[1] != "world" {
		t.Fatalf("plain lines changed: %+q", plain)
	}
}

func TestDecomposedTextEqualsComposed(t *testing.T) {
	renderer := fallbackTestRenderer(t)
	for composedText, decomposed := range map[string]string{
		"é": "e\u0301", "が": "か\u3099", "한글": "\u1112\u1161\u11ab\u1100\u1173\u11af",
	} {
		if a, b := renderer.measure(composedText, 34, 500), renderer.measure(decomposed, 34, 500); a != b || a == 0 {
			t.Errorf("%q: width %v, decomposed %v", composedText, a, b)
		}
	}
	// No composed form exists: the mark must sit on the letter, not beside it.
	if base, marked := renderer.measure("x", 34, 500), renderer.measure("x\u0304", 34, 500); math.Abs(base-marked) > 3 {
		t.Errorf("x\u0304 is %v wide, x is %v", marked, base)
	}
}

func TestInvisibleNameIsNotRenderable(t *testing.T) {
	renderer := fallbackTestRenderer(t)
	for name, want := range map[string]bool{
		"\u2800\u2800": false, "\u3164": false, "\u200b": false, "\ue000": false,
		"⠓⠊": true, "محمد": true, "한국어": true, "Alice": true,
	} {
		if got := renderer.hasRenderableGlyph(name, 34, 600); got != want {
			t.Errorf("hasRenderableGlyph(%+q) = %t, want %t", name, got, want)
		}
	}
}

// Two cards render at once in production with the same cached faces. Run with
// -race; the output comparison also catches glyphs swapped between cards.
func TestConcurrentRendersAreIndependent(t *testing.T) {
	renderer := fallbackTestRenderer(t)
	render := func() string {
		data, err := renderer.Render(context.Background(), &model.Tweet{
			ID: "1", Text: "Hello 世界 한국어 العربية हिन्दी ◕‿◕", Author: model.Author{Name: "A", ScreenName: "a"},
		}, "https://x.com/a/status/1")
		if err != nil {
			t.Error(err)
		}
		return string(data)
	}
	want := render()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if render() != want {
				t.Error("concurrent render differs")
			}
		})
	}
	wg.Wait()
}
