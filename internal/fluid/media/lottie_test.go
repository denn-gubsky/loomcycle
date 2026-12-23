package media

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func ball(t testing.TB) string {
	t.Helper()
	b, err := os.ReadFile("testdata/ball.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lottieOf is an animation of layers and assets.
func lottieOf(layers, assets string) string {
	return `{"v":"5.7.0","fr":30,"ip":0,"op":60,"w":100,"h":50,"layers":[` + layers + `],"assets":[` + assets + `]}`
}

const lottieKS = `"ks":{"o":{"a":0,"k":100},"p":{"a":0,"k":[0,0,0]}},"ip":0,"op":60,"st":0`

func shapeLayer(shapes string) string { return `{"ty":4,` + lottieKS + `,"shapes":[` + shapes + `]}` }

func TestCheckLottie_KeepsWhatIsDrawnAndNothingElse(t *testing.T) {
	info, out, err := CheckLottie([]byte(ball(t)))
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 100 || info.Height != 50 || info.DurationMS != 2000 || !slices.Equal(info.Markers, []string{"jump", "rest"}) {
		t.Errorf("info = %+v", info)
	}
	for _, gone := range []string{`"nm"`, `"ln"`, `"cl"`, "fl-dialog", `"ef"`, "Glow", "{\\\"name"} {
		if strings.Contains(string(out), gone) {
			t.Errorf("%s was kept: %s", gone, out)
		}
	}
	for _, kept := range []string{`"t":60`, `"to":[13,0,0]`, `"refId":"c"`, `"ty":"rc"`} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("%s was lost: %s", kept, out)
		}
	}
	// What was built is itself taken, unchanged.
	if _, again, err := CheckLottie(out); err != nil || !bytes.Equal(again, out) {
		t.Errorf("checked again: %v\n%s", err, again)
	}
}

