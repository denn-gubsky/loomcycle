package lottie

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/svg"
)

func drawingOf(body string) string { return `<svg viewBox="0 0 100 100">` + body + `</svg>` }

// still100 is a motion that changes nothing one can see.
const still100 = `[{"target":"t","property":"opacity","from":1,"to":1}]`

func build(t *testing.T, src, tracks string) (Animation, error) {
	t.Helper()
	m := Motion{DurationMS: 1000}
	if err := json.Unmarshal([]byte(tracks), &m.Tracks); err != nil {
		t.Fatal(err)
	}
	return Build([]byte(src), m)
}

// painted is a shape as a player draws it: where its points land and how it
// is painted.
type painted struct {
	kind    string
	opacity float64
	at      []point
	paint   map[string]any
	extra   []map[string]any
}

// value is a property at a frame that a keyframe lies on.
func value(p any, frame float64) []float64 {
	m := p.(map[string]any)
	k := m["k"]
	if m["a"].(float64) == 1 {
		for _, key := range k.([]any) {
			if e := key.(map[string]any); e["t"].(float64) <= frame {
				k = e["s"]
			}
		}
	}
	if f, ok := k.(float64); ok {
		return []float64{f}
	}
	var out []float64
	for _, f := range k.([]any) {
		out = append(out, f.(float64))
	}
	return out
}

func matrixOf(tr map[string]any, frame float64) matrix {
	a, s := value(tr["a"], frame), value(tr["s"], frame)
	var p []float64
	if pos := tr["p"].(map[string]any); pos["s"] == true {
		p = append(value(pos["x"], frame), value(pos["y"], frame)...)
	} else {
		p = value(pos, frame)
	}
	turn := func(deg float64) matrix {
		sin, cos := math.Sincos(deg * math.Pi / 180)
		return matrix{cos, sin, -sin, cos, 0, 0}
	}
	skew := identity
	if k := tr["sk"]; k != nil {
		skew[2] = math.Tan(-value(k, frame)[0] * math.Pi / 180)
	}
	return matrix{1, 0, 0, 1, p[0], p[1]}.mul(turn(value(tr["r"], frame)[0])).mul(skew).
		mul(matrix{s[0] / 100, 0, 0, s[1] / 100, 0, 0}).mul(matrix{1, 0, 0, 1, -a[0], -a[1]})
}

