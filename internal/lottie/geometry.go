package lottie

import (
	"math"
	"strconv"
	"strings"
)

type point struct{ x, y float64 }

func (p point) add(q point) point { return point{p.x + q.x, p.y + q.y} }
func (p point) sub(q point) point { return point{p.x - q.x, p.y - q.y} }

// toward is the point k of the way from p to q.
func (p point) toward(q point, k float64) point {
	return point{p.x + (q.x-p.x)*k, p.y + (q.y-p.y)*k}
}

// matrix is SVG's matrix(a b c d e f).
type matrix [6]float64

var identity = matrix{1, 0, 0, 1, 0, 0}

func (m matrix) apply(p point) point {
	return point{m[0]*p.x + m[2]*p.y + m[4], m[1]*p.x + m[3]*p.y + m[5]}
}

// mul is the matrix that does n first and then m.
func (m matrix) mul(n matrix) matrix {
	return matrix{
		m[0]*n[0] + m[2]*n[1], m[1]*n[0] + m[3]*n[1],
		m[0]*n[2] + m[2]*n[3], m[1]*n[2] + m[3]*n[3],
		m[0]*n[4] + m[2]*n[5] + m[4], m[1]*n[4] + m[3]*n[5] + m[5],
	}
}

func (m matrix) det() float64 { return m[0]*m[3] - m[1]*m[2] }

// flat reports a matrix that squeezes everything onto a line or a point, so
// what it is applied to draws nothing.
func (m matrix) flat() bool { return math.Abs(m.det()) < 1e-12 }

func (m matrix) inverse() matrix {
	d := m.det()
	return matrix{m[3] / d, -m[1] / d, -m[2] / d, m[0] / d,
		(m[2]*m[5] - m[3]*m[4]) / d, (m[1]*m[4] - m[0]*m[5]) / d}
}

// parts splits m into the moves a Lottie transform makes, in its order: a
// scale, a skew along x, a rotation (both in degrees) and a shift.
func (m matrix) parts() (scaleX, scaleY, skew, rotate float64) {
	scaleX = math.Hypot(m[0], m[1])
	scaleY = m.det() / scaleX
	along := (m[0]*m[2] + m[1]*m[3]) / scaleX
	return scaleX, scaleY, -math.Atan(along/scaleY) * 180 / math.Pi, math.Atan2(m[1], m[0]) * 180 / math.Pi
}

// box is the bounds of some geometry; the zero value holds none.
type box struct {
	min, max point
	some     bool
}

func (b *box) take(p point) {
	if !b.some {
		*b = box{p, p, true}
		return
	}
	b.min = point{math.Min(b.min.x, p.x), math.Min(b.min.y, p.y)}
	b.max = point{math.Max(b.max.x, p.x), math.Max(b.max.y, p.y)}
}

func (b box) center() point { return b.min.toward(b.max, 0.5) }

// vertex is a point of an outline with the control points of the curves that
// arrive at it and leave it.
type vertex struct{ in, at, out point }

// outline is one unbroken line, straight parts being curves too.
type outline struct {
	points []vertex
	closed bool
}

func (o outline) moved(m matrix) outline {
	out := outline{closed: o.closed, points: make([]vertex, len(o.points))}
	for i, v := range o.points {
		out.points[i] = vertex{m.apply(v.in), m.apply(v.at), m.apply(v.out)}
	}
	return out
}

// bounds adds the outline to b as it is drawn, not by its control points.
func (o outline) bounds(b *box) {
	for i, v := range o.points {
		b.take(v.at)
		if i == 0 && !o.closed {
			continue
		}
		from := o.points[(i+len(o.points)-1)%len(o.points)]
		for _, t := range append(turns(from.at.x, from.out.x, v.in.x, v.at.x), turns(from.at.y, from.out.y, v.in.y, v.at.y)...) {
			b.take(point{bezier(from.at.x, from.out.x, v.in.x, v.at.x, t), bezier(from.at.y, from.out.y, v.in.y, v.at.y, t)})
		}
	}
}

