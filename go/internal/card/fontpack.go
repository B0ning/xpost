package card

import (
	"archive/zip"
	_ "embed"
	"image"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	shapefont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/font/opentype"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// Generated offline by scripts/build-card-fonts.py; the archive carries the OFL
// notice of every family. It is embedded rather than configured, so a deployment
// cannot lose the scripts that the configured fonts do not contain.
//
//go:embed fonts.bin
var fontPackData string

type runeSpan struct {
	lo, hi rune
	font   *packFont
}

type runeSpans []runeSpan

func (s runeSpans) find(r rune) *packFont {
	index, ok := slices.BinarySearchFunc(s, r, func(span runeSpan, r rune) int {
		switch {
		case span.hi < r:
			return -1
		case span.lo > r:
			return 1
		default:
			return 0
		}
	})
	if !ok {
		return nil
	}
	return s[index].font
}

func (s runeSpans) byName(name string) *packFont {
	for _, span := range s {
		if span.font.name == name {
			return span.font
		}
	}
	return nil
}

// packFont is one embedded family, decompressed on first use.
type packFont struct {
	name    string
	covered runeSpans
	load    func() *shapefont.Font
	// faces pools go-text faces, which cache lookups and are not concurrency-safe.
	faces sync.Pool
}

func (f *packFont) covers(r rune) bool { return f.covered.find(r) != nil }

func (f *packFont) withFace(use func(*shapefont.Face)) bool {
	parsed := f.load()
	if parsed == nil {
		return false
	}
	face, _ := f.faces.Get().(*shapefont.Face)
	if face == nil {
		face = shapefont.NewFace(parsed)
	}
	defer f.faces.Put(face)
	use(face)
	return true
}

// fontPack returns the owner of every code point in the embedded families.
var fontPack = sync.OnceValue(func() runeSpans {
	archive, err := zip.NewReader(strings.NewReader(fontPackData), int64(len(fontPackData)))
	if err != nil {
		return nil
	}
	read := func(name string) []byte {
		file, err := archive.Open(name)
		if err != nil {
			return nil
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return nil
		}
		return data
	}
	var owners runeSpans
	for line := range strings.Lines(string(read("index.txt"))) {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		family := &packFont{name: fields[0]}
		family.covered = parseSpans(fields[2], family)
		family.load = sync.OnceValue(func() *shapefont.Font {
			face, err := shapefont.ParseTTF(strings.NewReader(string(read(family.name + ".ttf"))))
			if err != nil {
				return nil
			}
			return face.Font
		})
		owners = append(owners, parseSpans(fields[1], family)...)
	}
	slices.SortFunc(owners, func(a, b runeSpan) int { return int(a.lo - b.lo) })
	return owners
})

func parseSpans(list string, family *packFont) runeSpans {
	var spans runeSpans
	for item := range strings.SplitSeq(list, ",") {
		first, last, ranged := strings.Cut(item, "-")
		if !ranged {
			last = first
		}
		lo, errLo := strconv.ParseUint(first, 16, 32)
		hi, errHi := strconv.ParseUint(last, 16, 32)
		if errLo == nil && errHi == nil {
			spans = append(spans, runeSpan{lo: rune(lo), hi: rune(hi), font: family})
		}
	}
	return spans
}

// packFace draws single code points from the embedded families. It allocates
// each mask, so unlike opentype.Face it may be shared between renders.
type packFace struct{ size float64 }

func (f packFace) Close() error { return nil }

func (f packFace) Kern(rune, rune) fixed.Int26_6 { return 0 }

func (f packFace) Metrics() font.Metrics { return font.Metrics{} }

func (f packFace) glyph(r rune, use func(face *shapefont.Face, gid shapefont.GID, scale float64)) bool {
	family := fontPack().find(r)
	if family == nil {
		return false
	}
	found := false
	family.withFace(func(face *shapefont.Face) {
		gid, ok := face.NominalGlyph(r)
		if !ok {
			return
		}
		found = true
		use(face, gid, f.size/float64(face.Upem()))
	})
	return found
}

func (f packFace) GlyphAdvance(r rune) (advance fixed.Int26_6, ok bool) {
	ok = f.glyph(r, func(face *shapefont.Face, gid shapefont.GID, scale float64) {
		advance = toFixed(float64(face.HorizontalAdvance(gid)) * scale)
	})
	return advance, ok
}

func (f packFace) GlyphBounds(r rune) (bounds fixed.Rectangle26_6, advance fixed.Int26_6, ok bool) {
	ok = f.glyph(r, func(face *shapefont.Face, gid shapefont.GID, scale float64) {
		advance = toFixed(float64(face.HorizontalAdvance(gid)) * scale)
		if box, inked := outlineBounds(face, gid); inked {
			bounds = fixed.Rectangle26_6{
				Min: fixed.Point26_6{X: toFixed(box.minX * scale), Y: toFixed(-box.maxY * scale)},
				Max: fixed.Point26_6{X: toFixed(box.maxX * scale), Y: toFixed(-box.minY * scale)},
			}
		}
	})
	return bounds, advance, ok
}

func (f packFace) Glyph(dot fixed.Point26_6, r rune) (rect image.Rectangle, mask image.Image, at image.Point, advance fixed.Int26_6, ok bool) {
	ok = f.glyph(r, func(face *shapefont.Face, gid shapefont.GID, scale float64) {
		advance = toFixed(float64(face.HorizontalAdvance(gid)) * scale)
		x, y := float64(dot.X)/64, float64(dot.Y)/64
		box, inked := outlineBounds(face, gid)
		if !inked {
			mask = image.NewAlpha(image.Rectangle{})
			return
		}
		rect = image.Rect(
			int(math.Floor(x+box.minX*scale)), int(math.Floor(y-box.maxY*scale)),
			int(math.Ceil(x+box.maxX*scale)), int(math.Ceil(y-box.minY*scale)),
		)
		raster := vector.NewRasterizer(rect.Dx(), rect.Dy())
		originX, originY := x-float64(rect.Min.X), y-float64(rect.Min.Y)
		point := func(p opentype.SegmentPoint) (float32, float32) {
			return float32(originX + float64(p.X)*scale), float32(originY - float64(p.Y)*scale)
		}
		outline, _ := face.GlyphDataOutline(gid)
		for _, segment := range outline.Segments {
			ax, ay := point(segment.Args[0])
			bx, by := point(segment.Args[1])
			cx, cy := point(segment.Args[2])
			switch segment.Op {
			case opentype.SegmentOpMoveTo:
				raster.ClosePath()
				raster.MoveTo(ax, ay)
			case opentype.SegmentOpLineTo:
				raster.LineTo(ax, ay)
			case opentype.SegmentOpQuadTo:
				raster.QuadTo(ax, ay, bx, by)
			case opentype.SegmentOpCubeTo:
				raster.CubeTo(ax, ay, bx, by, cx, cy)
			}
		}
		raster.ClosePath()
		alpha := image.NewAlpha(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		raster.Draw(alpha, alpha.Bounds(), image.Opaque, image.Point{})
		mask = alpha
	})
	return rect, mask, at, advance, ok
}

type outlineBox struct{ minX, minY, maxX, maxY float64 }

// outlineBounds encloses every control point, in font units with Y up.
func outlineBounds(face *shapefont.Face, gid shapefont.GID) (outlineBox, bool) {
	outline, _ := face.GlyphDataOutline(gid)
	box := outlineBox{minX: math.Inf(1), minY: math.Inf(1), maxX: math.Inf(-1), maxY: math.Inf(-1)}
	for _, segment := range outline.Segments {
		for _, p := range segment.ArgsSlice() {
			x, y := float64(p.X), float64(p.Y)
			box.minX, box.maxX = min(box.minX, x), max(box.maxX, x)
			box.minY, box.maxY = min(box.minY, y), max(box.maxY, y)
		}
	}
	return box, box.maxX > box.minX && box.maxY > box.minY
}

func toFixed(value float64) fixed.Int26_6 { return fixed.Int26_6(math.Round(value * 64)) }

// codePointFace ends every font chain. It shows a visible character that no font
// contains as a box with its code point, so content is never dropped silently.
type codePointFace struct{ size float64 }

// hexDigits are 3x5 bitmaps, one row per octal digit, top row first.
var hexDigits = [16][5]uint8{
	{7, 5, 5, 5, 7}, {2, 6, 2, 2, 7}, {7, 1, 7, 4, 7}, {7, 1, 7, 1, 7},
	{5, 5, 7, 1, 1}, {7, 4, 7, 1, 7}, {7, 4, 7, 5, 7}, {7, 1, 1, 2, 2},
	{7, 5, 7, 5, 7}, {7, 5, 7, 1, 7}, {7, 5, 7, 5, 5}, {6, 5, 6, 5, 6},
	{7, 4, 4, 4, 7}, {6, 5, 5, 5, 6}, {7, 4, 7, 4, 7}, {7, 4, 7, 4, 4},
}

// invisible reports characters that correctly have no image of their own.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Zl, unicode.Zp,
		unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

func (f codePointFace) Close() error { return nil }

func (f codePointFace) Kern(rune, rune) fixed.Int26_6 { return 0 }

func (f codePointFace) Metrics() font.Metrics { return font.Metrics{} }

// layout returns the cell size of one bitmap pixel, the digits per row and the
// box relative to the dot. Two rows hold four digits, or six beyond the BMP.
func (f codePointFace) layout(r rune) (pixel, columns int, box image.Rectangle) {
	pixel = max(int(math.Round(f.size/17)), 1)
	columns = 2
	if r > 0xffff {
		columns = 3
	}
	width, height := (4*columns+3)*pixel, 15*pixel
	top := -int(math.Round(f.size*0.36)) - height/2
	return pixel, columns, image.Rect(pixel, top, pixel+width, top+height)
}

func (f codePointFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	if invisible(r) {
		return 0, false
	}
	if unicode.Is(unicode.Zs, r) {
		return toFixed(f.size * 0.3), true
	}
	pixel, _, box := f.layout(r)
	return fixed.I(box.Max.X + pixel), true
}

func (f codePointFace) GlyphBounds(r rune) (fixed.Rectangle26_6, fixed.Int26_6, bool) {
	advance, ok := f.GlyphAdvance(r)
	if !ok || unicode.Is(unicode.Zs, r) {
		return fixed.Rectangle26_6{}, advance, ok
	}
	_, _, box := f.layout(r)
	return fixed.R(box.Min.X, box.Min.Y, box.Max.X, box.Max.Y), advance, true
}

func (f codePointFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	advance, ok := f.GlyphAdvance(r)
	if !ok || unicode.Is(unicode.Zs, r) {
		return image.Rectangle{}, image.NewAlpha(image.Rectangle{}), image.Point{}, advance, ok
	}
	pixel, columns, box := f.layout(r)
	mask := image.NewAlpha(image.Rect(0, 0, box.Dx(), box.Dy()))
	wide, high := box.Dx()/pixel, box.Dy()/pixel
	set := func(column, row int) {
		for y := row * pixel; y < (row+1)*pixel; y++ {
			for x := column * pixel; x < (column+1)*pixel; x++ {
				mask.Pix[mask.PixOffset(x, y)] = 0xff
			}
		}
	}
	for column := range wide {
		set(column, 0)
		set(column, high-1)
	}
	for row := range high {
		set(0, row)
		set(wide-1, row)
	}
	for position := range 2 * columns {
		digit := hexDigits[r>>(4*(2*columns-1-position))&0xf]
		left, top := 2+4*(position%columns), 2+6*(position/columns)
		for row, bits := range digit {
			for column := range 3 {
				if bits>>(2-column)&1 == 1 {
					set(left+column, top+row)
				}
			}
		}
	}
	return box.Add(image.Pt(dot.X.Round(), dot.Y.Round())), mask, image.Point{}, advance, true
}
