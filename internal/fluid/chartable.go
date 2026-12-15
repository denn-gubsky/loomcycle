package fluid

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The chart and table of RFC HR §5's first wave. Both show values, usually
// from the data model. A chart sends no events and a table only a selectable
// one's select (lists.go): a hover over a chart and the sort of a table stay on
// the page. The shell draws them (D12); the core checks only that their props
// say what the shell can read.
//
// A chart's series name their points by JSON Pointer in the series itself
// (§5), not by "from": a series is a pointer into the data model, such as
// the array a feed's append builds. A series may instead carry its points
// as an array, for a chart that does not change. A table's rows bind with
// "from" like any other prop.

// Bounds of the chart's and the table's props.
const (
	MaxChartSeries = 8
	MaxTableCols   = 24
	MaxTableRows   = MaxAppend
	// DefaultTableRows is how many rows a table shows when max_rows is
	// unset.
	DefaultTableRows = 50
)

var chartKinds = []string{"line", "area", "bar", "sparkline"}

// keyPattern bounds a key a chart or a table reads from a point or a row.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)

// seriesTones are the tones a series may take; without one it takes the
// next of the shell's series colours.
var seriesTones = bandTones

func checkChart(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	if err := enumProp(n, "kind", chartKinds...); err != nil {
		return err
	}
	if err := checkAxis(n, "x", map[string]bool{"key": true, "type": true, "label": true}); err != nil {
		return err
	}
	if err := checkAxis(n, "y", map[string]bool{"key": true, "unit": true, "label": true, "min": true, "max": true, "decimals": true}); err != nil {
		return err
	}
	if raw, ok := n.Props["window"]; ok && !isNull(raw) {
		var w int
		if json.Unmarshal(raw, &w) != nil || w < 2 || w > MaxAppend {
			return invalidf("node %q: window must be a whole number of points from 2 to %d", n.ID, MaxAppend)
		}
	}
	raw, ok := n.Props["series"]
	if !ok || isNull(raw) {
		return invalidf("node %q: a chart needs series: [{label, points, tone?}], points a JSON Pointer into the data model", n.ID)
	}
	var series []map[string]json.RawMessage
	if json.Unmarshal(raw, &series) != nil || len(series) == 0 || len(series) > MaxChartSeries {
		return invalidf("node %q: series must be an array of 1 to %d {label, points, tone?}", n.ID, MaxChartSeries)
	}
	for i, s := range series {
		if s == nil {
			return invalidf("node %q: series %d must be an object {label, points, tone?}", n.ID, i)
		}
		for _, k := range sortedKeys(s) {
			if k != "label" && k != "points" && k != "tone" {
				return invalidf("node %q: series %d takes label, points and tone, not %q", n.ID, i, k)
			}
		}
		if v, ok := s["label"]; ok && !isNull(v) {
			var l string
			if json.Unmarshal(v, &l) != nil || utf8.RuneCountInString(l) > MaxDisplayText {
				return invalidf("node %q: series %d's label must be text of at most %d characters", n.ID, i, MaxDisplayText)
			}
		}
		if v, ok := s["tone"]; ok && !isNull(v) {
			var tone string
			if json.Unmarshal(v, &tone) != nil || !oneOf(tone, seriesTones...) {
				return invalidf("node %q: series %d's tone must be one of %v", n.ID, i, seriesTones)
			}
		}
		if err := checkPoints(n, i, s["points"]); err != nil {
			return err
		}
	}
	return nil
}

