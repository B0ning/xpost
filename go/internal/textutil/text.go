// Package textutil provides the text layout primitives shared by the export
// card and the Telegram rich message: CJK/Latin spacing and UAX #14 line
// breaking.
package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-text/typesetting/segmenter"
)

// SpaceCJK inserts one space between a CJK ideograph/kana/hangul and an ASCII
// letter or digit, in both directions. This is the rule popularised by
// pangu.js: "中文English" reads as "中文 English" without touching punctuation,
// URLs, or existing whitespace.
func SpaceCJK(value string) string {
	if value == "" {
		return ""
	}
	runes := []rune(value)
	var protected []bool
	if spans := findURLs(value); len(spans) > 0 {
		protected = make([]bool, len(runes))
		for _, span := range spans {
			start := utf8.RuneCountInString(value[:span.start])
			end := start + utf8.RuneCountInString(value[span.start:span.end])
			for i := start; i < end && i < len(protected); i++ {
				protected[i] = true
			}
		}
	}
	out := make([]rune, 0, len(runes)+len(runes)/8)
	for i, r := range runes {
		if i > 0 {
			prev := runes[i-1]
			insideURL := protected != nil && protected[i-1] && protected[i]
			if !insideURL && needsSpacing(prev, r) {
				out = append(out, ' ')
			}
		}
		out = append(out, r)
	}
	return string(out)
}

// NeedsCJKSpacing reports whether SpaceCJK inserts a space between left and
// right. Callers that restore URL placeholders use it to keep document
// boundaries spaced without inserting bytes inside a URL.
func NeedsCJKSpacing(left, right rune) bool {
	return needsSpacing(left, right)
}

// needsSpacing reports whether a space belongs between two adjacent runes.
func needsSpacing(left, right rune) bool {
	if unicode.IsSpace(left) || unicode.IsSpace(right) {
		return false
	}
	switch {
	case isIdeograph(left) && isLatinOrDigit(right):
		return true
	case isLatinOrDigit(left) && isIdeograph(right):
		return true
	}
	return false
}

func isLatinOrDigit(r rune) bool {
	switch {
	case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		return true
	}
	return false
}

// isIdeograph covers Han, kana, and hangul: the scripts written without spaces
// between words, which therefore need explicit spacing next to Latin text.
// Punctuation is deliberately excluded: "arXiv，" must never become "arXiv ，".
func isIdeograph(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// Wrap breaks value into lines no wider than maxWidth, measuring with measure.
// Break opportunities come from UAX #14 (Unicode line breaking), so Latin words
// stay whole while CJK text may break between characters; a single word wider
// than the line is split as an emergency measure. Blank source lines are kept as
// "" so paragraph structure survives.
func Wrap(value string, maxWidth float64, measure func(string) float64) []string {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var lines []string
	for _, paragraph := range strings.Split(value, "\n") {
		if strings.TrimSpace(paragraph) == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, wrapParagraph(strings.TrimSpace(paragraph), maxWidth, measure)...)
	}
	return lines
}

func wrapParagraph(paragraph string, maxWidth float64, measure func(string) float64) []string {
	chunks := breakChunks(paragraph)
	var lines []string
	var current strings.Builder
	for _, chunk := range chunks {
		// Trailing spaces hang past the margin and never force a break.
		candidate := current.String()
		trimmed := strings.TrimRight(candidate+chunk, " \t")
		if current.Len() > 0 && measure(trimmed) > maxWidth {
			lines = append(lines, strings.TrimRight(candidate, " \t"))
			current.Reset()
			chunk = strings.TrimLeft(chunk, " \t")
			if chunk == "" {
				continue
			}
		}
		if current.Len() == 0 && measure(strings.TrimRight(chunk, " \t")) > maxWidth {
			// Split only at grapheme boundaries, even if one cluster is wider
			// than the available line. Every iteration consumes a full cluster.
			lines = appendOverflow(lines, chunk, maxWidth, measure)
			continue
		}
		current.WriteString(chunk)
	}
	if tail := strings.TrimRight(current.String(), " \t"); tail != "" {
		lines = append(lines, tail)
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return lines
}

func appendOverflow(lines []string, chunk string, maxWidth float64, measure func(string) float64) []string {
	var seg segmenter.Segmenter
	seg.Init([]rune(strings.TrimRight(chunk, " \t")))
	start := 0
	it := seg.GraphemeIterator()
	for it.Next() {
		g := it.Grapheme()
		if g.OffsetInBytes > start && measure(chunk[start:g.OffsetInBytes+g.LengthInBytes]) > maxWidth {
			lines = append(lines, chunk[start:g.OffsetInBytes])
			start = g.OffsetInBytes
		}
	}
	return append(lines, strings.TrimRight(chunk[start:], " \t"))
}

// breakChunks returns the atomic pieces of one paragraph: breaking is allowed
// only between chunks. Result concatenated equals the input paragraph.
func breakChunks(paragraph string) []string {
	var seg segmenter.Segmenter
	if err := seg.InitWithString(paragraph); err != nil {
		// Invalid UTF-8: fall back to per-rune breaking so nothing is dropped.
		chunks := make([]string, 0, len([]rune(paragraph)))
		for _, r := range paragraph {
			chunks = append(chunks, string(r))
		}
		return chunks
	}
	var chunks []string
	it := seg.LineIterator()
	for it.Next() {
		text := string(it.Line().Text)
		if text == "" {
			continue
		}
		chunks = append(chunks, text)
	}
	return chunks
}

// Segment is one run of a text value: either a URL or the plain text between
// URLs.
type Segment struct {
	Text string
	URL  bool
}

// SplitURLs breaks value into plain-text and URL segments with the same
// detector StripURL uses. URLs stay whole, so a caller can lay them out as
// atomic tokens without touching Wrap's UAX #14 behaviour.
func SplitURLs(value string) []Segment {
	spans := findURLs(value)
	if len(spans) == 0 {
		return []Segment{{Text: value}}
	}
	segments := make([]Segment, 0, len(spans)*2+1)
	last := 0
	for _, span := range spans {
		if span.start > last {
			segments = append(segments, Segment{Text: value[last:span.start]})
		}
		segments = append(segments, Segment{Text: value[span.start:span.end], URL: true})
		last = span.end
	}
	if last < len(value) {
		segments = append(segments, Segment{Text: value[last:]})
	}
	return segments
}
