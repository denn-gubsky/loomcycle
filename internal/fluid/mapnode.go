package fluid

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// The map of RFC HR §6 (P7): markers placed by latitude and longitude over
// tiles the core serves from the page's own origin (./_fluid/tiles/), so
// the page keeps img-src 'self'. Like the chart and the table it sends no
// events: the person pans and zooms on the page only.
//
// markers and center bind with "from"; trail names its points by JSON
// Pointer itself, as a chart's series do, since it is usually the array a
// feed's append builds ({t, v} with v a {lat, lon}).

// Bounds of the map's props.
const (
	// MaxMapMarkers bounds a map's markers.
	MaxMapMarkers = 500
	// MaxMapZoom is the deepest zoom a tree may ask for; the page holds it
	// to the operator's map_tiles.max_zoom.
	MaxMapZoom = 22
	// MaxMercatorLat is the latitude Web Mercator tiles end at.
	MaxMercatorLat = 85.0511
)

func checkMap(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	if raw, ok := n.Props["center"]; ok && !isNull(raw) {
		if err := checkLatLon(raw); err != nil {
			return invalidf("node %q: center %s", n.ID, err)
		}
	}
	if raw, ok := n.Props["zoom"]; ok && !isNull(raw) {
		var z int
		if json.Unmarshal(raw, &z) != nil || z < 0 || z > MaxMapZoom {
			return invalidf("node %q: zoom must be a whole number from 0 to %d", n.ID, MaxMapZoom)
		}
	}
	if raw, ok := n.Props["markers"]; ok && !isNull(raw) {
		var ms []map[string]json.RawMessage
		if json.Unmarshal(raw, &ms) != nil || len(ms) > MaxMapMarkers {
			return invalidf("node %q: markers must be an array of at most %d {id, lat, lon, label?, tone?}", n.ID, MaxMapMarkers)
		}
		ids := map[string]bool{}
		for i, m := range ms {
			if err := checkMarker(m); err != nil {
				return invalidf("node %q: marker %d %s", n.ID, i, err)
			}
			var id string
			_ = json.Unmarshal(m["id"], &id)
			if ids[id] {
				return invalidf("node %q: two markers have the id %q", n.ID, id)
			}
			ids[id] = true
		}
	}
	if raw, ok := n.Props["trail"]; ok && !isNull(raw) {
		var ptr string
		if json.Unmarshal(raw, &ptr) == nil {
			tokens, err := ParsePointer(ptr)
			if err != nil {
				return invalidf("node %q: trail: %s", n.ID, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
			}
			if len(tokens) == 0 {
				return invalidf("node %q: trail must point under the root, e.g. /bus/track", n.ID)
			}
		} else {
			var pts []json.RawMessage
			if json.Unmarshal(raw, &pts) != nil || len(pts) > MaxAppend {
				return invalidf("node %q: trail must be a JSON Pointer, or an array of at most %d {lat, lon}", n.ID, MaxAppend)
			}
		}
	}
	return nil
}

// checkMarker reads one marker of a tree's own markers. A bound marker is
// the page's to read: one it cannot place it leaves out.
func checkMarker(m map[string]json.RawMessage) error {
	if m == nil {
		return errors.New("must be an object {id, lat, lon, label?, tone?}")
	}
	for _, k := range sortedKeys(m) {
		switch k {
		case "id", "lat", "lon", "label", "tone":
		default:
			return fmt.Errorf("takes id, lat, lon, label and tone, not %q", k)
		}
	}
	var id string
	if json.Unmarshal(m["id"], &id) != nil || !keyPattern.MatchString(id) {
		return errors.New("needs an id (letters, digits, _ . -, at most 64), which keeps it in place as it moves")
	}
	b, _ := json.Marshal(map[string]json.RawMessage{"lat": m["lat"], "lon": m["lon"]})
	if err := checkLatLon(b); err != nil {
		return err
	}
	if v, ok := m["label"]; ok && !isNull(v) {
		var l string
		if json.Unmarshal(v, &l) != nil || utf8.RuneCountInString(l) > MaxDisplayText {
			return fmt.Errorf("label must be text of at most %d characters", MaxDisplayText)
		}
	}
	if v, ok := m["tone"]; ok && !isNull(v) {
		var tone string
		if json.Unmarshal(v, &tone) != nil || !oneOf(tone, bandTones...) {
			return fmt.Errorf("tone must be one of %s", strings.Join(bandTones, ", "))
		}
	}
	return nil
}

// checkLatLon reads {lat, lon}: a latitude Web Mercator can draw and a
// longitude from -180 to 180.
func checkLatLon(raw json.RawMessage) error {
	var p struct {
		Lat *float64 `json:"lat"`
		Lon *float64 `json:"lon"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Lat == nil || p.Lon == nil {
		return errors.New("must be {lat, lon}, two numbers")
	}
	if math.Abs(*p.Lat) > MaxMercatorLat || math.Abs(*p.Lon) > 180 {
		return errors.New("lat must be from -85.0511 to 85.0511 and lon from -180 to 180")
	}
	return nil
}