func bezier(a, b, c, d, t float64) float64 {
	u := 1 - t
	return u*u*u*a + 3*u*u*t*b + 3*u*t*t*c + t*t*t*d
}

// turns are the places, within the curve, where a coordinate stops growing or
// shrinking.
func turns(a, b, c, d float64) (list []float64) {
	qa, qb, qc := -a+3*b-3*c+d, 2*(a-2*b+c), b-a
	keep := func(t float64) {
		if t > 0 && t < 1 {
			list = append(list, t)
		}
	}
	if math.Abs(qa) < 1e-12 {
		if qb != 0 {
			keep(-qc / qb)
		}
		return list
	}
	if root := qb*qb - 4*qa*qc; root >= 0 {
		keep((-qb + math.Sqrt(root)) / (2 * qa))
		keep((-qb - math.Sqrt(root)) / (2 * qa))
	}
	return list
}

// pen draws outlines.
type pen struct {
	done []outline
	now  []vertex
}

func (p *pen) at() point {
	if len(p.now) == 0 {
		return point{}
	}
	return p.now[len(p.now)-1].at
}

func (p *pen) move(to point) {
	p.end(false)
	p.now = []vertex{{to, to, to}}
}

func (p *pen) line(to point) { p.curve(p.at(), to, to) }

func (p *pen) curve(c1, c2, to point) {
	p.now[len(p.now)-1].out = c1
	p.now = append(p.now, vertex{c2, to, to})
}

// end finishes the outline; one that never left its first point draws nothing.
func (p *pen) end(closed bool) {
	n := len(p.now)
	if n > 1 {
		if first, last := p.now[0], p.now[n-1]; closed && n > 2 && math.Hypot(first.at.x-last.at.x, first.at.y-last.at.y) < 1e-9 {
			p.now[0].in = last.in
			p.now = p.now[:n-1]
		}
		p.done = append(p.done, outline{p.now, closed})
	}
	p.now = nil
}

// kappa places the control points of a quarter circle.
const kappa = 0.5522847498307936

func ellipse(c point, rx, ry float64) []outline {
	var p pen
	p.move(point{c.x + rx, c.y})
	kx, ky := rx*kappa, ry*kappa
	p.curve(point{c.x + rx, c.y + ky}, point{c.x + kx, c.y + ry}, point{c.x, c.y + ry})
	p.curve(point{c.x - kx, c.y + ry}, point{c.x - rx, c.y + ky}, point{c.x - rx, c.y})
	p.curve(point{c.x - rx, c.y - ky}, point{c.x - kx, c.y - ry}, point{c.x, c.y - ry})
	p.curve(point{c.x + kx, c.y - ry}, point{c.x + rx, c.y - ky}, point{c.x + rx, c.y})
	p.end(true)
	return p.done
}

func rectangle(x, y, w, h, rx, ry float64) []outline {
	var p pen
	if rx <= 0 || ry <= 0 {
		p.move(point{x, y})
		p.line(point{x + w, y})
		p.line(point{x + w, y + h})
		p.line(point{x, y + h})
		p.end(true)
		return p.done
	}
	rx, ry = math.Min(rx, w/2), math.Min(ry, h/2)
	kx, ky := rx*(1-kappa), ry*(1-kappa)
	r, b := x+w, y+h
	p.move(point{x + rx, y})
	p.line(point{r - rx, y})
	p.curve(point{r - kx, y}, point{r, y + ky}, point{r, y + ry})
	p.line(point{r, b - ry})
	p.curve(point{r, b - ky}, point{r - kx, b}, point{r - rx, b})
	p.line(point{x + rx, b})
	p.curve(point{x + kx, b}, point{x, b - ky}, point{x, b - ry})
	p.line(point{x, y + ry})
	p.curve(point{x, y + ky}, point{x + kx, y}, point{x + rx, y})
	p.end(true)
	return p.done
}

