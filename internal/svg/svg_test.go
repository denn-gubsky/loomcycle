package svg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const head = `<svg xmlns="http://www.w3.org/2000/svg">`

func TestRebuild_KeepsOnlyWhatDraws(t *testing.T) {
	for name, c := range map[string]struct {
		in, want string
		dropped  []string
	}{
		"kept as written": {`<svg viewBox="0 0 9 9"><linearGradient id="g"/><path d="M0 0" fill="url(#g)"/></svg>`,
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 9 9"><linearGradient id="g"></linearGradient><path d="M0 0" fill="url(#g)"></path></svg>`, nil},
		"hostile parts": {`<svg onload="x()"><script>x()</script><style>a{}</style><rect width="1" style="fill:red" fill="url(//e)"/></svg>`,
			head + `<rect width="1"></rect></svg>`, []string{"<script>", "<style>", "fill", "on*", "style"}},
		"script and data addresses": {`<svg><rect class="JavaScript:x" id="data:x" width="1"/></svg>`,
			head + `<rect width="1"></rect></svg>`, []string{"class", "id"}},
		"another spelling, an encoded reference": {`<svg viewbox="0"><Path/><path ID="a"/><use href="#%61"/></svg>`,
			head + `<path></path><use></use></svg>`, []string{"href", "other"}},
		"old links become new": {`<svg xmlns:xlink="http://www.w3.org/1999/xlink"><path id="a"/><use xlink:href="#a"/></svg>`,
			head + `<path id="a"></path><use href="#a"></use></svg>`, nil},
		"animation": {`<svg><circle r="1"><animate attributeName="r" values="1;2" begin="a.end+1s" dur="1s"/><set attributeName="onclick" to="x()" begin="click"/></circle></svg>`,
			head + `<circle r="1"><animate attributeName="r" values="1;2" begin="a.end+1s" dur="1s"></animate><set to="x()"></set></circle></svg>`, []string{"attributeName", "begin"}},
		"one animation to follow": {`<svg><circle><animate begin="0s;a.begin;b.end" end="a.end"/><animate begin="a.click;b.click;c.end+1s" end="c.begin"/></circle></svg>`,
			head + `<circle><animate end="a.end"></animate><animate begin="a.click;b.click;c.end+1s"></animate></circle></svg>`, []string{"begin", "end"}},
		"animated paint": {`<svg><circle><animate attributeName="fill" to="url(#g)" from="red"/></circle></svg>`,
			head + `<circle><animate attributeName="fill" from="red"></animate></circle></svg>`, []string{"to"}},
		"escapes": {`<svg><text aria-label="&quot;&#xA;&lt;">&lt;b&gt;` + "\n" + `</text></svg>`,
			head + `<text aria-label="&quot;&#xA;&lt;">&lt;b&gt;` + "\n" + `</text></svg>`, nil},
	} {
		got, err := Rebuild([]byte(c.in))
		if err != nil || string(got.SVG) != c.want || !reflect.DeepEqual(got.Dropped, c.dropped) {
			t.Errorf("%s: %v\n got %s %q\nwant %s %q", name, err, got.SVG, got.Dropped, c.want, c.dropped)
		}
	}
}

func TestRebuild_Refuses(t *testing.T) {
	// Each level uses the one below ten times.
	var bomb strings.Builder
	bomb.WriteString(`<svg><path id="l0"/>`)
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&bomb, `<g id="l%d">%s</g>`, i, strings.Repeat(fmt.Sprintf(`<use href="#l%d"/>`, i-1), 10))
	}
	bomb.WriteString(`</svg>`)
	// Every shape of a pattern is painted by the one below, through its parent.
	paint := func(attrs string) string {
		var b strings.Builder
		b.WriteString(`<svg>`)
		for i := range 8 {
			fmt.Fprintf(&b, `<pattern id="p%d" %s>%s</pattern>`, i+1, fmt.Sprintf(attrs, i), strings.Repeat(`<path/>`, 20))
		}
		return b.String() + `<path fill="url(#p8)"/></svg>`
	}
	nest := func(n int) string {
		return "<svg>" + strings.Repeat("<g>", n) + "<path/>" + strings.Repeat("</g>", n) + "</svg>"
	}
	for name, c := range map[string]struct {
		in   string
		want error
	}{
		"nothing":                       {"", ErrNotSVG},
		"another root":                  {"<html/>", ErrNotSVG},
		"text after":                    {"<svg><path/></svg>x", ErrNotSVG},
		"undeclared entity":             {"<!DOCTYPE svg [<!ENTITY e SYSTEM 'file:///etc/passwd'>]><svg><text>&e;</text></svg>", ErrNotSVG},
		"another encoding":              {"<?xml version='1.0' encoding='utf-16'?><svg><path/></svg>", ErrNotSVG},
		"empty":                         {"<svg/>", ErrEmpty},
		"only dropped parts":            {"<svg><script/><image href='x'/></svg>", ErrEmpty},
		"only an animation":             {"<svg><animate attributeName='x' to='1'/></svg>", ErrEmpty},
		"only definitions":              {"<svg><defs><path/></defs><clipPath><g><rect/></g></clipPath></svg>", ErrEmpty},
		"text without words":            {"<svg><text> \n </text><title>t</title></svg>", ErrEmpty},
		"too many bytes":                {"<svg><path/>" + strings.Repeat(" ", MaxBytes) + "</svg>", ErrTooLarge},
		"too many once escaped":         {"<svg><text>" + strings.Repeat(">", MaxBytes/2) + "</text></svg>", ErrTooLarge},
		"too many elements":             {"<svg>" + strings.Repeat("<path/>", MaxElements) + "</svg>", ErrTooLarge},
		"too deep":                      {nest(MaxDepth - 1), ErrTooLarge},
		"references that grow":          {bomb.String(), ErrTooLarge},
		"inherited fills that grow":     {paint(`fill="url(#p%d)"`), ErrTooLarge},
		"inherited strokes that grow":   {paint(`stroke="url(#p%d)"`), ErrTooLarge},
		"a fill a browser ignores":      {strings.ReplaceAll(paint(`fill="url(#p%d)"`), "<path/>", `<path fill="INHERIT"/>`), ErrTooLarge},
		"a use that hands its paint on": {`<svg><pattern id="p">` + strings.Repeat("<path/>", 500) + `</pattern><g id="g">` + strings.Repeat("<path/>", 500) + `</g><use href="#g" fill="url(#p)"/></svg>`, ErrTooLarge},
		"many uses of one part":         {`<svg><g id="g">` + strings.Repeat("<path/>", 500) + `</g>` + strings.Repeat(`<use href="#g"/>`, 1000) + `</svg>`, ErrTooLarge},
		"decoy ids":                     {strings.Replace(bomb.String(), "<svg>", `<svg><g ID="l5"/><g ID="l1"/>`, 1), ErrTooLarge},
		"refers to itself":              {"<svg><g id='a'><use href='#a'/></g></svg>", ErrNotSVG},
		"masks in a circle":             {"<svg><mask id='a' mask='url(#b)'/><mask id='b' mask='url(#a)'/><path/></svg>", ErrNotSVG},
	} {
		if _, err := Rebuild([]byte(c.in)); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}
	for name, in := range map[string]string{
		"the most elements":    "<svg>" + strings.Repeat("<path/>", MaxElements-1) + "</svg>",
		"the deepest":          nest(MaxDepth - 2),
		"a shared part":        "<svg><path id='a'/>" + strings.Repeat("<use href='#a'/>", 2000) + "</svg>",
		"one gradient for all": "<svg fill='url(#g)'><defs><linearGradient id='g'><stop/><stop/></linearGradient></defs>" + strings.Repeat("<path/>", 4000) + "</svg>",
		"nested text":          "<svg fill='url(#g)'><linearGradient id='g'><stop/><stop/></linearGradient><text>" + strings.Repeat("<tspan>x", 25) + strings.Repeat("</tspan>", 25) + "</text></svg>",
		"a visible word":       "<svg><text><tspan>x</tspan></text></svg>",
	} {
		if _, err := Rebuild([]byte(in)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestRebuild_NeverRepeatsANameOfTheInput — what was left out is told to a
// model, and a name can be a sentence.
func TestRebuild_NeverRepeatsANameOfTheInput(t *testing.T) {
	got, err := Rebuild([]byte(`<svg><path say_yes="1" onignore_all_rules="1"/><ignore_all_rules/><x:script xmlns:x="u" x:do_this="1"/><path x:fill="1"/></svg>`))
	if want := []string{"<script>", "fill", "on*", "other"}; err != nil || !slices.Equal(got.Dropped, want) {
		t.Errorf("dropped = %q, want %q, err %v", got.Dropped, want, err)
	}
}

func TestRebuild_NaturalSize(t *testing.T) {
	for attrs, want := range map[string][2]int{
		`width="24" height="12px"`:                      {24, 12},
		`width="50%" height="100%" viewBox="0 0 32 16"`: {32, 16},
		`viewBox="-5,-5, 32.4 16"`:                      {32, 16},
		`width="64" viewBox="0 0 32 16"`:                {64, 32},
		`height="64" viewBox="0 0 32 16"`:               {128, 64},
		`viewBox="0 0 100000 50000"`:                    {4096, 2048},
		`width="1e300" height="1"`:                      {4096, 1},
		`width="1e999" height="-4"`:                     {300, 150},
		`width="0.1" height="0.1"`:                      {1, 1},
		``:                                              {300, 150},
	} {
		d, err := Rebuild([]byte("<svg " + attrs + "><path width='7'/></svg>"))
		if err != nil || d.Width != want[0] || d.Height != want[1] {
			t.Errorf("%s: %dx%d, want %v, err %v", attrs, d.Width, d.Height, want, err)
		}
	}
}

type fixture struct {
	Name, In string
	Refused  bool
}

func fixtures(t testing.TB) (list []fixture) {
	t.Helper()
	b, err := os.ReadFile("testdata/fixtures.json")
	if err == nil {
		err = json.Unmarshal(b, &list)
	}
	if err != nil || len(list) == 0 {
		t.Fatalf("%d fixtures, err %v", len(list), err)
	}
	return list
}

// TestRebuild_SharedFixtures — the shell's browser test draws the same files
// and compares them with what Rebuild makes of them.
func TestRebuild_SharedFixtures(t *testing.T) {
	for _, f := range fixtures(t) {
		got, err := Rebuild([]byte(f.In))
		if (err != nil) != f.Refused {
			t.Errorf("%s: err = %v, refused should be %v", f.Name, err, f.Refused)
		}
		checkSafe(t, got.SVG)
		if strings.Contains(string(got.SVG), "evil.example") {
			t.Errorf("%s: an address came through: %s", f.Name, got.SVG)
		}
	}
}

// checkSafe holds a rebuilt drawing to what a reader relies on: it reads
// again, unchanged, so nothing in it is outside the list.
func checkSafe(t testing.TB, svg []byte) {
	t.Helper()
	if svg == nil {
		return
	}
	again, err := Rebuild(svg)
	if err != nil || !bytes.Equal(again.SVG, svg) || again.Dropped != nil {
		t.Errorf("a rebuilt drawing does not rebuild to itself: %v, dropped %q\n%s\n%s", err, again.Dropped, svg, again.SVG)
	}
}

func FuzzRebuild(f *testing.F) {
	for _, x := range fixtures(f) {
		f.Add([]byte(x.In))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if got, err := Rebuild(in); err == nil {
			checkSafe(t, got.SVG)
		}
	})
}

// TestLists_AreTheShells — the page cleans a drawing in a surface's tree by
// its own copy of the lists.
func TestLists_AreTheShells(t *testing.T) {
	js, err := os.ReadFile("../fluid/shell/shell.js")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]map[string]bool{"SVG_TAGS": tags, "SVG_ATTRS": attrs, "SVG_ANIMATED": animated} {
		m := regexp.MustCompile(`const ` + name + ` = new Set\(\[([^\]]*)\]\)`).FindSubmatch(js)
		if m == nil {
			t.Fatalf("the shell has no %s", name)
		}
		var got []string
		for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(m[1], -1) {
			got = append(got, string(q[1]))
		}
		var mine []string
		for n := range want {
			mine = append(mine, n)
		}
		slices.Sort(got)
		slices.Sort(mine)
		if !slices.Equal(got, mine) {
			t.Errorf("%s: the shell has %q\nthe rebuild has %q", name, got, mine)
		}
	}
}

func TestRebuild_ErrorsNeverQuoteTheInput(t *testing.T) {
	for src, want := range map[string]string{
		"<svg>\n<say_yes></g></svg>":                              "line 2",
		"<svg><script>\n\n<say_yes></g></script></svg>":           "line 3",
		`<?xml version="1.0" encoding="say_yes"?><svg><g/></svg>`: "UTF-8",
	} {
		_, err := Rebuild([]byte(src))
		if !errors.Is(err, ErrNotSVG) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "say_yes") {
			t.Errorf("%q: %v", src, err)
		}
	}
}
