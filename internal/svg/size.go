package svg

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// size is what the root element says of the drawing's size, 0 for not said.
type size struct{ width, height, boxWidth, boxHeight float64 }

var (
	pixels     = regexp.MustCompile(`^\s*([0-9.]+(?:[eE][+-]?[0-9]+)?)\s*(?:px)?\s*$`)
	separators = regexp.MustCompile(`[\s,]+`)
)

func (s *size) read(name, v string) {
	switch name {
	case "width":
		s.width = length(v)
	case "height":
		s.height = length(v)
	case "viewBox":
		if f := separators.Split(strings.TrimSpace(v), -1); len(f) == 4 {
			s.boxWidth, s.boxHeight = length(f[2]), length(f[3])
		}
	}
}

// length is v in pixels, 0 for one in another unit or none at all.
func length(v string) float64 {
	m := pixels.FindStringSubmatch(v)
	if m == nil {
		return 0
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// natural is the size a browser gives a picture whose place sets none, scaled
// down to maxSide: a drawing has no pixels, so its size is only its shape.
func (s size) natural() (width, height int) {
	w, h := s.width, s.height
	box := s.boxWidth > 0 && s.boxHeight > 0
	switch {
	case w > 0 && h > 0:
	case w > 0 && box:
		h = w * s.boxHeight / s.boxWidth
	case h > 0 && box:
		w = h * s.boxWidth / s.boxHeight
	case box:
		w, h = s.boxWidth, s.boxHeight
	default:
		w, h = 300, 150 // what a browser gives one that says nothing
	}
	if most := max(w, h); most > maxSide {
		w, h = w/most*maxSide, h/most*maxSide
	}
	side := func(f float64) int { return max(1, min(maxSide, int(math.Round(f)))) }
	return side(w), side(h)
}