func TestCheckLottie_Refuses(t *testing.T) {
	repeat := func(copies string) string {
		return `{"ty":"rp","c":{"a":0,"k":` + copies + `},"o":{"a":0,"k":0},"tr":{"a":{"k":[0,0]},"p":{"k":[9,0]},"s":{"k":[100,100]},"r":{"k":0},"so":{"k":100},"eo":{"k":100}}}`
	}
	rect := `{"ty":"rc","s":{"k":[9,9]},"p":{"k":[0,0]},"r":{"k":0}}`
	fill := `{"ty":"fl","c":{"k":[1,0,0,1]},"o":{"k":100}}`
	trim := `{"ty":"tm","s":{"k":0},"e":{"k":50},"o":{"k":0}}`
	svg := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`))
	var comps, tower []string
	for i := range 12 { // each shows the one before ten times
		comps = append(comps, fmt.Sprintf(`{"id":"c%d","layers":[%s]}`, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf(`{"ty":0,"refId":"c%d",%s},`, i-1, lottieKS), 10), ",")))
	}
	comps[0] = `{"id":"c0","layers":[` + shapeLayer(rect) + `]}`
	for i := range 100 {
		tower = append(tower, fmt.Sprintf(`{"id":"c%d","layers":[{"ty":0,"refId":"c%d",%s}]}`, i, i+1, lottieKS))
	}
	for name, c := range map[string]struct {
		file string
		want error
	}{
		"not JSON":                   {"RIFF", ErrTypeRefused},
		"another JSON file":          {`{"a":1}`, ErrTypeRefused},
		"two values":                 {ball(t) + "{}", ErrMalformed},
		"too large":                  {strings.Repeat(" ", MaxLottieBytes) + "{}", ErrTooLarge},
		"an expression":              {strings.Replace(ball(t), `"k":100,"ix":11`, `"k":100,"x":"var $bm_rt = time"`, 1), ErrTypeRefused},
		"a text layer":               {lottieOf(`{"ty":5,`+lottieKS+`,"t":{}}`, ""), ErrTypeRefused},
		"an audio layer":             {lottieOf(`{"ty":6,`+lottieKS+`}`, ""), ErrTypeRefused},
		"an unknown shape":           {lottieOf(shapeLayer(`{"ty":"qq"}`), ""), ErrTypeRefused},
		"an offset path":             {lottieOf(shapeLayer(rect+`,{"ty":"op","lj":1,"a":{"k":3},"ml":{"k":4}}`), ""), ErrTypeRefused},
		"a value that is none":       {lottieOf(shapeLayer(rect+`,{"ty":"fl","c":{"sid":"gone"},"o":{"k":100}}`), ""), ErrMalformed},
		"many one-copy repeaters":    {lottieOf(shapeLayer(rect+strings.Repeat(","+repeat("1"), 12)), ""), ErrTooLarge},
		"repeaters inside others":    {lottieOf(shapeLayer(`{"ty":"gr","it":[{"ty":"gr","it":[`+rect+","+repeat("1")+`]},`+repeat("1")+`]},`+repeat("1")), ""), ErrTooLarge},
		"many fills on many shapes":  {lottieOf(shapeLayer(strings.Repeat(rect+",", 200)+strings.TrimSuffix(strings.Repeat(fill+",", 200), ",")), ""), ErrTooLarge},
		"many trims on many shapes":  {lottieOf(shapeLayer(strings.Repeat(rect+",", 100)+strings.TrimSuffix(strings.Repeat(trim+",", 100), ",")), ""), ErrTooLarge},
		"a star repeated":            {lottieOf(shapeLayer(`{"ty":"sr","sy":1,"pt":{"k":200},"p":{"k":[0,0]},"r":{"k":0},"or":{"k":9},"os":{"k":0},"ir":{"k":4},"is":{"k":0}},`+repeat("500")), ""), ErrTooLarge},
		"a zigzag of many ridges":    {lottieOf(shapeLayer(rect+`,{"ty":"zz","s":{"k":3},"r":{"k":1e6},"pt":{"k":1}}`), ""), ErrTooLarge},
		"a picture elsewhere":        {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","u":"https://x.example/","p":"a.png","e":0}`), ErrTypeRefused},
		"a picture's address":        {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"https://x.example/a.png","e":1}`), ErrTypeRefused},
		"an SVG picture":             {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"data:image/svg+xml;base64,`+svg+`","e":1}`), ErrTypeRefused},
		"an SVG named a PNG":         {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"data:image/png;base64,`+svg+`","e":1}`), ErrTypeRefused},
		"no such composition":        {lottieOf(`{"ty":0,"refId":"gone",`+lottieKS+`}`, ""), ErrMalformed},
		"a composition in itself":    {lottieOf(`{"ty":0,"refId":"c",`+lottieKS+`}`, `{"id":"c","layers":[{"ty":0,"refId":"c",`+lottieKS+`}]}`), ErrMalformed},
		"compositions that multiply": {lottieOf(`{"ty":0,"refId":"c11",`+lottieKS+`}`, strings.Join(comps, ",")), ErrTooLarge},
		"compositions too deep":      {lottieOf(`{"ty":0,"refId":"c0",`+lottieKS+`}`, strings.Join(tower, ",")), ErrMalformed},
		"a repeater":                 {lottieOf(shapeLayer(rect+","+repeat("1000000")), ""), ErrTooLarge},
		"repeaters that multiply":    {lottieOf(shapeLayer(rect+","+repeat("100")+","+repeat("100")), ""), ErrTooLarge},
		"a repeater that grows":      {lottieOf(shapeLayer(rect+","+repeat(`[{"t":0,"s":[1]},{"t":9,"s":[90000]}]`)), ""), ErrTooLarge},
		"a repeater that overshoots": {lottieOf(shapeLayer(rect+","+repeat(`[{"t":0,"s":[1],"i":{"x":[1],"y":[900]},"o":{"x":[0],"y":[900]}},{"t":9,"s":[9]}]`)), ""), ErrTooLarge},
		"a star of many points":      {lottieOf(shapeLayer(`{"ty":"sr","sy":2,"pt":{"k":1e6},"p":{"k":[0,0]},"r":{"k":0},"or":{"k":9},"os":{"k":0}}`), ""), ErrTooLarge},
		"a gradient of many colours": {lottieOf(shapeLayer(`{"ty":"gf","t":1,"s":{"k":[0,0]},"e":{"k":[9,9]},"g":{"p":1e6,"k":{"k":[0,0,0,0]}}}`), ""), ErrMalformed},
		"a layer's own parent":       {lottieOf(`{"ty":3,"ind":1,"parent":2,`+lottieKS+`},{"ty":3,"ind":2,"parent":1,`+lottieKS+`}`, ""), ErrMalformed},
		"a huge canvas":              {strings.Replace(ball(t), `"w":100,"h":50,"ddd"`, `"w":100000,"h":50,"ddd"`, 1), ErrDimensions},
		"an hour":                    {strings.Replace(ball(t), `"op":60,"w"`, `"op":108000,"w"`, 1), ErrDuration},
		"no end":                     {strings.Replace(ball(t), `"op":60,"w"`, `"op":0,"w"`, 1), ErrMalformed},
		"a colour that is no colour": {lottieOf(`{"ty":1,"sw":9,"sh":9,"sc":"url(https://x.example)",`+lottieKS+`}`, ""), ErrMalformed},
	} {
		if _, out, err := CheckLottie([]byte(c.file)); !errors.Is(err, c.want) || out != nil {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	for name, shapes := range map[string]string{
		"a small repeater":            rect + "," + repeat("20"),
		"a grid of two":               rect + "," + repeat("9") + "," + repeat("9"),
		"a group without a transform": `{"ty":"gr","it":[` + rect + `]}`,
		"a transform without a place": `{"ty":"gr","it":[` + rect + `,{"ty":"tr"}]}`,
		"a zigzag, and no line":       rect + `,{"ty":"zz","s":{"k":3},"r":{"k":4},"pt":{"k":1}},{"ty":"no"}`,
		"an overshoot":                rect + "," + repeat(`[{"t":0,"s":[1],"i":{"x":[1],"y":[1.3]},"o":{"x":[0],"y":[0]}},{"t":9,"s":[9]}]`),
		"many shapes under one fill":  strings.Repeat(rect+",", 2000) + fill,
	} {
		if _, _, err := CheckLottie([]byte(lottieOf(shapeLayer(shapes), ""))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each limit on what drawing costs stops the first file of a pair, and leaves
// the second, which is a little less.
func TestCheckLottie_CountsWhatTheLibraryDoes(t *testing.T) {
	const (
		rect = `{"ty":"rc","s":{"k":[9,9]},"p":{"k":[0,0]},"r":{"k":0}}`
		fill = `{"ty":"fl","c":{"k":[1,0,0,1]},"o":{"k":100}}`
		trim = `{"ty":"tm","s":{"k":0},"e":{"k":50},"o":{"k":0}}`
		rds  = `{"ty":"rd","r":{"k":3}}`
		tr   = `"tr":{"s":{"k":[100,100]},"so":{"k":100},"eo":{"k":100}}`
	)
	many := func(n int, s string) string { return strings.TrimSuffix(strings.Repeat(s+",", n), ",") }
	repeat := func(n int) string { return fmt.Sprintf(`{"ty":"rp","c":{"k":%d},"o":{"k":0},%s}`, n, tr) }
	group := func(s string) string { return `{"ty":"gr","it":[` + s + `]}` }
	zig := func(n int) string {
		return fmt.Sprintf(`{"ty":"zz","s":{"k":3},"r":{"k":%d},"pt":{"k":1}}`, n)
	}
	points := func(n int) string {
		p := many(n, "[1,2]")
		return `{"c":true,"v":[` + p + `],"i":[` + p + `],"o":[` + p + `]}`
	}
	path := func(n int) string { return `{"ty":"sh","ks":{"k":` + points(n) + `}}` }
	dash := func(on, off string) string {
		return `{"ty":"st","c":{"k":[0,0,0,1]},"o":{"k":100},"w":{"k":1},"d":[{"n":"d","v":{"k":` + on + `}},{"n":"g","v":{"k":` + off + `}},{"n":"o","v":{"k":0}}]}`
	}
	gradient := func(n int) string {
		return `{"ty":"gf","t":1,"o":{"k":100},"s":{"k":[0,0]},"e":{"k":[9,9]},"g":{"p":1,"k":{"k":[` + many(n, "0") + `]}}}`
	}
	null := func(more string) string { return `{"ty":3,` + more + lottieKS + `}` }
	scaled := func(s string, by float64) string {
		return group(s + fmt.Sprintf(`,{"ty":"tr","s":{"k":[%g,100]}}`, by))
	}
	star := func(round string) string {
		return `{"ty":"sr","sy":2,"pt":{"k":5},"p":{"k":[0,0]},"r":{"k":0},"or":{"k":9},"os":{"k":` + round + `}}`
	}
	line := func(x string) string {
		return `{"ty":"sh","ks":{"k":{"c":false,"v":[[0,0],[` + x + `,0]],"i":[[0,0],[0,0]],"o":[[0,0],[0,0]]}}}`
	}
	keyed := func(n int) string {
		return `{"ty":"el","p":{"k":[` + many(n, `{"t":1,"s":[1,2]}`) + `]},"s":{"k":[9,9]}}`
	}
	shape := func(s string) string { return lottieOf(shapeLayer(s), "") }
	shown := func(n int, layer string) string {
		return lottieOf(many(n, `{"ty":0,"refId":"c",`+lottieKS+`}`), `{"id":"c","layers":[`+layer+`]}`)
	}
	mask := func(n int) string {
		return `{"ty":3,` + lottieKS + `,"masksProperties":[{"mode":"a","pt":{"k":` + points(n) + `}}]}`
	}
	for name, c := range map[string]struct{ over, under string }{
		"layers":                      {lottieOf(many(1001, shapeLayer(rect)), ""), lottieOf(many(1000, shapeLayer(rect)), "")},
		"shapes":                      {shape(many(15001, rect)), shape(many(9000, rect))},
		"fills over a path":           {shape(path(1000) + "," + many(200, fill)), shape(path(1000) + "," + many(100, fill))},
		"trims over a path":           {shape(many(4, path(1000)) + "," + trim + "," + trim), shape(path(400) + "," + trim + "," + trim)},
		"what a trim adds":            {shape(path(5200) + "," + trim), shape(path(5200) + "," + `{"ty":"pb","a":{"k":3}}`)},
		"round corners make more":     {shape(path(3000) + "," + many(2, rds)), shape(path(3000) + "," + many(2, `{"ty":"pb","a":{"k":3}}`))},
		"ridges":                      {shape(path(300) + "," + zig(200)), shape(path(300) + "," + zig(20))},
		"modifiers over a path":       {shape(rect + "," + many(5, rds)), shape(rect + "," + many(4, rds))},
		"repeaters":                   {shape(many(260, group(rect+","+repeat(1)))), shape(many(100, group(rect+","+repeat(1))))},
		"a grid in a group":           {shape(group(rect+","+repeat(16)) + "," + repeat(16)), shape(rect + "," + repeat(16) + "," + repeat(16))},
		"keyframes of a layer's path": {shown(240, shapeLayer(keyed(2000))), shown(240, shapeLayer(keyed(100)))},
		"keyframes under a repeater":  {shape(keyed(4000) + "," + repeat(100)), shape(keyed(100) + "," + repeat(100))},
		"a mask's points":             {shown(240, mask(2000)), shown(240, mask(100))},
		"numbers in a value":          {shape(`{"ty":"rc","s":{"k":[` + many(17, "9") + `]},"p":{"k":[0,0]},"r":{"k":0}}`), shape(`{"ty":"rc","s":{"k":[` + many(16, "9") + `]},"p":{"k":[0,0]},"r":{"k":0}}`)},
		"a gradient's opacity":        {shape(gradient(70)), shape(gradient(68))},
		"fine dashes":                 {shape(rect + "," + dash("0.0001", "0.0001")), shape(rect + "," + dash("0", "0.2"))},
		"dashes that become fine":     {shape(rect + "," + dash(`[{"t":0,"s":[9]},{"t":9,"s":[0.0001]}]`, "0")), shape(rect + "," + dash(`[{"t":0,"s":[9]},{"t":9,"s":[1]}]`, "0"))},
		"dashes along long lines":     {shape(many(300, `{"ty":"el","p":{"k":[0,0]},"s":{"k":[900,900]}}`) + "," + dash("1", "1")), shape(many(300, `{"ty":"el","p":{"k":[0,0]},"s":{"k":[900,900]}}`) + "," + dash("20", "20"))},
		"what a shape needs":          {shape(`{"ty":"rc","s":{"k":[9,9]},"p":{"k":[0,0]}}`), shape(rect)},
		"dashes a group enlarges":     {shape(scaled(rect, 1e6) + "," + dash("1", "1")), shape(scaled(rect+","+dash("1", "1"), 1e6))},
		"dashes a repeater enlarges":  {shape(rect + "," + strings.Replace(repeat(30), "[100,100]", "[200,200]", 1) + "," + dash("1", "1")), shape(rect + "," + repeat(30) + "," + dash("1", "1"))},
		"dashes a pucker enlarges":    {shape(rect + `,{"ty":"pb","a":{"k":1e6}},` + dash("1", "1")), shape(rect + `,{"ty":"pb","a":{"k":50}},` + dash("1", "1"))},
		"dashes on a wide zigzag":     {shape(rect + "," + strings.Replace(zig(9), `"k":3`, `"k":1e6`, 1) + "," + dash("1", "1")), shape(rect + "," + zig(9) + "," + dash("1", "1"))},
		"dashes on a round star":      {shape(star("1e7") + "," + dash("1", "1")), shape(star("50") + "," + dash("1", "1"))},
		"dashes on a long path":       {shape(line("1e6") + "," + dash("1", "1")), shape(line("1e3") + "," + dash("1", "1"))},
		"an easing below nothing":     {shape(rect + "," + dash(`[{"t":0,"s":[1],"i":{"x":[1],"y":[1]},"o":{"x":[0],"y":[-0.9]}},{"t":9,"s":[9]}]`, "0")), shape(rect + "," + dash(`[{"t":0,"s":[1],"i":{"x":[1],"y":[1]},"o":{"x":[0],"y":[0.9]}},{"t":9,"s":[9]}]`, "0"))},
		"numbers behind a truth":      {shape(`{"ty":"rc","s":{"k":[true,` + many(17, "9") + `]},"p":{"k":[0,0]},"r":{"k":0}}`), shape(rect)},
		"dashes by no number":         {shape(rect + `,{"ty":"pb","a":{"k":true}},` + dash("0.0001", "0.0001")), shape(rect + `,{"ty":"pb","a":{"k":1}},` + dash("1", "1"))},
		"a transform out of place":    {shape(group(`{"ty":"tr"},` + rect)), shape(group(rect + `,{"ty":"tr"}`))},
		"a path with a decoy":         {shape(strings.Replace(line("1e6"), `"c":false`, `"k":1,"c":false`, 1)), shape(line("1e6"))},
		"a size along a curve":        {shape(`{"ty":"el","p":{"k":[0,0]},"s":{"k":[{"t":0,"s":[9,9],"to":[1e7,0],"ti":[0,0]},{"t":9,"s":[9,9]}]}},` + dash("1", "1")), shape(`{"ty":"el","p":{"k":[0,0]},"s":{"k":[{"t":0,"s":[9,9],"to":[9,0],"ti":[0,0]},{"t":9,"s":[9,9]}]}},` + dash("1", "1"))},
		"a point in a list":           {shape(line("[9]")), shape(line("9"))},
		"two parents of one number":   {lottieOf(null(`"ind":1,`)+","+null(`"ind":1,`)+","+null(`"parent":1,`), ""), lottieOf(null(`"ind":1,`)+","+null(`"ind":1,`)+","+null(`"ind":2,`)+","+null(`"parent":2,`), "")},
	} {
		if _, _, err := CheckLottie([]byte(c.over)); err == nil {
			t.Errorf("%s: taken", name)
		}
		if _, _, err := CheckLottie([]byte(c.under)); err != nil {
			t.Errorf("%s: a little less: %v", name, err)
		}
	}
}

// What the library does without, or reads in its own way.
func TestCheckLottie_TakesWhatTheLibraryDoes(t *testing.T) {
	file := strings.Replace(lottieOf(`{"ty":3,"ind":true,"parent":"1",`+lottieKS+`,"masksProperties":[{"mode":"a","pt":{"k":{"c":true,"v":[],"i":[],"o":[]}}}]},`+
		shapeLayer(`{"ty":"sr","pt":{"k":5},"p":{"k":[0,0]},"r":{"k":0},"or":{"k":9},"os":{"k":0}},{"ty":"tw"}`)+`,{"ty":0,"refId":"c",`+lottieKS+`}`,
		`{"id":"c","layers":[]},{"id":"c","layers":[{"ty":5}]}`), `"v":"5.7.0"`, `"v":"4.1-beta"`, 1)
	_, out, err := CheckLottie([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"v":"4.1.0"`, `"x":{"a":0,"k":0}`, `"o":{"a":0,"k":100}`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
	if _, out, err = CheckLottie([]byte(lottieOf(shapeLayer(`{"ty":"gr","it":[]}`), ""))); err != nil || !strings.Contains(string(out), `"ty":"tr"`) {
		t.Errorf("a group without a transform: %v %s", err, out)
	}
	for _, gone := range []string{`"ind"`, `"parent"`, `"tw"`} {
		if strings.Contains(string(out), gone) {
			t.Errorf("%s in %s", gone, out)
		}
	}
}