func polygon(list []float64, closed bool) []outline {
	var p pen
	for i := 0; i+1 < len(list); i += 2 {
		if at := (point{list[i], list[i+1]}); i == 0 {
			p.move(at)
		} else {
			p.line(at)
		}
	}
	p.end(closed)
	return p.done
}

// scanner reads numbers the way SVG packs them: "1-2.5.5" is three.
type scanner struct{ s string }

func (s *scanner) skip() { s.s = strings.TrimLeft(s.s, " \t\r\n\f,") }

func (s *scanner) number() (float64, bool) {
	s.skip()
	i, digits := 0, false
	if i < len(s.s) && (s.s[i] == '+' || s.s[i] == '-') {
		i++
	}
	for dot := false; i < len(s.s); i++ {
		switch c := s.s[i]; {
		case c >= '0' && c <= '9':
			digits = true
			continue
		case c == '.' && !dot:
			dot = true
			continue
		}
		break
	}
	if !digits {
		return 0, false
	}
	if i < len(s.s) && (s.s[i] == 'e' || s.s[i] == 'E') {
		j := i + 1
		if j < len(s.s) && (s.s[j] == '+' || s.s[j] == '-') {
			j++
		}
		if k := j; k < len(s.s) && s.s[k] >= '0' && s.s[k] <= '9' {
			for k < len(s.s) && s.s[k] >= '0' && s.s[k] <= '9' {
				k++
			}
			i = k
		}
	}
	v, err := strconv.ParseFloat(s.s[:i], 64)
	if err != nil || math.Abs(v) > maxNumber {
		return 0, false
	}
	s.s = s.s[i:]
	return v, true
}

// flag is an arc's flag: one digit, with nothing needed after it.
func (s *scanner) flag() (bool, bool) {
	s.skip()
	if s.s == "" || (s.s[0] != '0' && s.s[0] != '1') {
		return false, false
	}
	on := s.s[0] == '1'
	s.s = s.s[1:]
	return on, true
}

func numbers(v string) (list []float64) {
	s := scanner{v}
	for {
		n, ok := s.number()
		if !ok {
			return list
		}
		list = append(list, n)
	}
}

var argCount = map[byte]int{'M': 2, 'L': 2, 'H': 1, 'V': 1, 'C': 6, 'S': 4, 'Q': 4, 'T': 2, 'A': 7, 'Z': 0}

// path reads a path's data. As in a browser, a mistake in it ends the drawing
// there and keeps what came before.
func path(d string) []outline {
	var (
		p           pen
		s           = scanner{d}
		cmd         byte
		start, ctrl point
		prev        byte
	)
	for {
		s.skip()
		if s.s == "" {
			break
		}
		if c := s.s[0]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			cmd, s.s = c, s.s[1:]
		} else if cmd == 0 || cmd == 'Z' || cmd == 'z' {
			break
		}
		upper := cmd &^ 0x20
		n, known := argCount[upper]
		if !known || (len(p.now) == 0 && prev == 0 && upper != 'M') {
			break
		}
		args, ok := pathArgs(&s, upper, n)
		if !ok {
			break
		}
		if len(p.now) == 0 && upper != 'M' && upper != 'Z' {
			p.move(start) // after a Z, drawing goes on from where it began
		}
		from := p.at()
		if len(p.now) == 0 {
			from = start
		}
		if cmd != upper {
			relative(args, upper, from)
		}
		pt := func(i int) point { return point{args[i], args[i+1]} }
		next := from
		switch upper {
		case 'M':
			start = pt(0)
			p.move(start)
			cmd -= 'M' - 'L' // more pairs are lines
		case 'Z':
			p.end(true)
		case 'L':
			p.line(pt(0))
		case 'H':
			p.line(point{args[0], from.y})
		case 'V':
			p.line(point{from.x, args[0]})
		case 'C':
			next = pt(2)
			p.curve(pt(0), next, pt(4))
		case 'S':
			c1 := from
			if prev == 'C' || prev == 'S' {
				c1 = from.add(from.sub(ctrl))
			}
			next = pt(0)
			p.curve(c1, next, pt(2))
		case 'Q', 'T':
			to := pt(len(args) - 2)
			if upper == 'Q' {
				next = pt(0)
			} else if prev == 'Q' || prev == 'T' {
				next = from.add(from.sub(ctrl))
			}
			p.curve(from.toward(next, 2.0/3), to.toward(next, 2.0/3), to)
		case 'A':
			p.arc(args[0], args[1], args[2], args[3] != 0, args[4] != 0, pt(5))
		}
		ctrl, prev = next, upper
	}
	p.end(false)
	return p.done
}

