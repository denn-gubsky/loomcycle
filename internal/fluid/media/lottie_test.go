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
		"not JSON":                    {"RIFF", ErrTypeRefused},
		"another JSON file":           {`{"a":1}`, ErrTypeRefused},
		"two values":                  {ball(t) + "{}", ErrMalformed},
		"too large":                   {strings.Repeat(" ", MaxLottieBytes) + "{}", ErrTooLarge},
		"an expression":               {strings.Replace(ball(t), `"k":100,"ix":11`, `"k":100,"x":"var $bm_rt = time"`, 1), ErrTypeRefused},
		"a text layer":                {lottieOf(`{"ty":5,`+lottieKS+`,"t":{}}`, ""), ErrTypeRefused},
		"an audio layer":              {lottieOf(`{"ty":6,`+lottieKS+`}`, ""), ErrTypeRefused},
		"an unknown shape":            {lottieOf(shapeLayer(`{"ty":"zz"}`), ""), ErrTypeRefused},
		"a picture elsewhere":         {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","u":"https://x.example/","p":"a.png","e":0}`), ErrTypeRefused},
		"a picture's address":         {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"https://x.example/a.png","e":1}`), ErrTypeRefused},
		"an SVG picture":              {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"data:image/svg+xml;base64,`+svg+`","e":1}`), ErrTypeRefused},
		"an SVG named a PNG":          {lottieOf(`{"ty":2,"refId":"p",`+lottieKS+`}`, `{"id":"p","p":"data:image/png;base64,`+svg+`","e":1}`), ErrTypeRefused},
		"no such composition":         {lottieOf(`{"ty":0,"refId":"gone",`+lottieKS+`}`, ""), ErrMalformed},
		"a composition in itself":     {lottieOf(`{"ty":0,"refId":"c",`+lottieKS+`}`, `{"id":"c","layers":[{"ty":0,"refId":"c",`+lottieKS+`}]}`), ErrMalformed},
		"compositions that multiply":  {lottieOf(`{"ty":0,"refId":"c11",`+lottieKS+`}`, strings.Join(comps, ",")), ErrTooLarge},
		"compositions too deep":       {lottieOf(`{"ty":0,"refId":"c0",`+lottieKS+`}`, strings.Join(tower, ",")), ErrMalformed},
		"a repeater":                  {lottieOf(shapeLayer(rect+","+repeat("1000000")), ""), ErrTooLarge},
		"repeaters that multiply":     {lottieOf(shapeLayer(rect+","+repeat("100")+","+repeat("100")), ""), ErrTooLarge},
		"a repeater that grows":       {lottieOf(shapeLayer(rect+","+repeat(`[{"t":0,"s":[1]},{"t":9,"s":[90000]}]`)), ""), ErrTooLarge},
		"a repeater that overshoots":  {lottieOf(shapeLayer(rect+","+repeat(`[{"t":0,"s":[1],"i":{"x":[1],"y":[900]},"o":{"x":[0],"y":[900]}},{"t":9,"s":[9]}]`)), ""), ErrTooLarge},
		"a star of many points":       {lottieOf(shapeLayer(`{"ty":"sr","sy":2,"pt":{"k":1e6},"p":{"k":[0,0]},"r":{"k":0},"or":{"k":9},"os":{"k":0}}`), ""), ErrTooLarge},
		"a gradient of many colours":  {lottieOf(shapeLayer(`{"ty":"gf","t":1,"s":{"k":[0,0]},"e":{"k":[9,9]},"g":{"p":1e6,"k":{"k":[0,0,0,0]}}}`), ""), ErrMalformed},
		"a layer's own parent":        {lottieOf(`{"ty":3,"ind":1,"parent":2,`+lottieKS+`},{"ty":3,"ind":2,"parent":1,`+lottieKS+`}`, ""), ErrMalformed},
		"a huge canvas":               {strings.Replace(ball(t), `"w":100,"h":50,"ddd"`, `"w":100000,"h":50,"ddd"`, 1), ErrDimensions},
		"an hour":                     {strings.Replace(ball(t), `"op":60,"w"`, `"op":108000,"w"`, 1), ErrDuration},
		"no end":                      {strings.Replace(ball(t), `"op":60,"w"`, `"op":0,"w"`, 1), ErrMalformed},
		"a colour that is no colour":  {lottieOf(`{"ty":1,"sw":9,"sh":9,"sc":"url(https://x.example)",`+lottieKS+`}`, ""), ErrMalformed},
		"a group without a transform": {lottieOf(shapeLayer(`{"ty":"gr","it":[`+rect+`]}`), ""), ErrMalformed},
	} {
		if _, out, err := CheckLottie([]byte(c.file)); !errors.Is(err, c.want) || out != nil {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if _, _, err := CheckLottie([]byte(lottieOf(shapeLayer(rect+","+repeat("20")), ""))); err != nil {
		t.Errorf("a small repeater: %v", err)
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