// play is what the animation draws at a frame, the lowest shape first.
func play(t *testing.T, a Animation, frame float64) []painted {
	t.Helper()
	var doc struct {
		Layers []struct {
			KS     map[string]any `json:"ks"`
			Shapes []any          `json:"shapes"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(a.JSON, &doc); err != nil {
		t.Fatal(err)
	}
	var out []painted
	var walk func(items []any, m matrix, opacity float64)
	walk = func(items []any, m matrix, opacity float64) {
		var at []point
		var extra []map[string]any
		var here []painted
		for _, raw := range items {
			if it := raw.(map[string]any); it["ty"] == "tr" {
				m, opacity = m.mul(matrixOf(it, frame)), opacity*value(it["o"], frame)[0]/100
			}
		}
		for _, raw := range items {
			switch it := raw.(map[string]any); it["ty"] {
			case "sh":
				for _, v := range it["ks"].(map[string]any)["k"].(map[string]any)["v"].([]any) {
					xy := v.([]any)
					at = append(at, m.apply(point{xy[0].(float64), xy[1].(float64)}))
				}
			case "tm":
				extra = append(extra, it)
			case "fl", "st", "gf", "gs":
				here = append(here, painted{it["ty"].(string), opacity, at, it, extra})
			}
		}
		for i := len(items) - 1; i >= 0; i-- {
			if it := items[i].(map[string]any); it["ty"] == "gr" {
				walk(it["it"].([]any), m, opacity)
			}
		}
		out = append(out, here...)
	}
	l := doc.Layers[0]
	walk(l.Shapes, matrixOf(l.KS, frame), 1)
	return out
}

func points(list []point) string {
	var b strings.Builder
	for _, p := range list {
		fmt.Fprintf(&b, "%.2f,%.2f ", p.x+0.0001, p.y+0.0001)
	}
	return strings.TrimSpace(b.String())
}

func TestBuild_DrawsWhereTheDrawingDraws(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"a line's packed numbers": {`<path id="t" d="M1-2.5L.5.25-3 4"/>`, "1.00,-2.50 0.50,0.25 -3.00,4.00"},
		"relative commands":       {`<path id="t" d="m10 10h5v5h-5zl-5-5"/>`, "10.00,10.00 15.00,10.00 15.00,15.00 10.00,15.00 10.00,10.00 5.00,5.00"},
		"a bad end is cut":        {`<path id="t" d="M1 1L2 2L3"/>`, "1.00,1.00 2.00,2.00"},
		"rotate about a point":    {`<path id="t" transform="rotate(90 10 10)" d="M10 10L20 10"/>`, "10.00,10.00 10.00,20.00"},
		"a skewed mirror":         {`<path id="t" transform="matrix(1 .5 .8 -1 20 60)" d="M0 0L30 0L30 20"/>`, "20.00,60.00 50.00,75.00 66.00,55.00"},
		"nested":                  {`<g transform="translate(50 50) scale(2 1)"><path id="t" transform="rotate(30)" d="M0 0L10 0"/></g>`, "50.00,50.00 67.32,55.00"},
		"a polygon":               {`<polygon id="t" points="1,2 3,4 5,1"/>`, "1.00,2.00 3.00,4.00 5.00,1.00"},
		"percentages":             {`<rect id="t" x="10%" y="20%" width="50%" height="10%"/>`, "10.00,20.00 60.00,20.00 60.00,30.00 10.00,30.00"},
	} {
		a, err := build(t, drawingOf(c.body), still100)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var got []point
		for _, s := range play(t, a, 0) {
			got = append(got, s.at...)
		}
		// The drawing has no size of its own, so a unit is a pixel.
		if points(got) != c.want {
			t.Errorf("%s: %s, want %s", name, points(got), c.want)
		}
	}
}

func TestBuild_FitsTheViewBox(t *testing.T) {
	a, err := build(t, `<svg viewBox="-20 -10 80 40" width="200" height="200"><path id="t" d="M-20 -10L60 30"/></svg>`, still100)
	if err != nil || a.Width != 200 || a.Height != 100 {
		t.Fatalf("%dx%d, %v", a.Width, a.Height, err)
	}
	if got := points(play(t, a, 0)[0].at); got != "0.00,0.00 200.00,100.00" {
		t.Errorf("corners at %s", got)
	}
}

func TestBuild_PaintsInOrderWithInheritedStyle(t *testing.T) {
	a, err := build(t, drawingOf(`<g fill="red" stroke="#00f" stroke-width="3" opacity=".5"><rect id="t" width="9" height="9"/><circle r="4" fill="none"/></g><path d="M0 0h9v9z" fill="hsl(120 100% 50%)" fill-opacity=".25"/>`), still100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range play(t, a, 0) {
		got = append(got, fmt.Sprint(s.kind, value(s.paint["c"], 0)[:3], value(s.paint["o"], 0), s.opacity))
	}
	want := "fl[1 0 0] [100] 0.5|st[0 0 1] [100] 0.5|st[0 0 1] [100] 0.5|fl[0 1 0] [25] 1"
	if strings.Join(got, "|") != want {
		t.Errorf("drawn %s, want %s", strings.Join(got, "|"), want)
	}
}

func TestBuild_Motions(t *testing.T) {
	body := `<rect id="t" x="20" y="20" width="20" height="10" fill="red" stroke="blue"/>`
	at := func(tracks string, frame float64) []painted {
		t.Helper()
		a, err := build(t, drawingOf(body), tracks)
		if err != nil {
			t.Fatalf("%s: %v", tracks, err)
		}
		return play(t, a, frame)
	}
	// About its own centre, 30,25.
	for tracks, want := range map[string]string{
		`[{"target":"t","property":"scale","from":0,"to":2}]`:                                                         "10.00,15.00 50.00,15.00 50.00,35.00 10.00,35.00",
		`[{"target":"t","property":"rotate","from":0,"to":90}]`:                                                       "35.00,15.00 35.00,35.00 25.00,35.00 25.00,15.00",
		`[{"target":"t","property":"x","from":0,"to":5}]`:                                                             "25.00,20.00 45.00,20.00 45.00,30.00 25.00,30.00",
		`[{"target":"t","property":"x","from":0,"to":5},{"target":"t","property":"y","from":0,"to":-5}]`:              "25.00,15.00 45.00,15.00 45.00,25.00 25.00,25.00",
		`[{"target":"t","property":"y","keyframes":[{"at":0,"value":0},{"at":500,"value":9},{"at":1000,"value":1}]}]`: "20.00,21.00 40.00,21.00 40.00,31.00 20.00,31.00",
		`[{"target":"t","property":"scale","from":0,"to":2},{"target":"t","property":"x","from":0,"to":5}]`:           "15.00,15.00 55.00,15.00 55.00,35.00 15.00,35.00",
	} {
		if got := points(at(tracks, 60)[0].at); got != want {
			t.Errorf("%s: ends at %s, want %s", tracks, got, want)
		}
	}
	if s := at(`[{"target":"t","property":"opacity","from":0,"to":0.5}]`, 60); s[0].opacity != 0.5 || s[1].opacity != 0.5 {
		t.Errorf("opacity ends at %v", s[0].opacity)
	}
	s := at(`[{"target":"t","property":"fill","from":"red","to":"#00ff00"},{"target":"t","property":"draw","from":0,"to":1,"end":500}]`, 60)
	if c := value(s[0].paint["c"], 60); c[0] != 0 || c[1] != 1 {
		t.Errorf("the fill ends at %v", c)
	}
	if len(s[0].extra) != 0 || len(s[1].extra) != 1 || value(s[1].extra[0]["e"], 60)[0] != 100 || value(s[1].extra[0]["e"], 0)[0] != 0 {
		t.Errorf("the draw track is on fill %v, stroke %v", s[0].extra, s[1].extra)
	}
}

func TestBuild_WritesTimesAndEases(t *testing.T) {
	a, err := build(t, drawingOf(`<rect id="t" width="9" height="9"/>`),
		`[{"target":"t","property":"opacity","ease":"out","keyframes":[{"at":100,"value":0,"ease":"hold"},{"at":350,"value":0.5,"ease":"overshoot"},{"at":600,"value":1},{"at":900,"value":0}]}]`)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"h":1,"s":[0],"t":6},{"i":{"x":[0.64],"y":[1]},"o":{"x":[0.34],"y":[1.56]},"s":[50],"t":21},{"i":{"x":[0.58],"y":[1]},"o":{"x":[0],"y":[0]},"s":[100],"t":36},{"s":[0],"t":54}]`
	if !strings.Contains(string(a.JSON), want) {
		t.Errorf("%s\ndoes not hold %s", a.JSON, want)
	}
}

func TestBuild_GradientsKeepTheirShape(t *testing.T) {
	defs := `<defs><radialGradient id="r"><stop offset="0" stop-color="#fff"/><stop offset="1" stop-color="#000" stop-opacity=".5"/></radialGradient>
	<linearGradient id="l" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#fff"/><stop offset="1"/></linearGradient>
	<linearGradient id="m" href="#l" gradientUnits="userSpaceOnUse" x1="0" y1="0" x2="50" y2="0"/></defs>`
	a, err := build(t, drawingOf(defs+`<g id="t"><rect x="10" y="20" width="40" height="10" fill="url(#r)"/><rect width="20" height="10" fill="none" stroke="url(#l)"/><rect width="9" height="9" fill="url(#m)"/></g>`), still100)
	if err != nil {
		t.Fatal(err)
	}
	s := play(t, a, 0)
	if len(s) != 3 || s[0].kind != "gf" || s[1].kind != "gs" || points(s[0].at) != "10.00,20.00 50.00,20.00 50.00,30.00 10.00,30.00" {
		t.Fatalf("%+v", s)
	}
	if k := fmt.Sprint(s[0].paint["g"]); k != "map[k:map[a:0 k:[0 1 1 1 1 0 0 0 0 1 1 0.5]] p:2]" {
		t.Errorf("stops = %s", k)
	}
	// The stretched box tilts the bands: the end is where the last colour's
	// band crosses the line at a right angle to it.
	if e := value(s[1].paint["e"], 0); math.Abs(e[0]-8) > 1e-6 || math.Abs(e[1]-16) > 1e-6 {
		t.Errorf("the stroke's gradient ends at %v", e)
	}
	if e := value(s[2].paint["e"], 0); e[0] != 50 || e[1] != 0 {
		t.Errorf("the inherited gradient ends at %v", e)
	}
}

func TestBuild_RefusesWhatItCannotAnimate(t *testing.T) {
	ok := `<rect id="t" width="9" height="9"/>`
	for body, want := range map[string]string{
		ok + `<text>hello</text>`:          "<text>",
		ok + `<use href="#t"/>`:            "<use>",
		`<g mask="url(#m)">` + ok + `</g>`: "mask",
		ok + `<g clip-path="url(#m)"/>`:    "clip-path",
		`<defs><pattern id="p"/></defs><rect id="t" width="9" height="9" fill="url(#p)"/>`: "<pattern>",
		`<rect id="t" width="9em" height="9"/>`:                                            "width of a <rect>",
		`<rect id="t" width="9" height="9" fill="SECRET"/>`:                                "a colour that cannot be read",
		`<rect id="t" width="9" height="9" transform="SECRET(1)"/>`:                        "transform",
		`<rect id="t" width="9" height="9" opacity="SECRET"/>`:                             "opacity",
		`<defs><radialGradient id="r"><stop/><stop offset="1"/></radialGradient></defs><rect id="t" width="9" height="5" fill="none" stroke="url(#r)"/>`: "stretched radial",
	} {
		_, err := build(t, drawingOf(body), still100)
		if !errors.Is(err, ErrDrawing) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
	}
	if _, err := build(t, "<html/>", still100); !errors.Is(err, svg.ErrNotSVG) {
		t.Errorf("no SVG: %v", err)
	}
}

func TestBuild_RefusesABadMotion(t *testing.T) {
	tr := func(more string) string { return `[{"target":"t","property":` + more + `}]` }
	for tracks, want := range map[string]string{
		`[]`:                         "1 to 100",
		tr(`"skew","from":0,"to":1`): "one of opacity",
		tr(`"x","from":0`):           "both from and to",
		tr(`"x"`):                    "both from and to",
		tr(`"x","from":0,"to":1,"keyframes":[{"at":0,"value":0},{"at":9,"value":0}]`):                   "not both",
		tr(`"x","keyframes":[{"at":0,"value":0}]`):                                                      "2 to 32",
		tr(`"x","keyframes":[{"at":5,"value":0},{"at":5,"value":1}]`):                                   "times must grow",
		tr(`"x","from":0,"to":1,"end":1001`):                                                            "times must grow",
		tr(`"x","from":0,"to":1,"start":-1`):                                                            "times must grow",
		tr(`"x","from":0,"to":1,"ease":"bouncy"`):                                                       "its ease",
		tr(`"x","from":0,"to":"SECRET"`):                                                                "must be numbers",
		tr(`"x","from":0,"to":null`):                                                                    "must be numbers",
		tr(`"opacity","from":0,"to":50`):                                                                "0 to 1",
		tr(`"fill","from":"red","to":"SECRET"`):                                                         "must be colours",
		tr(`"fill","from":"red","to":"#f000"`):                                                          "must be solid",
		`[{"target":"t","property":"x","from":0,"to":1},{"target":"t","property":"x","from":0,"to":1}]`: "same property",
		tr(`"draw","from":0,"to":1`):                                                                    "changes nothing",
	} {
		_, err := build(t, drawingOf(`<rect id="t" width="9" height="9"/>`), tracks)
		if !errors.Is(err, ErrMotion) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v, want %q", tracks, err, want)
		}
	}
	for _, ms := range []int{0, MaxDurationMS + 1} {
		if _, err := Build([]byte(drawingOf(`<rect id="t" width="9" height="9"/>`)), Motion{DurationMS: ms, Tracks: []Track{{Target: "t"}}}); !errors.Is(err, ErrMotion) {
			t.Errorf("%d ms: %v", ms, err)
		}
	}
}

// Only what draws can move: an id of a definition is not offered.
func TestBuild_AnUnknownTargetNamesThoseThereAre(t *testing.T) {
	src := drawingOf(`<defs><linearGradient id="paint"/></defs><g id="body"><rect id="arm" width="9" height="9"/></g>`)
	for _, target := range []string{"leg", "paint", ""} {
		_, err := build(t, src, `[{"target":"`+target+`","property":"x","from":0,"to":1}]`)
		var te *TargetError
		if !errors.As(err, &te) || te.Track != 1 || strings.Join(te.IDs, " ") != "body arm" || strings.Contains(err.Error(), "body") {
			t.Errorf("%q: %v", target, err)
		}
	}
}

func TestBuild_ALoopThatJumpsIsNoted(t *testing.T) {
	m := Motion{DurationMS: 100, Loop: true}
	if err := json.Unmarshal([]byte(`[{"target":"t","property":"x","keyframes":[{"at":0,"value":1},{"at":50,"value":2},{"at":100,"value":1}]},{"target":"t","property":"y","from":0,"to":1}]`), &m.Tracks); err != nil {
		t.Fatal(err)
	}
	src := []byte(drawingOf(`<rect id="t" width="9" height="9"/>`))
	a, err := Build(src, m)
	if err != nil || len(a.Notes) != 1 || !strings.Contains(a.Notes[0], "track 2") {
		t.Errorf("notes %q, %v", a.Notes, err)
	}
	m.Loop = false
	if a, _ := Build(src, m); len(a.Notes) != 0 {
		t.Errorf("played once: %q", a.Notes)
	}
}

// RFC IR §4.9's rules for a Lottie file hold by construction, and none of the
// drawing's own words reach it.
func TestBuild_HoldsNothingButShapesAndNumbers(t *testing.T) {
	src := drawingOf(`<title>SECRET</title><desc>SECRET</desc><g id="SECRET" class="SECRET" aria-label="SECRET"><rect id="t" width="9" height="9"/></g><script>SECRET</script>`)
	a, err := build(t, src, still100)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := build(t, src, still100); string(b.JSON) != string(a.JSON) {
		t.Error("the same input gave other bytes")
	}
	if strings.Contains(string(a.JSON), "SECRET") || strings.Join(a.Drawing.Dropped, " ") != "<script>" {
		t.Errorf("%s, dropped %v", a.JSON, a.Drawing.Dropped)
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for k, e := range v {
				if _, text := e.(string); text && (k == "x" || k == "u" || k == "p") {
					t.Errorf("%s is the text %q", k, e)
				}
				walk(e)
			}
		}
	}
	var doc any
	if err := json.Unmarshal(a.JSON, &doc); err != nil {
		t.Fatal(err)
	}
	walk(doc)
	if n := len(doc.(map[string]any)["assets"].([]any)); n != 0 {
		t.Errorf("%d assets", n)
	}
}