func pathArgs(s *scanner, upper byte, n int) ([]float64, bool) {
	args := make([]float64, n)
	for i := range args {
		ok := false
		if upper == 'A' && (i == 3 || i == 4) {
			var on bool
			if on, ok = s.flag(); on {
				args[i] = 1
			}
		} else {
			args[i], ok = s.number()
		}
		if !ok {
			return nil, false
		}
	}
	return args, true
}

// relative turns a small-letter command's arguments into plain coordinates.
func relative(args []float64, upper byte, from point) {
	switch upper {
	case 'H':
		args[0] += from.x
	case 'V':
		args[0] += from.y
	case 'A':
		args[5], args[6] = args[5]+from.x, args[6]+from.y
	default:
		for i := range args {
			if i%2 == 0 {
				args[i] += from.x
			} else {
				args[i] += from.y
			}
		}
	}
}

// arc draws an elliptical arc as curves of at most a quarter turn, by the
// conversion in SVG 1.1 appendix F.6.
func (p *pen) arc(rx, ry, tilt float64, large, sweep bool, to point) {
	from := p.at()
	rx, ry = math.Abs(rx), math.Abs(ry)
	if from == to {
		return
	}
	if rx == 0 || ry == 0 {
		p.line(to)
		return
	}
	sin, cos := math.Sincos(tilt * math.Pi / 180)
	half := point{(from.x - to.x) / 2, (from.y - to.y) / 2}
	a := point{cos*half.x + sin*half.y, -sin*half.x + cos*half.y}
	if l := a.x*a.x/(rx*rx) + a.y*a.y/(ry*ry); l > 1 {
		rx, ry = rx*math.Sqrt(l), ry*math.Sqrt(l)
	}
	k := (rx*rx*ry*ry - rx*rx*a.y*a.y - ry*ry*a.x*a.x) / (rx*rx*a.y*a.y + ry*ry*a.x*a.x)
	k = math.Sqrt(math.Max(k, 0))
	if large == sweep {
		k = -k
	}
	c := point{k * rx * a.y / ry, -k * ry * a.x / rx}
	begin := math.Atan2((a.y-c.y)/ry, (a.x-c.x)/rx)
	turn := math.Atan2((-a.y-c.y)/ry, (-a.x-c.x)/rx) - begin
	if sweep && turn < 0 {
		turn += 2 * math.Pi
	} else if !sweep && turn > 0 {
		turn -= 2 * math.Pi
	}
	mid := from.toward(to, 0.5)
	onto := matrix{cos * rx, sin * rx, -sin * ry, cos * ry, cos*c.x - sin*c.y + mid.x, sin*c.x + cos*c.y + mid.y}
	n := int(math.Ceil(math.Abs(turn)/(math.Pi/2) - 1e-9))
	step := turn / float64(n)
	reach := 4.0 / 3 * math.Tan(step/4)
	for i := range n {
		s0, c0 := math.Sincos(begin + float64(i)*step)
		s1, c1 := math.Sincos(begin + float64(i+1)*step)
		end := onto.apply(point{c1, s1})
		if i == n-1 {
			end = to
		}
		p.curve(onto.apply(point{c0 - reach*s0, s0 + reach*c0}), onto.apply(point{c1 + reach*s1, s1 - reach*c1}), end)
	}
}
