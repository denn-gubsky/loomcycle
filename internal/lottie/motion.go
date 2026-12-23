package lottie

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// The bounds on a motion.
const (
	MaxDurationMS = 60_000
	MaxTracks     = 100
	MaxKeyframes  = 32
)

// Motion says how the parts of a drawing move.
type Motion struct {
	// DurationMS is the animation's length.
	DurationMS int
	// Loop says it will be played over and over: a track that ends elsewhere
	// than it began gets a note, since the picture jumps there.
	Loop   bool
	Tracks []Track
}

// Track moves one property of one element: From one value To another between
// Start and End, or through Keyframes.
type Track struct {
	Target    string          `json:"target"`
	Property  string          `json:"property"`
	From      json.RawMessage `json:"from"`
	To        json.RawMessage `json:"to"`
	Start     *int            `json:"start"`
	End       *int            `json:"end"`
	Ease      string          `json:"ease"`
	Keyframes []Keyframe      `json:"keyframes"`
}

// Keyframe is a value at a moment. Ease is how it goes from here to the next
// one; the track's own when left out.
type Keyframe struct {
	At    int             `json:"at"`
	Value json.RawMessage `json:"value"`
	Ease  string          `json:"ease"`
}

// Properties are what a track can move, and Eases how.
var (
	Properties = []string{"opacity", "x", "y", "scale", "rotate", "draw", "fill", "stroke"}
	Eases      = []string{"linear", "in", "out", "in-out", "overshoot", "hold"}
)

// limits are the least and the most a property takes. fill and stroke take
// colours.
var limits = map[string][2]float64{
	"opacity": {0, 1}, "draw": {0, 1}, "scale": {-100, 100}, "rotate": {-36000, 36000}, "x": {-1e5, 1e5}, "y": {-1e5, 1e5},
}

// curves are the two control points of each ease, as CSS cubic-bezier has them.
var curves = map[string][4]float64{
	"linear": {0, 0, 1, 1}, "in": {0.42, 0, 1, 1}, "out": {0, 0, 0.58, 1}, "in-out": {0.42, 0, 0.58, 1}, "overshoot": {0.34, 1.56, 0.64, 1},
}

// curve is a checked track. used is set once it moves something.
type curve struct {
	number   int
	property string
	keys     []key
	used     bool
	// written is the track in Lottie's form. Every shape below a group has the
	// group's colours, so one track may be written thousands of times.
	written json.RawMessage
}

type key struct {
	ms    int
	value []float64
	ease  string
}

// returns reports whether the track ends where it began. Whole turns do.
func (c *curve) returns() bool {
	first, last := c.keys[0].value, c.keys[len(c.keys)-1].value
	if c.property == "rotate" {
		return math.Mod(last[0]-first[0], 360) == 0
	}
	return slices.Equal(first, last)
}

// readMotion checks every track and sorts them by the element they move.
func readMotion(d *drawing, m Motion) (map[*node]map[string]*curve, []*curve, error) {
	if m.DurationMS < 1 || m.DurationMS > MaxDurationMS {
		return nil, nil, refuse(ErrMotion, "duration_ms must be 1 to %d", MaxDurationMS)
	}
	if n := len(m.Tracks); n < 1 || n > MaxTracks {
		return nil, nil, refuse(ErrMotion, "%d tracks given; an animation has 1 to %d", n, MaxTracks)
	}
	moves := map[*node]map[string]*curve{}
	var list []*curve
	for i, t := range m.Tracks {
		n := d.ids[t.Target]
		if n == nil || !slices.Contains(d.drawn, t.Target) {
			return nil, nil, &TargetError{Track: i + 1, IDs: d.drawn}
		}
		c, err := readTrack(t, i+1, m.DurationMS)
		if err != nil {
			return nil, nil, err
		}
		if moves[n] == nil {
			moves[n] = map[string]*curve{}
		}
		if moves[n][t.Property] != nil {
			return nil, nil, refuse(ErrMotion, "track %d moves the same property of the same element as an earlier one; put both in one track's keyframes", i+1)
		}
		moves[n][t.Property] = c
		list = append(list, c)
	}
	return moves, list, nil
}

