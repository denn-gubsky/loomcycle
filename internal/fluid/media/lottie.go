package media

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
)

// A Lottie animation (RFC IR §4.9) is data a library draws in the page
// itself, so it is not only checked but built again: what CheckLottie
// answers holds the known parts of the file and nothing else. The library
// writes a layer's names into the page as ids and classes, loads fonts and
// pictures by address, runs expressions in its full build, and repeats
// shapes as often as the file says; none of that may come through.

// TypeLottie is the media type a checked animation is kept and served as.
// The registered one, video/lottie+json, would read as a video.
const TypeLottie = "application/json"

// The bounds of an animation. Layers and shapes are counted as they are
// drawn: a composition once for each layer that shows it, a repeated shape
// once for each copy, a path once for each fill, line and modifier it is
// under.
const (
	MaxLottieBytes    = 2 << 20
	maxLottieLayers   = 1000
	maxLottieShapes   = 15000
	maxLottieSide     = 4096
	maxLottieRate     = 120
	maxLottieSeconds  = 600
	maxLottieMarkers  = 100
	maxLottieAssets   = 500
	maxLottieDepth    = 60
	maxLottieNumber   = 1e7
	maxLottiePictures = 20
	maxLottieString   = 200
	// maxLottieParts is more than a file within MaxLottieBytes can hold, so
	// only one that uses its slots over and over reaches it.
	maxLottieParts = 1 << 20
	// maxLottiePoints bounds a star's or polygon's corners, and
	// maxLottieStops a gradient's: the library loops over each.
	maxLottiePoints = 200
	maxLottieStops  = 32
	maxLottieDashes = 128 // the lengths in a line's pattern
	// maxLottieModifiers is how many modifiers one path may be under: each
	// works on what the one before it made.
	maxLottieModifiers = 4
	maxLottieRepeaters = 2
	// verticesDrawn is how many vertices weigh as one shape in each frame,
	// vertexTrimmed what a trim adds for one, and repeaterShapes what a
	// repeater does beside its copies.
	verticesDrawn  = 10
	vertexTrimmed  = 2
	repeaterShapes = 60
	// modifiedShapes is how many times that a path weighs once a modifier
	// makes it anew, dashesDrawn how many dashes weigh as one shape, and
	// partsPerShape how many of a value's parts, which are copied with each
	// copy of a shape and gone through in each frame.
	modifiedShapes = 3
	dashesDrawn    = 5
	partsPerShape  = 100
	// maxLottieValues is how many numbers one value has at one time, a path
	// or a gradient aside: a colour has four.
	maxLottieValues = 16
)

// LottieInfo is what CheckLottie learned of an animation.
type LottieInfo struct {
	Width, Height int
	DurationMS    int64
	// Markers are the names of its parts, in order.
	Markers []string
}

// CheckLottie checks b as a Lottie animation, a JSON file or a .lottie
// archive's first one, and answers it built again from
// its known parts. Refused: an expression, a text layer, a font, a picture
// that is not in the file, a layer or shape of an unknown kind, and more
// than the bounds.
func CheckLottie(b []byte) (LottieInfo, []byte, error) {
	var info LottieInfo
	if len(b) > MaxLottieBytes {
		return info, nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(b), MaxLottieBytes)
	}
	var files map[string]*zip.File
	if bytes.HasPrefix(b, []byte("PK\x03\x04")) {
		var err error
		if b, files, err = openDotLottie(b); err != nil {
			return info, nil, err
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	var root any
	if dec.Decode(&root) != nil {
		return info, nil, fmt.Errorf("%w: not a Lottie JSON file", ErrTypeRefused)
	}
	if _, err := dec.Token(); err != io.EOF {
		return info, nil, malformed("more than one JSON value")
	}
	top, ok := root.(map[string]any)
	layers, hasLayers := top["layers"].([]any)
	if !ok || !hasLayers {
		return info, nil, fmt.Errorf("%w: not a Lottie JSON file (it has no layers)", ErrTypeRefused)
	}
	c := lottieCheck{widest: maxLottieValues, files: files, assets: map[string]any{}, weights: map[string]lottieWeight{}, open: map[string]bool{}}
	out, err := c.root(top, layers, &info)
	if err != nil {
		return LottieInfo{}, nil, err
	}
	clean, err := json.Marshal(out)
	if err != nil {
		return LottieInfo{}, nil, malformed("%v", err)
	}
	if len(clean) > MaxLottieBytes {
		return LottieInfo{}, nil, fmt.Errorf("%w: %d bytes once read, at most %d", ErrTooLarge, len(clean), MaxLottieBytes)
	}
	return info, clean, nil
}

// openDotLottie reads a .lottie archive's animation, the one its manifest
// names first, and answers it with the archive's files by path.
func openDotLottie(b []byte) ([]byte, map[string]*zip.File, error) {
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, nil, malformed("a .lottie archive: %v", err)
	}
	if len(z.File) > maxLottieAssets {
		return nil, nil, malformed("a .lottie archive of %d files, at most %d", len(z.File), maxLottieAssets)
	}
	files := map[string]*zip.File{}
	for _, f := range z.File {
		files[f.Name] = f
	}
	var manifest struct {
		Animations []struct {
			ID string `json:"id"`
		} `json:"animations"`
	}
	if f := files["manifest.json"]; f != nil {
		m, err := readPacked(f)
		if err != nil {
			return nil, nil, err
		}
		_ = json.Unmarshal(m, &manifest)
	}
	if len(manifest.Animations) > 0 {
		id := manifest.Animations[0].ID
		for _, name := range []string{"animations/" + id + ".json", "a/" + id + ".json"} {
			if f := files[name]; f != nil {
				animation, err := readPacked(f)
				return animation, files, err
			}
		}
	}
	return nil, nil, fmt.Errorf("%w: a .lottie archive whose manifest names no animation it holds", ErrTypeRefused)
}

