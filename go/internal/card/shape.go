package card

import (
	"math"
	"slices"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/fogleman/gg"
	textbidi "github.com/go-text/typesetting/bidi"
	"github.com/go-text/typesetting/di"
	shapefont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/font/opentype"
	"github.com/go-text/typesetting/language"
	"github.com/go-text/typesetting/segmenter"
	"github.com/go-text/typesetting/shaping"
	"golang.org/x/image/font"
	"golang.org/x/text/unicode/bidi"
	"golang.org/x/text/unicode/norm"
)

// needsShaping reports text that one glyph per code point, left to right, gets
// wrong: right-to-left and joining scripts, conjuncts, and combining marks.
// Everything else keeps the plain path and its exact metrics.
func needsShaping(value string) bool {
	for _, r := range value {
		if complexRune(r) {
			return true
		}
	}
	return false
}

func complexRune(r rune) bool {
	if r < 0x300 {
		return false
	}
	properties, _ := bidi.LookupRune(r)
	switch properties.Class() {
	case bidi.R, bidi.AL, bidi.AN, bidi.RLE, bidi.RLO, bidi.RLI:
		return true
	}
	if invisible(r) {
		return false
	}
	switch language.LookupScript(r) {
	case language.Latin, language.Greek, language.Cyrillic, language.Han, language.Hiragana,
		language.Katakana, language.Bopomofo, language.Common, language.Inherited, language.Unknown:
		return unicode.Is(unicode.M, r)
	case language.Hangul:
		// Precomposed syllables stand alone; conjoining jamo do not.
		return r < 0x3130 || r >= 0xa960 && r < 0xa980 || r >= 0xd7b0 && r < 0xd800
	default:
		return true
	}
}

// textPiece is a visually contiguous part of a line with one way of drawing it.
type textPiece struct {
	start, end int // rune offsets
	rtl        bool
	emoji      bool
	glyph      glyphLocation
	font       *packFont // nil draws plain text through the ordinary chain
}

var shapers = sync.Pool{New: func() any { return new(shaping.HarfbuzzShaper) }}

// layoutShaped is layoutText for lines that need shaping. It resolves the visual
// order of the whole line first, then shapes each run with the embedded family
// of its script; other text in the line is drawn exactly as on the plain path.
func layoutShaped(dc *gg.Context, face font.Face, value string, x, baseline, size float64) float64 {
	text := []rune(value)
	advance := 0.0
	for _, piece := range visualPieces(text) {
		at := x + advance
		switch {
		case piece.emoji:
			drawEmoji(dc, piece.glyph, string(text[piece.start:piece.end]), at, baseline, size)
			advance += size
		case piece.font != nil:
			advance += drawShaped(dc, piece, text, at, baseline, size)
		default:
			advance += drawPlain(dc, face, string(text[piece.start:piece.end]), at, baseline)
		}
	}
	return advance
}

// visualPieces splits a line into pieces ordered from left to right.
func visualPieces(text []rune) []textPiece {
	var paragraph textbidi.Paragraph
	runs := paragraph.Segment(text, textbidi.Neutral)
	type level struct {
		start, end int
		level      textbidi.Level
	}
	levels := make([]level, runs.NumRuns())
	highest := textbidi.Level(0)
	for i := range levels {
		run := runs.Run(i)
		levels[i] = level{run.Start, run.End, run.Level}
		highest = max(highest, run.Level)
	}
	slices.SortFunc(levels, func(a, b level) int { return a.start - b.start })
	// Unicode rule L2: reverse every sequence at or above each level.
	for current := highest; current > 0; current-- {
		for i := 0; i < len(levels); i++ {
			end := i
			for end < len(levels) && levels[end].level >= current {
				end++
			}
			slices.Reverse(levels[i:end])
			i = max(i, end)
		}
	}
	var pieces []textPiece
	for _, run := range levels {
		logical := splitRun(text, run.start, run.end, run.level%2 == 1)
		if run.level%2 == 1 {
			slices.Reverse(logical)
		}
		pieces = append(pieces, logical...)
	}
	return pieces
}

// splitRun divides one directional run, in logical order, by drawing method.
func splitRun(text []rune, start, end int, rtl bool) []textPiece {
	var pieces []textPiece
	var current *packFont
	add := func(from, to int, family *packFont) {
		if last := len(pieces) - 1; last >= 0 && !pieces[last].emoji && pieces[last].font == family &&
			(family != nil || !rtl) { // plain clusters are reversed one by one
			pieces[last].end = to
			return
		}
		pieces = append(pieces, textPiece{start: from, end: to, rtl: rtl, font: family})
	}
	run := string(text[start:end])
	emoji := mayHaveEmoji(run)
	var seg segmenter.Segmenter
	seg.Init(text[start:end])
	offset := 0 // bytes into run
	skip := 0
	for it := seg.GraphemeIterator(); it.Next(); {
		cluster := it.Grapheme().Text
		from := start + it.Grapheme().Offset
		if from < skip {
			offset += len(string(cluster))
			continue
		}
		if emoji {
			if length, glyph, _, ok := emojiPackMatcher().matchAt(run, offset); ok {
				to := from + utf8.RuneCountInString(run[offset:offset+length])
				pieces = append(pieces, textPiece{start: from, end: to, emoji: true, glyph: glyph})
				if to < from+len(cluster) {
					add(to, from+len(cluster), nil)
				}
				skip = to
				offset += len(string(cluster))
				continue
			}
		}
		offset += len(string(cluster))
		current = clusterFont(cluster, current, rtl)
		add(from, from+len(cluster), current)
	}
	return pieces
}