func TestBuild_BoundsTheFile(t *testing.T) {
	src := drawingOf(`<path id="t" d="M0 0` + strings.Repeat("L1 2", 200_000) + `"/>`)
	if _, err := build(t, src, still100); !errors.Is(err, ErrDrawing) || !strings.Contains(err.Error(), "simpler drawing") {
		t.Errorf("%.200v", err)
	}
}

// A value that many shapes inherit is read and written once for each, so its
// length is bounded, and the file's bound holds while it is built.
func TestBuild_BoundsWhatShapesInherit(t *testing.T) {
	shape := `<path id="t" d="M0 0h9v9z"/>`
	for name, body := range map[string]string{
		"a long dash list": `<g stroke="red" stroke-dasharray="` + strings.Repeat("1 ", 66) + `">` + shape + `</g>`,
		"a long transform": `<g transform="` + strings.Repeat("scale(1)", 65) + `">` + shape + `</g>`,
		"a long colour":    `<g fill="rgb(1,2,3` + strings.Repeat(" ", 200) + `)">` + shape + `</g>`,
		"a long number":    `<g stroke="red" stroke-width="` + strings.Repeat("0", 200) + `1">` + shape + `</g>`,
	} {
		if _, err := build(t, drawingOf(body), still100); !errors.Is(err, ErrDrawing) {
			t.Errorf("%s: %v", name, err)
		}
	}
	b := builder{}
	if err := b.grow(MaxBytes/18, 18); err != nil {
		t.Errorf("within the bound: %v", err)
	}
	if err := b.grow(1, 18); !errors.Is(err, ErrDrawing) {
		t.Errorf("past the bound: %v", err)
	}
}