// readPacked reads one file of an archive, at most MaxLottieBytes of it
// whatever size the archive states.
func readPacked(f *zip.File) ([]byte, error) {
	r, err := f.Open()
	if err != nil {
		return nil, malformed("a file of a .lottie archive: %v", err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(io.LimitReader(r, MaxLottieBytes+1))
	if err != nil {
		return nil, malformed("a file of a .lottie archive: %v", err)
	}
	if len(b) > MaxLottieBytes {
		return nil, fmt.Errorf("%w: a file of a .lottie archive is over %d bytes", ErrTooLarge, MaxLottieBytes)
	}
	return b, nil
}

// lottieWeight is what drawing something costs.
type lottieWeight struct{ layers, shapes int }

type lottieCheck struct {
	files    map[string]*zip.File    // of a .lottie archive, by path
	assets   map[string]any          // the file's assets by id
	weights  map[string]lottieWeight // of the compositions checked
	open     map[string]bool         // compositions being checked, to see a cycle
	clean    []any                   // the assets built again
	slots    map[string]any          // values the file names once and uses by "sid"
	filling  bool                    // a slot's value is being read
	parts    int                     // of the values built, those from slots each time
	widest   int                     // how many numbers one value may have at one time
	pictures int
	pixels   int // of the pictures
}

func (c *lottieCheck) root(top map[string]any, layers []any, info *LottieInfo) (map[string]any, error) {
	w, h := num(top["w"]), num(top["h"])
	if !(w >= 1 && w <= maxLottieSide && h >= 1 && h <= maxLottieSide) {
		return nil, fmt.Errorf("%w: an animation is 1 to %d pixels a side", ErrDimensions, maxLottieSide)
	}
	fr, ip, op := num(top["fr"]), num(top["ip"]), num(top["op"])
	if !(fr >= 1 && fr <= maxLottieRate) || !(op > ip) || math.Abs(ip) > maxLottieNumber {
		return nil, malformed("an animation needs fr, 1 to %d frames a second, and op after ip", maxLottieRate)
	}
	if sec := (op - ip) / fr; sec > maxLottieSeconds {
		return nil, fmt.Errorf("%w: an animation is at most %d seconds long", ErrDuration, maxLottieSeconds)
	}
	info.Width, info.Height = int(math.Ceil(w)), int(math.Ceil(h))
	info.DurationMS = max(1, int64((op-ip)/fr*1000))
	list, _ := top["assets"].([]any)
	if len(list) > maxLottieAssets {
		return nil, malformed("%d assets, at most %d", len(list), maxLottieAssets)
	}
	for _, a := range list {
		m, _ := a.(map[string]any)
		id, _ := m["id"].(string)
		if id == "" || len(id) > maxLottieString {
			return nil, malformed("an asset has no id")
		}
		if _, twice := c.assets[id]; !twice { // the library takes the first
			c.assets[id] = m
		}
	}
	c.slots, _ = top["slots"].(map[string]any)
	kept, _, err := c.layers(layers, 0)
	if err != nil {
		return nil, err
	}
	// The library reads an old file's colours and closed paths by its version.
	version, _ := top["v"].(string)
	if version = lottieVersion.FindString(version); version == "" {
		version = "5.7.0"
	}
	for strings.Count(version, ".") < 2 {
		version += ".0"
	}
	out := map[string]any{"v": version, "fr": fr, "ip": ip, "op": op, "w": w, "h": h, "ddd": 0, "layers": kept, "assets": c.clean}
	if c.clean == nil {
		out["assets"] = []any{}
	}
	marks, _ := top["markers"].([]any)
	if len(marks) > maxLottieMarkers {
		return nil, malformed("%d markers, at most %d", len(marks), maxLottieMarkers)
	}
	cleanMarks := []any{}
	for _, a := range marks {
		m, _ := a.(map[string]any)
		name, tm, dr := markerName(m["cm"]), num(m["tm"]), num(m["dr"])
		if name == "" || math.IsNaN(tm) || math.Abs(tm) > maxLottieNumber {
			continue // nothing could name it
		}
		if !(dr >= 0 && dr <= maxLottieNumber) {
			dr = 0
		}
		cleanMarks = append(cleanMarks, map[string]any{"cm": name, "tm": tm, "dr": dr})
		info.Markers = append(info.Markers, name)
	}
	out["markers"] = cleanMarks
	return out, nil
}

// markerName is a marker's name: its comment, or the name in the JSON some
// exporters put there. "" when it has none that can be used.
func markerName(v any) string {
	s, _ := v.(string)
	var in struct {
		Name string `json:"name"`
	}
	if strings.HasPrefix(strings.TrimSpace(s), "{") && json.Unmarshal([]byte(s), &in) == nil {
		s = in.Name
	}
	s = strings.TrimSpace(s)
	if len(s) > maxLottieString || strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	return s
}

// num is v as a number, NaN when it is none.
func num(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return math.NaN()
}

// What a layer keeps. Not kept: its names (nm, mn, ln, cl, tg), effects (ef,
// which the light build does not draw), styles, expressions' helpers and
// anything new.
var (
	lottieLayerFlags = []string{"ddd", "ind", "parent", "ip", "op", "st", "sr", "ao", "bm", "td", "tt", "tp", "hd", "ct"}
	lottieHex        = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)
	lottieVersion    = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){0,2}`)
)

func (c *lottieCheck) layers(list []any, depth int) ([]any, lottieWeight, error) {
	var sum lottieWeight
	if depth > maxLottieDepth {
		return nil, sum, malformed("compositions nested over %d deep", maxLottieDepth)
	}
	out := make([]any, 0, len(list))
	for _, v := range list {
		l, ok := v.(map[string]any)
		if !ok {
			return nil, sum, malformed("a layer is not an object")
		}
		kept, w, err := c.layer(l, depth)
		if err != nil {
			return nil, sum, err
		}
		sum.layers += w.layers
		sum.shapes += w.shapes
		if err := sum.check(); err != nil {
			return nil, sum, err
		}
		out = append(out, kept)
	}
	return out, sum, checkParents(out)
}

// checkParents refuses layers that are, over any number of steps, their own
// parent, which the library follows without end, and two layers that a third
// could each have as its parent, all of which it follows.
func checkParents(layers []any) error {
	parent, seen, named := map[float64]float64{}, map[float64]int{}, map[float64]bool{}
	for _, v := range layers {
		l := v.(map[string]any)
		ind, hasInd := l["ind"].(float64)
		of, hasParent := l["parent"].(float64)
		if hasInd {
			seen[ind]++
		}
		if hasParent {
			named[of] = true
		}
		if hasInd && hasParent {
			parent[ind] = of
		}
	}
	for at := range named {
		if seen[at] > 1 {
			return malformed("two layers have the number another names as its parent")
		}
	}
	for at := range parent {
		steps := 0
		for p, ok := parent[at]; ok; p, ok = parent[p] {
			if steps++; steps > len(parent) {
				return malformed("a layer is its own parent")
			}
		}
	}
	return nil
}

func (w lottieWeight) check() error {
	if w.layers > maxLottieLayers || w.shapes > maxLottieShapes {
		return fmt.Errorf("%w: over %d layers or %d shapes, each counted as often as it is drawn", ErrTooLarge, maxLottieLayers, maxLottieShapes)
	}
	return nil
}

func (c *lottieCheck) layer(l map[string]any, depth int) (map[string]any, lottieWeight, error) {
	w, before := lottieWeight{layers: 1}, c.parts
	ty := num(l["ty"])
	out := map[string]any{"ty": ty}
	if err := scalars(out, l, lottieLayerFlags); err != nil {
		return nil, w, err
	}
	for _, k := range []string{"ind", "parent", "tp"} {
		if _, ok := out[k].(float64); !ok {
			delete(out, k)
		}
	}
	if sr, ok := out["sr"].(float64); ok && !(sr >= 0.001 && sr <= 1000) {
		return nil, w, malformed("a layer's stretch is out of range")
	}
	if err := c.props(out, l, "ks", "tm"); err != nil {
		return nil, w, err
	}
	if m, ok := l["masksProperties"]; ok {
		masks, ok := m.([]any)
		if !ok || len(masks) > maxLottieShapes {
			return nil, w, malformed("a layer's masks are not a list")
		}
		var kept []any
		for _, v := range masks {
			mask, _ := v.(map[string]any)
			mode, _ := mask["mode"].(string)
			one := map[string]any{"mode": mode}
			if len(mode) != 1 || !strings.Contains("nasidlf", mode) {
				return nil, w, malformed("a mask has no known mode")
			}
			if err := scalars(one, mask, []string{"inv", "cl"}); err != nil {
				return nil, w, err
			}
			if err := c.props(one, mask, "pt", "o", "x", "f"); err != nil {
				return nil, w, err
			}
			if one["pt"] == nil {
				return nil, w, malformed("a mask has no path")
			}
			for k, or := range map[string]float64{"x": 0, "o": 100} {
				if one[k] == nil { // the library needs both
					one[k] = map[string]any{"a": 0.0, "k": or}
				}
			}
			w.shapes++
			kept = append(kept, one)
		}
		if len(kept) > 0 {
			out["hasMask"], out["masksProperties"] = true, kept
		}
	}
	w.shapes += (c.parts - before) / partsPerShape
	switch ty {
	case 0: // a composition
		id, _ := l["refId"].(string)
		in, err := c.composition(id, depth+1)
		if err != nil {
			return nil, w, err
		}
		w.layers += in.layers
		w.shapes += in.shapes
		out["refId"] = id
		err = scalars(out, l, []string{"w", "h"})
		return out, w, err
	case 1: // a solid
		if err := scalars(out, l, []string{"sw", "sh"}); err != nil {
			return nil, w, err
		}
		sc, _ := l["sc"].(string)
		if !lottieHex.MatchString(sc) {
			return nil, w, malformed("a solid layer's colour is not #rrggbb")
		}
		out["sc"] = sc
	case 2: // a picture
		id, _ := l["refId"].(string)
		if err := c.picture(id); err != nil {
			return nil, w, err
		}
		out["refId"] = id
	case 3: // nothing: a parent for others
	case 4: // shapes
		list, _ := l["shapes"].([]any)
		kept, n, err := c.shapes(list, paint{times: 1, grow: 1}, 0)
		if err != nil {
			return nil, w, err
		}
		w.shapes += n
		out["shapes"] = kept
	case 5:
		return nil, w, fmt.Errorf("%w: a text layer; turn the text into shapes when you export", ErrTypeRefused)
	default:
		return nil, w, fmt.Errorf("%w: a layer of kind %v, which the page does not draw", ErrTypeRefused, l["ty"])
	}
	return out, w, w.check()
}

// composition checks asset id as a composition, once, and answers what one
// layer showing it costs.
func (c *lottieCheck) composition(id string, depth int) (lottieWeight, error) {
	if w, ok := c.weights[id]; ok {
		return w, nil
	}
	a, _ := c.assets[id].(map[string]any)
	list, ok := a["layers"].([]any)
	if !ok {
		return lottieWeight{}, malformed("a layer names a composition the file does not hold")
	}
	if c.open[id] {
		return lottieWeight{}, malformed("a composition shows itself")
	}
	c.open[id] = true
	kept, w, err := c.layers(list, depth)
	delete(c.open, id)
	if err != nil {
		return w, err
	}
	c.weights[id] = w
	c.clean = append(c.clean, map[string]any{"id": id, "layers": kept})
	return w, nil
}

// picture checks asset id as a picture held in the file itself.
func (c *lottieCheck) picture(id string) error {
	key := "picture\x00" + id
	if _, ok := c.weights[key]; ok {
		return nil
	}
	a, _ := c.assets[id].(map[string]any)
	a, err := c.slotted(a)
	if err != nil {
		return err
	}
	p, _ := a["p"].(string)
	head, data, inline := strings.Cut(p, ";base64,")
	mt := strings.TrimPrefix(head, "data:")
	inline = inline && (mt == TypePNG || mt == TypeJPEG || mt == TypeWebP || mt == "image/jpg")
	var packed *zip.File
	for _, dir := range []string{"images/", "i/"} {
		if f := c.files[dir+p]; f != nil && packed == nil {
			packed = f
		}
	}
	if !inline && packed == nil {
		return fmt.Errorf("%w: a picture that is not in the file; embed it as PNG, JPEG or WebP when you export", ErrTypeRefused)
	}
	if c.pictures++; c.pictures > maxLottiePictures {
		return fmt.Errorf("%w: over %d pictures", ErrTooLarge, maxLottiePictures)
	}
	if _, twice := c.weights[id]; twice {
		return malformed("an asset is both a picture and a composition")
	}
	var raw []byte
	if packed != nil {
		raw, err = readPacked(packed)
	} else if raw, err = base64.StdEncoding.DecodeString(data); err != nil {
		err = malformed("a picture's base64: %v", err)
	}
	if err != nil {
		return err
	}
	info, clean, err := CheckPicture(raw, Limits{MaxBytes: MaxLottieBytes, MaxWidth: maxLottieSide, MaxHeight: maxLottieSide, MaxPixels: maxLottieSide * maxLottieSide, MaxFrames: 1})
	if err != nil {
		return err
	}
	if info.MediaType != TypePNG && info.MediaType != TypeJPEG && info.MediaType != TypeWebP {
		return fmt.Errorf("%w: a picture in the file is %s", ErrTypeRefused, info.MediaType)
	}
	if c.pixels += info.Width * info.Height; c.pixels > maxLottieSide*maxLottieSide {
		return fmt.Errorf("%w: pictures of over %d pixels in all", ErrTooLarge, maxLottieSide*maxLottieSide)
	}
	w, h := num(a["w"]), num(a["h"])
	if !(w >= 1 && w <= maxLottieSide && h >= 1 && h <= maxLottieSide) {
		w, h = float64(info.Width), float64(info.Height)
	}
	c.weights[key] = lottieWeight{}
	c.clean = append(c.clean, map[string]any{"id": id, "w": w, "h": h, "u": "", "e": 1,
		"p": "data:" + info.MediaType + ";base64," + base64.StdEncoding.EncodeToString(clean)})
	return nil
}

// lottieShapes is what each kind of shape keeps, its plain values and its
// animated ones, and which of them the library cannot do without.
var lottieShapes = map[string]struct{ plain, animated, need []string }{
	"sh": {[]string{"d", "ind", "closed"}, []string{"ks"}, []string{"ks"}},
	"el": {[]string{"d"}, []string{"p", "s"}, []string{"p", "s"}},
	"rc": {[]string{"d"}, []string{"p", "s", "r"}, []string{"p", "s", "r"}},
	"sr": {[]string{"d", "sy"}, []string{"pt", "p", "r", "ir", "is", "or", "os"}, []string{"pt", "p", "r", "or", "os"}},
	"fl": {[]string{"r", "bm"}, []string{"c", "o"}, []string{"c", "o"}},
	"st": {[]string{"lc", "lj", "ml", "bm"}, []string{"c", "o", "w", "ml2"}, []string{"c", "o", "w"}},
	"gf": {[]string{"r", "t", "bm"}, []string{"o", "s", "e", "h", "a"}, []string{"o", "s", "e"}},
	"gs": {[]string{"t", "lc", "lj", "ml", "bm"}, []string{"o", "w", "s", "e", "h", "a", "ml2"}, []string{"o", "w", "s", "e"}},
	"no": {},
	"tr": {nil, []string{"a", "p", "s", "r", "o", "sk", "sa", "so", "eo"}, nil},
	"tm": {[]string{"m"}, []string{"s", "e", "o"}, []string{"s", "e", "o"}},
	"rd": {nil, []string{"r"}, []string{"r"}},
	"pb": {nil, []string{"a"}, []string{"a"}},
	"zz": {nil, []string{"s", "r", "pt"}, []string{"s", "r", "pt"}},
	"rp": {[]string{"m"}, []string{"c", "o"}, []string{"c", "o"}},
}

// paint is what the shapes standing before a place in a list are under
// there: what follows them, in their own list and in those around it.
type paint struct {
	over int // the fills, lines and modifiers, each of which goes over every path
	// modifiers of over change the path itself.
	modifiers int
	trims     int     // of modifiers: each measures the path along its length
	repeaters int     // of modifiers
	around    int     // of repeaters: those in the lists around this one
	dashes    float64 // how many dashes the lines make of one unit of length here
	fold      float64 // the length a zigzag adds at each vertex
	times     float64 // how often each shape stands in the drawing
	grow      float64 // how many vertices the modifiers make of one
}

// shapes checks a list of shapes and answers what they cost. The library
// goes from the last to the first, and so does this: a fill, a line or a
// modifier takes every path before it, and a repeater puts all that stands
// before it, other repeaters too, there again for each copy.
func (c *lottieCheck) shapes(list []any, under paint, depth int) ([]any, int, error) {
	if depth > maxLottieDepth {
		return nil, 0, malformed("groups nested over %d deep", maxLottieDepth)
	}
	under.around = under.repeaters
	out, cost := make([]any, 0, len(list)), 0.0
	for i, v := range slices.Backward(list) {
		s, _ := v.(map[string]any)
		ty, _ := s["ty"].(string)
		if ty == "mm" || ty == "tw" { // a merge or a twist, which the library does not draw
			continue
		}
		one := map[string]any{"ty": ty}
		if err := scalars(one, s, []string{"hd"}); err != nil {
			return nil, 0, err
		}
		if ty == "tr" && i != len(list)-1 {
			// It would hold for the whole list all the same.
			return nil, 0, malformed("a group's transform is not its last part")
		}
		cost += under.times
		if ty == "op" { // the library takes seconds over a few of them
			return nil, 0, fmt.Errorf("%w: an offset path; turn it into a plain path when you export", ErrTypeRefused)
		}
		if ty == "gr" {
			in, _ := s["it"].([]any)
			kept, n, err := c.shapes(in, under, depth+1)
			if err != nil {
				return nil, 0, err
			}
			cost += float64(n)
			if n := len(kept); n == 0 || kept[n-1].(map[string]any)["ty"] != "tr" {
				// Without one the library takes that of a group around it.
				still := func(k any) any { return map[string]any{"a": 0.0, "k": k} }
				kept = append(kept, map[string]any{"ty": "tr", "a": still([]any{0.0, 0.0}), "p": still([]any{0.0, 0.0}),
					"s": still([]any{100.0, 100.0}), "r": still(0.0), "o": still(100.0)})
			}
			one["it"] = kept
		} else {
			known, ok := lottieShapes[ty]
			if !ok {
				return nil, 0, fmt.Errorf("%w: a shape of kind %.10q, which the page does not draw", ErrTypeRefused, ty)
			}
			before, times := c.parts, under.times
			if err := scalars(one, s, known.plain); err != nil {
				return nil, 0, err
			}
			if err := c.props(one, s, known.animated...); err != nil {
				return nil, 0, err
			}
			for _, k := range known.need {
				if one[k] == nil {
					return nil, 0, malformed("a shape of kind %s has no %s", ty, k)
				}
			}
			n, err := c.shapeParts(ty, one, s, &under)
			if err != nil {
				return nil, 0, err
			}
			cost += n + times*float64((c.parts-before)/partsPerShape)
		}
		if !(cost <= maxLottieShapes) {
			return nil, 0, lottieWeight{shapes: maxLottieShapes + 1}.check()
		}
		out = append(out, one)
	}
	slices.Reverse(out)
	return out, int(math.Ceil(cost)), nil
}

// drawn is what a path of n vertices and that length costs under p, beyond
// being there. The
// rates are measured: one shape is what a rectangle takes to draw, some 3
// microseconds.
func (p paint) drawn(n, length float64) float64 {
	n *= p.grow
	each := float64(max(p.over, 1))*(1+n/verticesDrawn) + float64(p.trims)*n*vertexTrimmed/modifiedShapes
	if p.modifiers > 0 {
		each *= modifiedShapes
	}
	dashes := 0.0
	if p.dashes != 0 { // not a number stays that, and is refused
		dashes = p.times * p.dashes * (length + p.fold*n) / dashesDrawn
	}
	return p.times*(each-1) + dashes
}

// shapeParts adds what a kind of shape holds beyond its values, answers what
// it costs, and puts what stands before it under it.
func (c *lottieCheck) shapeParts(ty string, one, s map[string]any, under *paint) (float64, error) {
	cost := 0.0
	switch ty {
	case "sh":
		if one["ks"].(map[string]any)["k"] == nil {
			return 0, malformed("a path has no points")
		}
		cost = under.drawn(widestPath(one["ks"]))
	case "el", "rc":
		cost = under.drawn(4, 4*largest(one["s"]))
	case "sr":
		most := largest(one["pt"])
		if !(most <= maxLottiePoints) {
			return 0, fmt.Errorf("%w: a star or polygon has at most %d points", ErrTooLarge, maxLottiePoints)
		}
		reach := largest(one["or"])
		if one["sy"] == 1.0 { // a star
			if one["ir"] == nil || one["is"] == nil {
				return 0, malformed("a star has no inner radius")
			}
			most *= 2
			reach += largest(one["ir"])
		}
		// Its roundness lengthens the handles.
		cost = under.drawn(most, 2*most*reach*(1+(largest(one["os"])+largest(one["is"]))/50))
	case "tr":
		// The library writes a group's transform into the paths that the
		// lines outside the group draw.
		if under.dashes > 0 {
			under.dashes *= stretch(one)
		}
	case "fl", "st", "gf", "gs", "no":
		under.over++
	case "tm", "rd", "pb", "zz", "rp":
		if under.over++; under.modifiers >= maxLottieModifiers {
			return 0, fmt.Errorf("%w: over %d modifiers (trims, repeaters and the like) on one path", ErrTooLarge, maxLottieModifiers)
		}
		under.modifiers++
		switch ty {
		case "pb":
			// It moves the points and their handles apart by that much.
			if under.dashes > 0 {
				under.dashes *= 1 + largest(one["a"])/50
			}
		case "tm":
			under.trims++
			under.grow *= 2
		case "rd":
			under.grow *= 3
		case "zz":
			ridges := largest(one["r"])
			if !(ridges <= maxLottiePoints) {
				return 0, fmt.Errorf("%w: a zigzag has at most %d ridges a side", ErrTooLarge, maxLottiePoints)
			}
			under.grow *= ridges + 3
			under.fold += 2 * largest(one["s"])
		}
	}
	if ty == "rp" {
		copies, offset := math.Ceil(largest(one["c"])), largest(one["o"])
		if !(copies <= maxLottieShapes) || !(offset <= maxLottieShapes) {
			return 0, fmt.Errorf("%w: a repeater's copies", ErrTooLarge)
		}
		if under.repeaters++; under.repeaters > maxLottieRepeaters {
			return 0, fmt.Errorf("%w: over %d repeaters on one path", ErrTooLarge, maxLottieRepeaters)
		}
		// It goes through the whole layer again when it has made its copies.
		cost = under.times * (copies + repeaterShapes)
		under.times *= copies + 1
		if under.around > 0 {
			// One in a list around it copies both this one and its copies.
			under.times *= copies + 1
		}
		tr, _ := s["tr"].(map[string]any)
		kept := map[string]any{"ty": "tr"}
		if err := c.props(kept, tr, lottieShapes["tr"].animated...); err != nil {
			return 0, err
		}
		for _, k := range []string{"s", "so", "eo"} {
			if kept[k] == nil {
				return 0, malformed("a repeater's transform has no %s", k)
			}
		}
		if under.dashes > 0 { // each copy is that much larger than the last
			under.dashes *= math.Pow(stretch(kept), copies+offset)
		}
		one["tr"] = kept
	}
	if ty == "gf" || ty == "gs" {
		g, _ := s["g"].(map[string]any)
		stops := num(g["p"])
		kept := map[string]any{"p": stops}
		if !(stops >= 1 && stops <= maxLottieStops && stops == math.Trunc(stops)) {
			return cost, malformed("a gradient has 1 to %d colours", maxLottieStops)
		}
		// After the colours come the places of its opacity, two numbers each.
		c.widest = 4*int(stops) + 2*maxLottieStops
		err := c.props(kept, g, "k")
		if c.widest = maxLottieValues; err != nil {
			return cost, err
		}
		if kept["k"] == nil {
			return cost, malformed("a gradient has no colours")
		}
		one["g"] = kept
	}
	if d, ok := s["d"].([]any); ok && (ty == "st" || ty == "gs") { // dashes
		if len(d) > maxLottieDashes {
			return cost, malformed("a line has over %d dashes", maxLottieDashes)
		}
		var kept []any
		for _, v := range d {
			m, _ := v.(map[string]any)
			n, _ := m["n"].(string)
			dash := map[string]any{"n": n}
			if n != "d" && n != "g" && n != "o" {
				return cost, malformed("a dash of an unknown kind")
			}
			if err := c.props(dash, m, "v"); err != nil || dash["v"] == nil {
				return cost, malformed("a dash has no length")
			}
			kept = append(kept, dash)
		}
		// A long line of very short dashes takes the browser seconds to draw.
		each, period, longest := 0.0, 0.0, 0.0
		for _, v := range kept {
			if dash := v.(map[string]any); dash["n"] != "o" {
				period += smallest(dash["v"])
				longest += largest(dash["v"])
				each += 0.5 // a dash and its gap
			}
		}
		if longest > 0 { // without any length the line is a whole one
			under.dashes += each / max(period, 1e-6)
		}
		one["d"] = kept
	}
	return cost, nil
}

// scalars copies the plain values named keys: a number, a boolean or null's
// absence.
func scalars(out, in map[string]any, keys []string) error {
	for _, k := range keys {
		switch v := in[k].(type) {
		case float64:
			if math.Abs(v) > maxLottieNumber {
				return malformed("%s is out of range", k)
			}
			out[k] = v
		case bool:
			out[k] = v
		}
	}
	return nil
}

// props copies the animated values named keys, each built again by value.
func (c *lottieCheck) props(out, in map[string]any, keys ...string) error {
	for _, k := range keys {
		v, ok := in[k]
		if !ok || v == nil {
			continue
		}
		kept, err := c.value(v, 0)
		if err != nil {
			return err
		}
		m, _ := kept.(map[string]any)
		if k != "ks" && m["k"] == nil && (m["x"] == nil || m["y"] == nil) || m == nil {
			return malformed("%s has no value", k)
		}
		out[k] = kept
	}
	return nil
}

// lottieValueKeys are what an animated value, its keyframes, their easing
// and a path or a transform in it hold.
var lottieValueKeys = map[string]bool{
	"a": true, "k": true, "s": true, "e": true, "t": true, "h": true, "i": true, "o": true, "to": true, "ti": true,
	"x": true, "y": true, "z": true, "v": true, "c": true, "p": true, "r": true, "rx": true, "ry": true, "rz": true,
	"or": true, "sk": true, "sa": true, "so": true, "eo": true, "l": true,
}

// slotted is v with the value of the slot it names over its own, as the
// library reads it.
func (c *lottieCheck) slotted(v map[string]any) (map[string]any, error) {
	id, _ := v["sid"].(string)
	slot, _ := c.slots[id].(map[string]any)
	p, _ := slot["p"].(map[string]any)
	if id == "" || p == nil {
		return v, nil
	}
	// All of it is copied, what is dropped afterwards too.
	if c.parts += len(v) + len(p); c.parts > maxLottieParts {
		return nil, fmt.Errorf("%w: the slots it fills", ErrTooLarge)
	}
	out := maps.Clone(v)
	maps.Copy(out, p)
	return out, nil
}

// value builds an animated value again: numbers, booleans, lists and
// the keys above. A string anywhere is refused, as an expression is one.
func (c *lottieCheck) value(v any, depth int) (any, error) {
	if depth > 12 {
		return nil, malformed("a value nested too deep")
	}
	if c.parts++; c.parts > maxLottieParts {
		return nil, fmt.Errorf("%w: the slots it fills", ErrTooLarge)
	}
	switch v := v.(type) {
	case float64:
		if math.Abs(v) > maxLottieNumber {
			return nil, malformed("a number is out of range")
		}
		return v, nil
	case bool:
		return v, nil
	case []any:
		// Only keyframes, which are objects, may be many; path does the points.
		if len(v) > c.widest {
			for _, e := range v {
				if _, ok := e.(map[string]any); !ok {
					return nil, malformed("a value of over %d numbers", c.widest)
				}
			}
		}
		if c.parts+len(v) > maxLottieParts {
			return nil, fmt.Errorf("%w: the slots it fills", ErrTooLarge)
		}
		out := make([]any, len(v))
		for i, e := range v {
			var err error
			if out[i], err = c.value(e, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		// A slot in a slot is not filled: each could hold the next many times.
		if _, ok := v["sid"].(string); ok && !c.filling {
			c.filling = true
			defer func() { c.filling = false }()
			var err error
			if v, err = c.slotted(v); err != nil {
				return nil, err
			}
		}
		_, points := v["v"]
		if points && (v["k"] != nil || v["s"] != nil || v["e"] != nil) {
			return nil, malformed("a path that is a value too")
		}
		out := map[string]any{}
		for k, e := range v {
			if s, ok := e.(string); ok && k == "x" && s != "" {
				return nil, fmt.Errorf("%w: an expression, which is a script; bake it into keyframes when you export", ErrTypeRefused)
			}
			if !lottieValueKeys[k] {
				continue
			}
			if _, ok := e.(string); ok || e == nil {
				continue
			}
			read := c.value
			if points && (k == "v" || k == "i" || k == "o") {
				read = c.points
			}
			kept, err := read(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = kept
		}
		return out, nil
	}
	return nil, malformed("a value that is no number, list or object")
}

// points builds a list of a path's points or handles again, each two numbers.
func (c *lottieCheck) points(v any, _ int) (any, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, malformed("a path's points are not a list")
	}
	if c.parts += 3 * len(list); c.parts > maxLottieParts {
		return nil, fmt.Errorf("%w: a path's points", ErrTooLarge)
	}
	out := make([]any, len(list))
	for i, e := range list {
		p, _ := e.([]any)
		if len(p) < 2 {
			return nil, malformed("a path's point is not two numbers")
		}
		x, y := num(p[0]), num(p[1])
		if !(math.Abs(x) <= maxLottieNumber && math.Abs(y) <= maxLottieNumber) {
			return nil, malformed("a path's point is not two numbers")
		}
		out[i] = []any{x, y}
	}
	return out, nil
}

// stretch is how much longer transform tr makes a path at most.
func stretch(tr map[string]any) float64 {
	by := 1.0
	if tr["s"] != nil {
		by = max(by, largest(tr["s"])/100)
	}
	if skew := largest(tr["sk"]); skew >= 89 {
		return math.Inf(1)
	} else if skew > 0 {
		by *= 1 + math.Tan(skew*math.Pi/180)
	}
	return by
}

// overshoot is how far an easing of keyframe f takes a value past those it
// runs between, as a part of the largest: 0 when it stays between them.
func overshoot(f map[string]any) float64 {
	past := 0.0
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case float64:
			if v < 0 || v > 1 {
				past = max(past, 2*math.Abs(v))
			}
		}
	}
	for _, k := range []string{"i", "o"} {
		if b, ok := f[k].(map[string]any); ok {
			walk(b["y"])
		}
	}
	return past
}

// largest is the largest number an animated value takes: its own, or its
// keyframes'. Infinity when it cannot be told.
func largest(v any) float64 {
	m, ok := v.(map[string]any)
	if v == nil {
		return 0
	}
	if !ok {
		return math.Inf(1)
	}
	switch k := m["k"].(type) {
	case float64:
		return math.Abs(k)
	case []any:
		most, reach, bend := 0.0, 0.0, 0.0
		for _, e := range k {
			frame, isFrame := e.(map[string]any)
			if !isFrame {
				most = max(most, spread(e))
				continue
			}
			for _, key := range []string{"s", "e"} {
				if p, ok := frame[key]; ok {
					most = max(most, spread(p))
				}
			}
			reach = max(reach, overshoot(frame))
			// The handles of the curve it moves along.
			bend = max(bend, spread(frame["to"])+spread(frame["ti"]))
		}
		return (most + bend) * (1 + reach)
	}
	return math.Inf(1)
}

// spread is the largest number in a number or a list of them.
func spread(v any) float64 {
	switch v := v.(type) {
	case nil:
		return 0
	case float64:
		return math.Abs(v)
	case []any:
		most := 0.0
		for _, e := range v {
			most = max(most, spread(e))
		}
		return most
	}
	return math.Inf(1)
}

// smallest is the smallest number an animated value takes, 0 when it may
// pass through it.
func smallest(v any) float64 {
	m, _ := v.(map[string]any)
	if k, ok := m["k"].(float64); ok {
		return max(k, 0)
	}
	frames, _ := m["k"].([]any)
	least, most := math.Inf(1), 0.0
	for _, e := range frames {
		values := []any{e}
		if frame, ok := e.(map[string]any); ok {
			values = []any{frame["s"], frame["e"]}
		}
		for _, v := range values {
			if l, ok := v.([]any); ok && len(l) > 0 {
				v = l[0]
			}
			if f, ok := v.(float64); ok {
				least, most = min(least, f), max(most, f)
			}
		}
	}
	if least = least - (largest(v) - most); !(least > 0) || math.IsInf(least, 1) {
		return 0
	}
	return least
}

// widestPath is the most vertices a path in v has at one time, and its
// greatest length: its handles are longer than the curve they bend.
func widestPath(v any) (most, length float64) {
	switch v := v.(type) {
	case []any:
		past := 0.0
		for _, e := range v {
			n, l := widestPath(e)
			most, length = max(most, n), max(length, l)
			if frame, ok := e.(map[string]any); ok {
				past = max(past, overshoot(frame))
			}
		}
		length *= 1 + past
	case map[string]any:
		if at, ok := v["v"].([]any); ok {
			most = float64(len(at))
			for i, p := range at {
				if i > 0 {
					length += apart(p, at[i-1])
				} else {
					length += apart(p, at[len(at)-1])
				}
			}
			for _, k := range []string{"i", "o"} {
				handles, _ := v[k].([]any)
				for _, p := range handles {
					length += 2 * apart(p, nil)
				}
			}
			return most, length
		}
		for _, k := range []string{"k", "s", "e"} {
			n, l := widestPath(v[k])
			most, length = max(most, n), max(length, l)
		}
	}
	return most, length
}

// apart is how far point a is from b, along x and then y.
func apart(a, b any) float64 {
	p, _ := a.([]any)
	q, _ := b.([]any)
	sum := 0.0
	for i := range min(len(p), 2) {
		x, _ := p[i].(float64)
		y := 0.0
		if i < len(q) {
			y, _ = q[i].(float64)
		}
		sum += math.Abs(x - y)
	}
	return sum
}