func dotLottie(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := z.Create(name)
		if err == nil {
			_, err = w.Write([]byte(body))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCheckLottie_ReadsADotLottieArchive(t *testing.T) {
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	file := lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","u":"/images/","p":"dot.png","e":0,"w":1,"h":1}`)
	manifest := `{"animations":[{"id":"one"},{"id":"two"}]}`
	_, out, err := CheckLottie(dotLottie(t, map[string]string{"manifest.json": manifest, "animations/one.json": file, "images/dot.png": string(png)}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Assets []struct{ U, P string } }
	if json.Unmarshal(out, &got) != nil || len(got.Assets) != 1 || got.Assets[0].U != "" || !strings.HasPrefix(got.Assets[0].P, "data:image/png;base64,") {
		t.Errorf("its picture: %+v", got)
	}
	for name, c := range map[string]struct {
		files map[string]string
		want  error
	}{
		"no manifest":     {map[string]string{"animations/one.json": file}, ErrTypeRefused},
		"no animation":    {map[string]string{"manifest.json": manifest}, ErrTypeRefused},
		"no picture":      {map[string]string{"manifest.json": manifest, "a/one.json": file}, ErrTypeRefused},
		"one that swells": {map[string]string{"manifest.json": manifest, "a/one.json": strings.Repeat(" ", 40<<20)}, ErrTooLarge},
	} {
		if _, _, err := CheckLottie(dotLottie(t, c.files)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func FuzzCheckLottie(f *testing.F) {
	f.Add([]byte(ball(f)))
	f.Add([]byte(lottieOf(shapeLayer(`{"ty":"gf","g":{"p":2}}`), "")))
	f.Add([]byte(strings.TrimSuffix(lottieOf(shapeLayer(`{"ty":"fl","c":{"sid":"a"},"o":{"sid":"b"}}`), ""), "}") + `,"slots":{"a":{"p":{"k":[1,0,{"sid":"b"}]}},"b":{"p":{"sid":"a","k":9}}}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, out, err := CheckLottie(b)
		if err != nil {
			if Code(err) == "" {
				t.Fatalf("a refusal with no code: %v", err)
			}
			return
		}
		if _, again, err := CheckLottie(out); err != nil || !bytes.Equal(again, out) {
			t.Fatalf("what was built is not taken as it is: %v", err)
		}
	})
}

// A value a file names once and uses by its slot is put where it is used.
func TestCheckLottie_FillsItsSlots(t *testing.T) {
	file := strings.TrimSuffix(lottieOf(shapeLayer(`{"ty":"rc","s":{"k":[9,9]},"p":{"k":[0,0]},"r":{"k":0}},
	  {"ty":"fl","c":{"sid":"main"},"o":{"k":100}},{"ty":"fl","c":{"sid":"main","k":[1,0,0,1]},"o":{"k":100}}`), ""), "}") + `,"slots":{"main":{"p":{"a":0,"k":[0,1,0,1]}}}}`
	_, out, err := CheckLottie([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	// One slot in another is left as it is, and so has no value; one used too
	// often, or that holds a mask's path, counts as what it is filled with.
	slots := func(layer, slots string) string {
		return strings.TrimSuffix(lottieOf(layer, ""), "}") + `,"slots":{` + slots + `}}`
	}
	rect := `{"ty":"rc","s":{"k":[9,9]},"p":{"k":[0,0]},"r":{"k":0}},`
	path := func(n int) string {
		p := strings.TrimSuffix(strings.Repeat("[1,2],", n), ",")
		return `{"p":{"k":{"c":true,"v":[` + p + `],"i":[` + p + `],"o":[` + p + `]}}}`
	}
	nested := `"s0":{"p":{"k":[1]}}`
	for i := 1; i < 12; i++ {
		ref := fmt.Sprintf(`{"sid":"s%d"}`, i-1)
		nested += fmt.Sprintf(`,"s%d":{"p":{"k":[%s]}}`, i, strings.TrimSuffix(strings.Repeat(ref+",", 20), ","))
	}
	var junk strings.Builder
	for i := range 100_000 {
		fmt.Fprintf(&junk, `,"j%d":0`, i)
	}
	start := time.Now()
	for name, c := range map[string]struct {
		file string
		want error
	}{
		"slots in slots":      {slots(shapeLayer(rect+`{"ty":"fl","c":{"sid":"s11"},"o":{"k":100}}`), nested), nil},
		"one used many times": {slots(shapeLayer(strings.Repeat(`{"ty":"el","s":{"k":[9,9]},"p":{"sid":"big"}},`, 4000)+rect+`{"ty":"no"}`), `"big":`+path(20000)), ErrTooLarge},
		"one of junk":         {slots(shapeLayer(strings.Repeat(`{"ty":"el","s":{"k":[9,9]},"p":{"sid":"junk"}},`, 4000)+rect+`{"ty":"no"}`), `"junk":{"p":{"k":[1,2]`+junk.String()+`}}`), ErrTooLarge},
		"a mask's path":       {slots(`{"ty":3,`+lottieKS+`,"masksProperties":[`+strings.TrimSuffix(strings.Repeat(`{"mode":"a","pt":{"sid":"big"}},`, 40), ",")+`]}`, `"big":`+path(16000)), ErrTooLarge},
	} {
		if _, out, err := CheckLottie([]byte(c.file)); !errors.Is(err, c.want) || strings.Contains(string(out), "sid") || len(out) > 10000 {
			t.Errorf("%s: %v, %d bytes, want %v", name, err, len(out), c.want)
		}
	}
	if took := time.Since(start); took > 10*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
		t.Errorf("they took %s", took)
	}
	if strings.Count(string(out), `"c":{"a":0,"k":[0,1,0,1]}`) != 2 || strings.Contains(string(out), "sid") {
		t.Errorf("built %s", out)
	}
}
