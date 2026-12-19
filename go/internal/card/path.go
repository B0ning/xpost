package card

import (
	"math"
	"strconv"

	"github.com/fogleman/gg"
)

// The footer uses X's own 24x24 icon geometry instead of font glyphs.
// drawXIcon scales the path to the requested pixel size.
var iconPaths = map[string][]string{
	"heart": {
		"M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z",
	},
	"retweet": {
		"m2 9 3-3 3 3",
		"M13 18H7a2 2 0 0 1-2-2V6",
		"m22 15-3 3-3-3",
		"M11 6h6a2 2 0 0 1 2 2v10",
	},
	"reply": {
		"M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z",
	},
	"views": {
		"M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z",
	},
	"bookmark": {
		"m19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z",
	},
}

func drawXIcon(dc *gg.Context, kind string, x, y, size float64) {
	paths, ok := iconPaths[kind]
	if !ok {
		return
	}
	scale := size / 24
	dc.SetColor(muteColor)
	if kind == "retweet" || kind == "bookmark" {
		dc.SetLineWidth(2 * scale)
		dc.SetLineCapRound()
		dc.SetLineJoinRound()
		for _, d := range paths {
			drawSVGPath(dc, d, x, y, scale)
		}
		dc.Stroke()
		return
	}
	for _, d := range paths {
		drawSVGPath(dc, d, x, y, scale)
	}
	dc.Fill()
}

// drawSVGPath understands the subset of SVG path data used by the X icons:
// M/m, L/l, H/h, V/v, C/c, S/s, Q/q, T/t, A/a, Z/z.
func drawSVGPath(dc *gg.Context, data string, ox, oy, scale float64) {
	p := &svgPathParser{
		data:  data,
		dc:    dc,
		ox:    ox,
		oy:    oy,
		scale: scale,
	}
	p.run()
}

type svgPathParser struct {
	data  string
	pos   int
	dc    *gg.Context
	ox    float64
	oy    float64
	scale float64

	cx, cy float64 // current point in 24x24 space
	sx, sy float64 // subpath start
	ccx    float64 // previous cubic control
	ccy    float64
	qcx    float64 // previous quadratic control
	qcy    float64
	prev   byte
}

