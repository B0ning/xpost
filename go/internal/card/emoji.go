package card

import (
	_ "embed"
	"encoding/binary"
	"image"
	"image/png"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/fogleman/gg"
	"github.com/go-text/typesetting/segmenter"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
)

// Generated offline by scripts/build-card-emoji.py. The OFL notice precedes
// the length-prefixed UTF-8 keys and little-endian PNG offset/length pairs.
//
//go:embed emoji.bin
var emojiPack string

type glyphLocation struct{ offset, length uint32 }

var emojiIndex = sync.OnceValue(func() map[string]glyphLocation {
	index := make(map[string]glyphLocation, 5100)
	_, data, _ := strings.Cut(emojiPack, "\x00")
	for data[0] != 0 {
		n := int(data[0])
		entry := []byte(data[n+1 : n+9])
		index[data[1:n+1]] = glyphLocation{binary.LittleEndian.Uint32(entry), binary.LittleEndian.Uint32(entry[4:])}
		data = data[n+9:]
	}
	base := uint32(len(emojiPack) - len(data) + 1)
	for key, ref := range index {
		ref.offset += base
		index[key] = ref
	}
	return index
})

type emojiMatcher struct {
	index   map[string]glyphLocation
	lengths map[rune][]int
}

var emojiPackMatcher = sync.OnceValue(func() *emojiMatcher {
	index := emojiIndex()
	byRune := map[rune]map[int]bool{}
	for key := range index {
		first, _ := utf8.DecodeRuneInString(key)
		if first == utf8.RuneError {
			continue
		}
		if byRune[first] == nil {
			byRune[first] = map[int]bool{}
		}
		byRune[first][len(key)] = true
	}
	lengths := make(map[rune][]int, len(byRune))
	for first, seen := range byRune {
		list := make([]int, 0, len(seen))
		for length := range seen {
			list = append(list, length)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(list)))
		lengths[first] = list
	}
	return &emojiMatcher{index: index, lengths: lengths}
})

// matchAt finds the longest embedded sequence at byte offset pos. For a bare
// symbol such as ❤ it falls back to its VS16 form unless U+FE0E explicitly
// requests text presentation.
func (m *emojiMatcher) matchAt(value string, pos int) (length int, glyph glyphLocation, runeSize int, ok bool) {
	first, runeSize := utf8.DecodeRuneInString(value[pos:])
	for _, size := range m.lengths[first] {
		if pos+size > len(value) {
			continue
		}
		if glyph, found := m.index[value[pos:pos+size]]; found {
			return size, glyph, runeSize, true
		}
	}
	if (first >= 0x2300 && first <= 0x2bff) || (first >= 0x1f000 && first <= 0x1faff) {
		next, _ := utf8.DecodeRuneInString(value[pos+runeSize:])
		if next != 0xfe0e {
			if glyph, found := m.index[string(first)+"\ufe0f"]; found {
				return runeSize, glyph, runeSize, true
			}
		}
	}
	return runeSize, glyphLocation{}, runeSize, false
}

// The fixed-size cache holds up to 128 decoded 48x48 RGBA images (~1.13 MiB).
// Aliases resolving to the same glyph share its pixels, regardless of font size.
var emojiCache = struct {
	sync.Mutex
	images map[uint32]image.Image
	order  [128]uint32
	next   int
}{images: make(map[uint32]image.Image)}

func (g glyphLocation) image() image.Image {
	c := &emojiCache
	c.Lock()
	defer c.Unlock()
	if img := c.images[g.offset]; img != nil {
		return img
	}
	img, err := png.Decode(strings.NewReader(emojiPack[g.offset : g.offset+g.length]))
	if err != nil {
		return nil
	}
	delete(c.images, c.order[c.next])
	c.images[g.offset] = img
	c.order[c.next] = g.offset
	c.next = (c.next + 1) % len(c.order)
	return img
}

// Skip segmentation and index initialization for ordinary text, including CJK.
func mayHaveEmoji(value string) bool {
	for _, ch := range value {
		if ch >= 0x1f000 && ch <= 0x1faff || ch >= 0x2300 && ch <= 0x2bff || ch == 0xfe0f || ch == 0x20e3 {
			return true
		}
	}
	return false
}

// layoutText measures and optionally paints the same runs. A color glyph has
// one em of advance. Plain spans retain their original kerning and fallback.
func layoutText(dc *gg.Context, face font.Face, value string, x, baseline, size float64) float64 {
	value = composed(value)
	if needsShaping(value) {
		return layoutShaped(dc, face, value, x, baseline, size)
	}
	advance := 0.0
	if !mayHaveEmoji(value) {
		return drawPlain(dc, face, value, x, baseline)
	}
	matcher := emojiPackMatcher()
	start := 0
	for pos := 0; pos < len(value); {
		length, glyph, runeSize, ok := matcher.matchAt(value, pos)
		if !ok {
			pos += runeSize
			continue
		}
		advance += drawPlain(dc, face, value[start:pos], x+advance, baseline)
		drawEmoji(dc, glyph, value[pos:pos+length], x+advance, baseline, size)
		advance += size
		pos += length
		start = pos
	}
	return advance + drawPlain(dc, face, value[start:], x+advance, baseline)
}

func drawPlain(dc *gg.Context, face font.Face, span string, x, baseline float64) float64 {
	if span == "" {
		return 0
	}
	if dc != nil {
		dc.DrawString(span, x, baseline)
	}
	return float64(font.MeasureString(face, span)) / 64
}

func drawEmoji(dc *gg.Context, glyph glyphLocation, span string, x, baseline, size float64) {
	if dc == nil {
		return
	}
	left, top := int(math.Round(x)), int(math.Round(baseline-size*0.84))
	side := int(math.Round(size))
	dst := image.Rect(left, top, left+side, top+side)
	if !dst.Overlaps(dc.Image().Bounds()) {
		return
	}
	if img := glyph.image(); img != nil {
		xdraw.BiLinear.Scale(dc.Image().(*image.RGBA), dst, img, img.Bounds(), xdraw.Over, nil)
	} else {
		dc.DrawString(span, x, baseline)
	}
}

// clusterPrefix takes at most limit runes without splitting joined emoji.
// Grapheme boundaries outside emoji come from the segmenter; emoji sequences
// come from the embedded pack so adjacent ZWJ clusters cannot be mis-split.
func clusterPrefix(value string, limit int) string {
	runes := []rune(value)
	if limit <= 0 {
		return ""
	}
	if limit >= len(runes) {
		return value
	}
	if !mayHaveEmoji(value) && !needsShaping(value) {
		return string(runes[:limit])
	}
	matcher := emojiPackMatcher()
	boundaries := map[int]int{}
	var seg segmenter.Segmenter
	if seg.InitWithString(value) == nil {
		it := seg.GraphemeIterator()
		for it.Next() {
			cluster := it.Grapheme()
			boundaries[cluster.OffsetInBytes] = cluster.OffsetInBytes + cluster.LengthInBytes
		}
	}
	used, pos := 0, 0
	for pos < len(value) {
		length, _, runeSize, ok := matcher.matchAt(value, pos)
		end := pos + runeSize
		if ok {
			end = pos + length
		} else if next, found := boundaries[pos]; found {
			end = next
		}
		count := utf8.RuneCountInString(value[pos:end])
		if used+count > limit {
			return value[:pos]
		}
		used += count
		pos = end
	}
	return value
}