func TestParseColor(t *testing.T) {
	for in, want := range map[string]string{
		"#F00": "1 0 0 1", "#ff000080": "1 0 0 0.502", "teal": "0 0.502 0.502 1", "rgb(255, 0, 51)": "1 0 0.2 1", "rgba(100% 0 0 / 50%)": "1 0 0 0.5",
		"hsl(240deg 100% 50%)": "0 0 1 1", "transparent": "0 0 0 0", "currentColor": "0 0 0 1", "rgb(300,-5,0)": "1 0 0 1",
	} {
		c, ok := parseColor(in)
		if got := fmt.Sprintf("%.3g %.3g %.3g %.3g", c[0], c[1], c[2], c[3]); !ok || got != want {
			t.Errorf("%s = %s, %v; want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "#12", "#ggg", "red;x", "rgb(1,2)", "rgb(1,2,3", "lab(1 2 3)", "rgb(1,2,3)x", "#-12345"} {
		if c, ok := parseColor(in); ok {
			t.Errorf("%q = %v", in, c)
		}
	}
}

func FuzzBuild(f *testing.F) {
	for _, s := range []string{`<path id="t" d="M0 0A5 5 10 0110 10zL1 1Q2 2 3 3T9 9S1 1 2 2" stroke="red"/>`, `<g transform="scale(0)"><rect id="t" width="9" height="9"/></g>`,
		`<linearGradient id="a" href="#a" gradientTransform="scale(0)"><stop/></linearGradient><rect id="t" width="1e7" height="1e-9" fill="url(#a)" stroke="url(#a)"/>`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		m := Motion{DurationMS: 100, Tracks: []Track{{Target: "t", Property: "scale", From: json.RawMessage("0"), To: json.RawMessage("1")}}}
		a, err := Build([]byte(drawingOf(body)), m)
		if err == nil && (!json.Valid(a.JSON) || a.Width < 1 || a.Height < 1) {
			t.Errorf("%s", a.JSON)
		}
	})
}