func (p *svgPathParser) run() {
	for {
		p.skip()
		if p.pos >= len(p.data) {
			return
		}
		cmd := p.data[p.pos]
		if !isPathCommand(cmd) {
			return
		}
		p.pos++
		switch cmd {
		case 'Z', 'z':
			p.dc.ClosePath()
			p.cx, p.cy = p.sx, p.sy
			p.prev = cmd
		case 'M', 'm':
			first := true
			for p.hasNumber() {
				x, y, ok := p.pair()
				if !ok {
					return
				}
				if cmd == 'm' {
					x += p.cx
					y += p.cy
				}
				if first {
					p.moveTo(x, y)
					p.sx, p.sy = x, y
					first = false
				} else {
					p.lineTo(x, y)
				}
				p.prev = cmd
			}
		case 'L', 'l':
			for p.hasNumber() {
				x, y, ok := p.pair()
				if !ok {
					return
				}
				if cmd == 'l' {
					x += p.cx
					y += p.cy
				}
				p.lineTo(x, y)
				p.prev = cmd
			}
		case 'H', 'h':
			for p.hasNumber() {
				x, ok := p.number()
				if !ok {
					return
				}
				if cmd == 'h' {
					x += p.cx
				}
				p.lineTo(x, p.cy)
				p.prev = cmd
			}
		case 'V', 'v':
			for p.hasNumber() {
				y, ok := p.number()
				if !ok {
					return
				}
				if cmd == 'v' {
					y += p.cy
				}
				p.lineTo(p.cx, y)
				p.prev = cmd
			}
		case 'C', 'c':
			for p.hasNumber() {
				x1, y1, ok1 := p.pair()
				x2, y2, ok2 := p.pair()
				x, y, ok3 := p.pair()
				if !ok1 || !ok2 || !ok3 {
					return
				}
				if cmd == 'c' {
					x1 += p.cx
					y1 += p.cy
					x2 += p.cx
					y2 += p.cy
					x += p.cx
					y += p.cy
				}
				p.cubicTo(x1, y1, x2, y2, x, y)
				p.prev = cmd
			}
		case 'S', 's':
			for p.hasNumber() {
				x2, y2, ok2 := p.pair()
				x, y, ok3 := p.pair()
				if !ok2 || !ok3 {
					return
				}
				x1, y1 := p.cx, p.cy
				if p.prev == 'C' || p.prev == 'c' || p.prev == 'S' || p.prev == 's' {
					x1 = 2*p.cx - p.ccx
					y1 = 2*p.cy - p.ccy
				}
				if cmd == 's' {
					x2 += p.cx
					y2 += p.cy
					x += p.cx
					y += p.cy
				}
				p.cubicTo(x1, y1, x2, y2, x, y)
				p.prev = cmd
			}
		case 'Q', 'q':
			for p.hasNumber() {
				x1, y1, ok1 := p.pair()
				x, y, ok2 := p.pair()
				if !ok1 || !ok2 {
					return
				}
				if cmd == 'q' {
					x1 += p.cx
					y1 += p.cy
					x += p.cx
					y += p.cy
				}
				p.quadraticTo(x1, y1, x, y)
				p.prev = cmd
			}
		case 'T', 't':
			for p.hasNumber() {
				x, y, ok := p.pair()
				if !ok {
					return
				}
				x1, y1 := p.cx, p.cy
				if p.prev == 'Q' || p.prev == 'q' || p.prev == 'T' || p.prev == 't' {
					x1 = 2*p.cx - p.qcx
					y1 = 2*p.cy - p.qcy
				}
				if cmd == 't' {
					x += p.cx
					y += p.cy
				}
				p.quadraticTo(x1, y1, x, y)
				p.prev = cmd
			}
		case 'A', 'a':
			for p.hasNumber() {
				rx, ok1 := p.number()
				ry, ok2 := p.number()
				rot, ok3 := p.number()
				large, ok4 := p.number()
				sweep, ok5 := p.number()
				x, y, ok6 := p.pair()
				if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
					return
				}
				if cmd == 'a' {
					x += p.cx
					y += p.cy
				}
				p.arcTo(rx, ry, rot, large != 0, sweep != 0, x, y)
				p.prev = cmd
			}
		}
	}
}

func (p *svgPathParser) moveTo(x, y float64) {
	p.dc.MoveTo(p.tx(x), p.ty(y))
	p.cx, p.cy = x, y
}

func (p *svgPathParser) lineTo(x, y float64) {
	p.dc.LineTo(p.tx(x), p.ty(y))
	p.cx, p.cy = x, y
}

func (p *svgPathParser) cubicTo(x1, y1, x2, y2, x, y float64) {
	p.dc.CubicTo(p.tx(x1), p.ty(y1), p.tx(x2), p.ty(y2), p.tx(x), p.ty(y))
	p.ccx, p.ccy = x2, y2
	p.cx, p.cy = x, y
}

func (p *svgPathParser) quadraticTo(x1, y1, x, y float64) {
	p.dc.QuadraticTo(p.tx(x1), p.ty(y1), p.tx(x), p.ty(y))
	p.qcx, p.qcy = x1, y1
	p.cx, p.cy = x, y
}

func (p *svgPathParser) tx(x float64) float64 { return p.ox + x*p.scale }
func (p *svgPathParser) ty(y float64) float64 { return p.oy + y*p.scale }

func (p *svgPathParser) skip() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r', ',':
			p.pos++
		default:
			return
		}
	}
}

func (p *svgPathParser) hasNumber() bool {
	p.skip()
	if p.pos >= len(p.data) {
		return false
	}
	c := p.data[p.pos]
	return c == '-' || c == '+' || c == '.' || (c >= '0' && c <= '9')
}