// checkPoints reads a series' points: a JSON Pointer under the root of the
// data model, or an array of at most MaxAppend points.
func checkPoints(n *Node, i int, raw json.RawMessage) error {
	if isNull(raw) {
		return invalidf("node %q: series %d needs points: a JSON Pointer into the data model, such as /series/kyiv", n.ID, i)
	}
	var ptr string
	if json.Unmarshal(raw, &ptr) == nil {
		tokens, err := ParsePointer(ptr)
		if err != nil {
			return invalidf("node %q: series %d's points: %s", n.ID, i, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
		}
		if len(tokens) == 0 {
			return invalidf("node %q: series %d's points must point under the root, e.g. /series/kyiv", n.ID, i)
		}
		return nil
	}
	var pts []json.RawMessage
	if json.Unmarshal(raw, &pts) != nil || len(pts) > MaxAppend {
		return invalidf("node %q: series %d's points must be a JSON Pointer, or an array of at most %d points", n.ID, i, MaxAppend)
	}
	return nil
}

// checkAxis reads a chart's x or y: an object of the keys allowed.
func checkAxis(n *Node, name string, allowed map[string]bool) error {
	raw, ok := n.Props[name]
	if !ok || isNull(raw) {
		return nil
	}
	var a map[string]json.RawMessage
	if json.Unmarshal(raw, &a) != nil || a == nil {
		return invalidf("node %q: %s must be an object of %s", n.ID, name, strings.Join(sortedKeys(allowed), ", "))
	}
	for _, k := range sortedKeys(a) {
		v := a[k]
		if !allowed[k] {
			return invalidf("node %q: %s takes %s, not %q", n.ID, name, strings.Join(sortedKeys(allowed), ", "), k)
		}
		if isNull(v) {
			continue
		}
		switch k {
		case "key":
			var key string
			if json.Unmarshal(v, &key) != nil || !keyPattern.MatchString(key) {
				return invalidf("node %q: %s.key must name a point's field (letters, digits, _ . -, at most 64)", n.ID, name)
			}
		case "type":
			var t string
			if json.Unmarshal(v, &t) != nil || !oneOf(t, "time", "category", "number") {
				return invalidf("node %q: %s.type must be time, category or number", n.ID, name)
			}
		case "label":
			var l string
			if json.Unmarshal(v, &l) != nil || utf8.RuneCountInString(l) > MaxDisplayText {
				return invalidf("node %q: %s.label must be text of at most %d characters", n.ID, name, MaxDisplayText)
			}
		case "unit":
			var u string
			if json.Unmarshal(v, &u) != nil || utf8.RuneCountInString(u) > MaxUnitLength {
				return invalidf("node %q: %s.unit must be text of at most %d characters", n.ID, name, MaxUnitLength)
			}
		case "min", "max":
			var f float64
			if json.Unmarshal(v, &f) != nil {
				return invalidf("node %q: %s.%s must be a number", n.ID, name, k)
			}
		case "decimals":
			var d int
			if json.Unmarshal(v, &d) != nil || d < 0 || d > MaxDecimals {
				return invalidf("node %q: %s.decimals must be 0 to %d", n.ID, name, MaxDecimals)
			}
		}
	}
	if name == "y" {
		var lo, hi float64
		if json.Unmarshal(a["min"], &lo) == nil && json.Unmarshal(a["max"], &hi) == nil && !isNull(a["min"]) && !isNull(a["max"]) && lo >= hi {
			return invalidf("node %q: y.min must be below y.max", n.ID)
		}
	}
	return nil
}

func checkTable(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	raw, ok := n.Props["columns"]
	if !ok || isNull(raw) {
		return invalidf("node %q: a table needs columns: [{key, label?, align?, format?}]", n.ID)
	}
	var cols []map[string]json.RawMessage
	if json.Unmarshal(raw, &cols) != nil || len(cols) == 0 || len(cols) > MaxTableCols {
		return invalidf("node %q: columns must be an array of 1 to %d {key, label?, align?, format?}", n.ID, MaxTableCols)
	}
	keys := map[string]bool{}
	for i, c := range cols {
		if c == nil {
			return invalidf("node %q: column %d must be an object {key, label?, align?, format?}", n.ID, i)
		}
		for _, k := range sortedKeys(c) {
			if k != "key" && k != "label" && k != "align" && k != "format" {
				return invalidf("node %q: column %d takes key, label, align and format, not %q", n.ID, i, k)
			}
		}
		var key string
		if json.Unmarshal(c["key"], &key) != nil || !keyPattern.MatchString(key) {
			return invalidf("node %q: column %d needs a key naming a row's field (letters, digits, _ . -, at most 64)", n.ID, i)
		}
		if keys[key] {
			return invalidf("node %q: two columns show %q", n.ID, key)
		}
		keys[key] = true
		if v, ok := c["label"]; ok && !isNull(v) {
			var l string
			if json.Unmarshal(v, &l) != nil || utf8.RuneCountInString(l) > MaxDisplayText {
				return invalidf("node %q: column %q's label must be text of at most %d characters", n.ID, key, MaxDisplayText)
			}
		}
		if v, ok := c["align"]; ok && !isNull(v) {
			var a string
			if json.Unmarshal(v, &a) != nil || !oneOf(a, "start", "center", "end") {
				return invalidf("node %q: column %q's align must be start, center or end", n.ID, key)
			}
		}
		if v, ok := c["format"]; ok && !isNull(v) {
			if err := checkColumnFormat(n, key, v); err != nil {
				return err
			}
		}
	}
	if raw, ok := n.Props["rows"]; ok && !isNull(raw) {
		var rows []json.RawMessage
		if json.Unmarshal(raw, &rows) != nil || len(rows) > MaxTableRows {
			return invalidf("node %q: rows must be an array of at most %d objects", n.ID, MaxTableRows)
		}
	}
	if raw, ok := n.Props["row_key"]; ok && !isNull(raw) {
		var k string
		if json.Unmarshal(raw, &k) != nil || !keyPattern.MatchString(k) {
			return invalidf("node %q: row_key must name a row's field (letters, digits, _ . -, at most 64)", n.ID)
		}
	}
	if raw, ok := n.Props["sort"]; ok && !isNull(raw) {
		var s map[string]json.RawMessage
		if json.Unmarshal(raw, &s) != nil || s == nil {
			return invalidf("node %q: sort must be {key, dir?}", n.ID)
		}
		for _, k := range sortedKeys(s) {
			if k != "key" && k != "dir" {
				return invalidf("node %q: sort takes key and dir, not %q", n.ID, k)
			}
		}
		var key string
		if json.Unmarshal(s["key"], &key) != nil || !keys[key] {
			return invalidf("node %q: sort.key must be one of the columns' keys", n.ID)
		}
		if v, ok := s["dir"]; ok && !isNull(v) {
			var d string
			if json.Unmarshal(v, &d) != nil || !oneOf(d, "asc", "desc") {
				return invalidf("node %q: sort.dir must be asc or desc", n.ID)
			}
		}
	}
	if raw, ok := n.Props["max_rows"]; ok && !isNull(raw) {
		var m int
		if json.Unmarshal(raw, &m) != nil || m < 1 || m > MaxTableRows {
			return invalidf("node %q: max_rows must be a whole number from 1 to %d", n.ID, MaxTableRows)
		}
	}
	return checkTableSelect(n)
}

// checkColumnFormat reads a column's format: a number's {decimals, unit,
// style} as stat's, where style may also be time or date, for a cell
// holding an RFC 3339 instant.
func checkColumnFormat(n *Node, key string, raw json.RawMessage) error {
	var f map[string]json.RawMessage
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return invalidf("node %q: column %q's format must be an object of decimals, unit and style", n.ID, key)
	}
	for _, k := range sortedKeys(f) {
		v := f[k]
		switch k {
		case "decimals":
			var d int
			if json.Unmarshal(v, &d) != nil || d < 0 || d > MaxDecimals {
				return invalidf("node %q: column %q's format.decimals must be 0 to %d", n.ID, key, MaxDecimals)
			}
		case "unit":
			var u string
			if json.Unmarshal(v, &u) != nil || utf8.RuneCountInString(u) > MaxUnitLength {
				return invalidf("node %q: column %q's format.unit must be text of at most %d characters", n.ID, key, MaxUnitLength)
			}
		case "style":
			var s string
			if json.Unmarshal(v, &s) != nil || !oneOf(s, "percent", "compact", "time", "date") {
				return invalidf("node %q: column %q's format.style must be percent, compact, time or date", n.ID, key)
			}
		default:
			return invalidf("node %q: column %q's format takes decimals, unit and style, not %q", n.ID, key, k)
		}
	}
	return nil
}