// clusterFont picks the embedded family for a grapheme cluster, or nil for the
// plain path. A base letter and its marks always share one font. Neutral
// characters stay with the run before them, which keeps its spacing and, from
// right to left, mirrors its brackets.
func clusterFont(cluster []rune, current *packFont, rtl bool) *packFont {
	covers := func(family *packFont) bool {
		for _, r := range cluster {
			if !invisible(r) && !family.covers(r) {
				return false
			}
		}
		return true
	}
	shaped := rtl
	for _, r := range cluster {
		shaped = shaped || complexRune(r)
	}
	if !shaped {
		script := language.LookupScript(cluster[0])
		if current != nil && (script == language.Common || script == language.Inherited) && covers(current) {
			return current
		}
		return nil
	}
	if current != nil && covers(current) {
		return current
	}
	for _, r := range cluster {
		if family := fontPack().find(r); family != nil && covers(family) {
			return family
		}
	}
	// Marks on Latin, Greek and Cyrillic letters, and punctuation that opens a
	// right-to-left run, come from the general family.
	if family := generalFont(); family != nil && covers(family) {
		return family
	}
	return nil
}

// generalFont is the embedded family that keeps its whole alphabet.
var generalFont = sync.OnceValue(func() *packFont { return fontPack().byName("notosans") })

// runScript returns the first specific script of a run.
func runScript(run []rune) language.Script {
	for _, r := range run {
		if script := language.LookupScript(r); script != language.Common && script != language.Inherited && script != language.Unknown {
			return script
		}
	}
	return language.Common
}

func drawShaped(dc *gg.Context, piece textPiece, text []rune, x, baseline, size float64) float64 {
	direction := di.DirectionLTR
	if piece.rtl {
		direction = di.DirectionRTL
	}
	width := 0.0
	piece.font.withFace(func(face *shapefont.Face) {
		shaper := shapers.Get().(*shaping.HarfbuzzShaper)
		defer shapers.Put(shaper)
		output := shaper.ShapeNoExtents(shaping.Input{
			Text: text, RunStart: piece.start, RunEnd: piece.end, Direction: direction,
			Face: face, Size: toFixed(size), Script: runScript(text[piece.start:piece.end]), Language: language.NewLanguage("und"),
		})
		scale := size / float64(face.Upem())
		for _, glyph := range output.Glyphs {
			if dc != nil {
				traceOutline(dc, face, glyph.GlyphID,
					x+width+float64(glyph.XOffset)/64, baseline-float64(glyph.YOffset)/64, scale)
			}
			width += float64(glyph.Advance) / 64
		}
		if dc != nil {
			dc.Fill()
		}
	})
	return math.Max(width, 0)
}

// traceOutline appends one glyph to the current path of dc.
func traceOutline(dc *gg.Context, face *shapefont.Face, gid shapefont.GID, x, y, scale float64) {
	outline, _ := face.GlyphDataOutline(gid)
	point := func(p opentype.SegmentPoint) (float64, float64) {
		return x + float64(p.X)*scale, y - float64(p.Y)*scale
	}
	for i, segment := range outline.Segments {
		ax, ay := point(segment.Args[0])
		bx, by := point(segment.Args[1])
		cx, cy := point(segment.Args[2])
		switch segment.Op {
		case opentype.SegmentOpMoveTo:
			if i > 0 {
				dc.ClosePath()
			}
			dc.MoveTo(ax, ay)
		case opentype.SegmentOpLineTo:
			dc.LineTo(ax, ay)
		case opentype.SegmentOpQuadTo:
			dc.QuadraticTo(ax, ay, bx, by)
		case opentype.SegmentOpCubeTo:
			dc.CubicTo(ax, ay, bx, by, cx, cy)
		}
	}
	if len(outline.Segments) > 0 {
		dc.ClosePath()
	}
}

// keepDirection makes every line wrapped from one paragraph use the direction of
// that paragraph. An invisible mark is added only where a line on its own would
// resolve differently, for example when it starts with a Latin word.
func keepDirection(paragraph string, lines []string) []string {
	if !needsShaping(paragraph) {
		return lines
	}
	want := firstStrong(paragraph)
	mark := "\u200e"
	if want == bidi.R {
		mark = "\u200f"
	}
	for i, line := range lines {
		if line != "" && firstStrong(line) != want && needsShaping(mark+line) {
			lines[i] = mark + line
		}
	}
	return lines
}

func firstStrong(value string) bidi.Class {
	for _, r := range value {
		properties, _ := bidi.LookupRune(r)
		switch properties.Class() {
		case bidi.L:
			return bidi.L
		case bidi.R, bidi.AL:
			return bidi.R
		}
	}
	return bidi.L
}

// composed applies canonical composition: decomposed accents, kana and Hangul,
// and compatibility ideographs then use the glyph of their single code point.
func composed(value string) string {
	if norm.NFC.IsNormalString(value) {
		return value
	}
	return norm.NFC.String(value)
}