func (p *svgPathParser) number() (float64, bool) {
	p.skip()
	start := p.pos
	if p.pos < len(p.data) && (p.data[p.pos] == '-' || p.data[p.pos] == '+') {
		p.pos++
	}
	digits := false
	for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
		p.pos++
		digits = true
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
			digits = true
		}
	}
	if !digits {
		p.pos = start
		return 0, false
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '-' || p.data[p.pos] == '+') {
			p.pos++
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	value, err := strconv.ParseFloat(p.data[start:p.pos], 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func (p *svgPathParser) pair() (float64, float64, bool) {
	x, okX := p.number()
	if !okX {
		return 0, 0, false
	}
	y, okY := p.number()
	if !okY {
		return 0, 0, false
	}
	return x, y, true
}

// arcTo follows the SVG implementation notes: endpoint parameterization is
// converted to center parameterization, then split into cubic segments.
func (p *svgPathParser) arcTo(rx, ry, rotation float64, largeArc, sweep bool, x, y float64) {
	x1, y1 := p.cx, p.cy
	if x1 == x && y1 == y {
		return
	}
	rx, ry = math.Abs(rx), math.Abs(ry)
	if rx == 0 || ry == 0 {
		p.lineTo(x, y)
		return
	}
	phi := rotation * math.Pi / 180
	cosPhi, sinPhi := math.Cos(phi), math.Sin(phi)
	dx, dy := (x1-x)/2, (y1-y)/2
	x1p := cosPhi*dx + sinPhi*dy
	y1p := -sinPhi*dx + cosPhi*dy

	lambda := x1p*x1p/(rx*rx) + y1p*y1p/(ry*ry)
	if lambda > 1 {
		scale := math.Sqrt(lambda)
		rx *= scale
		ry *= scale
	}

	num := rx*rx*ry*ry - rx*rx*y1p*y1p - ry*ry*x1p*x1p
	den := rx*rx*y1p*y1p + ry*ry*x1p*x1p
	coef := 0.0
	if den != 0 && num > 0 {
		coef = math.Sqrt(num / den)
	}
	if largeArc == sweep {
		coef = -coef
	}
	cxp := coef * rx * y1p / ry
	cyp := -coef * ry * x1p / rx
	cx := cosPhi*cxp - sinPhi*cyp + (x1+x)/2
	cy := sinPhi*cxp + cosPhi*cyp + (y1+y)/2

	ux := (x1p - cxp) / rx
	uy := (y1p - cyp) / ry
	vx := (-x1p - cxp) / rx
	vy := (-y1p - cyp) / ry
	theta1 := math.Atan2(uy, ux)
	dtheta := math.Atan2(ux*vy-uy*vx, ux*vx+uy*vy)
	if !sweep && dtheta > 0 {
		dtheta -= 2 * math.Pi
	}
	if sweep && dtheta < 0 {
		dtheta += 2 * math.Pi
	}
	segments := int(math.Ceil(math.Abs(dtheta) / (math.Pi / 2)))
	if segments < 1 {
		segments = 1
	}
	delta := dtheta / float64(segments)
	k := 4.0 / 3.0 * math.Tan(delta/4)

	point := func(angle float64) (float64, float64) {
		ex := rx * math.Cos(angle)
		ey := ry * math.Sin(angle)
		return cx + cosPhi*ex - sinPhi*ey, cy + sinPhi*ex + cosPhi*ey
	}
	derivative := func(angle float64) (float64, float64) {
		ex := -rx * math.Sin(angle)
		ey := ry * math.Cos(angle)
		return cosPhi*ex - sinPhi*ey, sinPhi*ex + cosPhi*ey
	}

	for i := range segments {
		a1 := theta1 + float64(i)*delta
		a2 := a1 + delta
		x0, y0 := point(a1)
		x2, y2 := point(a2)
		d0x, d0y := derivative(a1)
		d2x, d2y := derivative(a2)
		if i == 0 {
			p.dc.LineTo(p.tx(x0), p.ty(y0))
		}
		p.dc.CubicTo(
			p.tx(x0+k*d0x), p.ty(y0+k*d0y),
			p.tx(x2-k*d2x), p.ty(y2-k*d2y),
			p.tx(x2), p.ty(y2),
		)
	}
	p.cx, p.cy = x, y
}

func isPathCommand(c byte) bool {
	switch c {
	case 'M', 'm', 'L', 'l', 'H', 'h', 'V', 'v',
		'C', 'c', 'S', 's', 'Q', 'q', 'T', 't',
		'A', 'a', 'Z', 'z':
		return true
	}
	return false
}