func readTrack(t Track, number, duration int) (*curve, error) {
	bad := func(format string, args ...any) (*curve, error) {
		return nil, refuse(ErrMotion, "track %d: %s", number, fmt.Sprintf(format, args...))
	}
	if !slices.Contains(Properties, t.Property) {
		return bad("its property is not one of %s", strings.Join(Properties, ", "))
	}
	if t.Ease == "" {
		t.Ease = "in-out"
	}
	frames := t.Keyframes
	ends := t.From != nil || t.To != nil || t.Start != nil || t.End != nil
	switch {
	case len(frames) > 0 && ends:
		return bad("give from and to, or keyframes, not both")
	case len(frames) == 0:
		if t.From == nil || t.To == nil {
			return bad("give both from and to, or keyframes")
		}
		start, end := 0, duration
		if t.Start != nil {
			start = *t.Start
		}
		if t.End != nil {
			end = *t.End
		}
		frames = []Keyframe{{At: start, Value: t.From}, {At: end, Value: t.To}}
	case len(frames) < 2 || len(frames) > MaxKeyframes:
		return bad("%d keyframes given; a track has 2 to %d", len(frames), MaxKeyframes)
	}
	c := &curve{number: number, property: t.Property}
	for i, f := range frames {
		if f.At < 0 || f.At > duration || (i > 0 && f.At <= frames[i-1].At) {
			return bad("its times must grow, from 0 to at most duration_ms (%d)", duration)
		}
		if f.Ease == "" {
			f.Ease = t.Ease
		}
		if !slices.Contains(Eases, f.Ease) {
			return bad("its ease is not one of %s", strings.Join(Eases, ", "))
		}
		v, err := readValue(t.Property, f.Value)
		if err != "" {
			return bad("%s", err)
		}
		c.keys = append(c.keys, key{f.At, v, f.Ease})
	}
	return c, nil
}

func readValue(property string, raw json.RawMessage) ([]float64, string) {
	if property == "fill" || property == "stroke" {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if c, ok := parseColor(s); ok {
				if c[3] < 1 {
					return nil, "its colours must be solid; move opacity to make a part see-through"
				}
				return c[:], ""
			}
		}
		return nil, `its values must be colours, such as "#e4572e"`
	}
	var f *float64
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return nil, "its values must be numbers"
	}
	if l := limits[property]; *f < l[0] || *f > l[1] {
		return nil, fmt.Sprintf("its values must be %v to %v", l[0], l[1])
	}
	return []float64{*f}, ""
}

// object is a JSON object of the output.
type object = map[string]any

// number is written with six digits, or three decimals for a large one: more
// only make the file long, and fewer move the parts of a drawing whose
// coordinates start far from 0.
type number float64

func (n number) MarshalJSON() ([]byte, error) {
	f := float64(n)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("a number of the drawing is out of range")
	}
	if math.Abs(f) < 1e-9 {
		f = 0
	}
	if math.Abs(f) >= 1000 && math.Abs(f) < 1e12 {
		return strconv.AppendFloat(nil, math.Round(f*1000)/1000, 'f', -1, 64), nil
	}
	return fmt.Appendf(nil, "%.6g", f), nil
}

func array(list ...float64) []number {
	out := make([]number, len(list))
	for i, v := range list {
		out[i] = number(v)
	}
	return out
}

func still(list ...float64) object {
	if len(list) == 1 {
		return object{"a": 0, "k": number(list[0])}
	}
	return object{"a": 0, "k": array(list...)}
}

// moving writes the curve, each value turned by as into Lottie's own numbers:
// once, so as must be the same at every call.
func (c *curve) moving(as func([]float64) []float64) json.RawMessage {
	if c.written != nil {
		return c.written
	}
	var keys []object
	for i, k := range c.keys {
		o := object{"t": number(float64(k.ms) * frameRate / 1000), "s": array(as(k.value)...)}
		switch e, eased := curves[k.ease]; {
		case i == len(c.keys)-1:
		case !eased:
			o["h"] = 1
		default:
			o["o"] = object{"x": array(e[0]), "y": array(e[1])}
			o["i"] = object{"x": array(e[2]), "y": array(e[3])}
		}
		keys = append(keys, o)
	}
	// The values are read and bounded, so every number can be written.
	c.written, _ = json.Marshal(object{"a": 1, "k": keys})
	return c.written
}

func times(k float64) func([]float64) []float64 {
	return func(v []float64) []float64 { return []float64{v[0] * k} }
}
