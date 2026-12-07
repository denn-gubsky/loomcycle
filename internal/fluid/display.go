package fluid

import (
	"encoding/json"
	"regexp"
	"time"
	"unicode/utf8"
)

// The display types of RFC HR §5's first wave: stat, gauge and clock. They
// show values, usually bound from the data model, and send no events. The
// shell draws them; the core checks only that their props say what the
// shell can read, so a wrong prop is refused here rather than drawn as
// nothing.

// Bounds of the display types' props.
const (
	// MaxDisplayText bounds a label, a unit or a placeholder.
	MaxDisplayText = MaxLabel
	MaxUnitLength  = 16
	MaxDecimals    = 10
	MaxBands       = 16
)

// Tones a gauge's band may take: the ones the shell's stylesheet draws.
var bandTones = []string{"good", "warn", "bad", "muted", "accent"}

var tzPattern = regexp.MustCompile(`^[A-Za-z0-9_+\-/]{1,64}$`)

func checkStat(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	for _, k := range []string{"value", "delta"} {
		if err := numberOrText(n, k); err != nil {
			return err
		}
	}
	if err := enumProp(n, "good", "up", "down"); err != nil {
		return err
	}
	if raw, ok := n.Props["spark"]; ok && !isNull(raw) {
		var spark []float64
		if json.Unmarshal(raw, &spark) != nil || len(spark) > MaxAppend {
			return invalidf("node %q: spark must be an array of at most %d numbers", n.ID, MaxAppend)
		}
	}
	return checkFormat(n)
}

func checkGauge(n *Node) error {
	if err := numberOrText(n, "value"); err != nil {
		return err
	}
	lo, hi, ok := sliderRange(n)
	if !ok {
		return invalidf("node %q: a gauge needs numbers min < max", n.ID)
	}
	if err := enumProp(n, "kind", "radial", "linear"); err != nil {
		return err
	}
	if raw, ok := n.Props["bands"]; ok && !isNull(raw) {
		if err := checkBands(n, raw, lo, hi); err != nil {
			return err
		}
	}
	return checkFormat(n)
}

// checkBands reads a gauge's bands: each band runs from the one before it
// (min for the first) up to its own "to", so the "to"s climb.
func checkBands(n *Node, raw json.RawMessage, lo, hi float64) error {
	var bands []map[string]json.RawMessage
	if json.Unmarshal(raw, &bands) != nil || len(bands) > MaxBands {
		return invalidf("node %q: bands must be an array of at most %d {to, tone}", n.ID, MaxBands)
	}
	prev := lo
	for i, b := range bands {
		for k := range b {
			if k != "to" && k != "tone" {
				return invalidf("node %q: band %d takes only to and tone, not %q", n.ID, i, k)
			}
		}
		var to float64
		if json.Unmarshal(b["to"], &to) != nil {
			return invalidf("node %q: band %d needs a number to", n.ID, i)
		}
		if to <= prev || to > hi {
			return invalidf("node %q: band %d's to %v must be above the band before it and at most max %v", n.ID, i, to, hi)
		}
		prev = to
		if raw, ok := b["tone"]; ok {
			var tone string
			if json.Unmarshal(raw, &tone) != nil || !oneOf(tone, bandTones...) {
				return invalidf("node %q: band %d's tone must be one of %v", n.ID, i, bandTones)
			}
		}
	}
	return nil
}

func checkClock(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	if err := enumProp(n, "mode", "time", "countdown", "elapsed"); err != nil {
		return err
	}
	if raw, ok := n.Props["at"]; ok && !isNull(raw) {
		var at string
		if json.Unmarshal(raw, &at) != nil {
			return invalidf("node %q: at must be an RFC 3339 time", n.ID)
		}
		if _, err := time.Parse(time.RFC3339, at); err != nil {
			return invalidf("node %q: at %q is not an RFC 3339 time", n.ID, at)
		}
	} else if mode := propString(n, "mode"); (mode == "countdown" || mode == "elapsed") && n.From["at"] == "" {
		return invalidf("node %q: a %s clock needs at, or from.at", n.ID, mode)
	}
	if raw, ok := n.Props["tz"]; ok && !isNull(raw) {
		var tz string
		if json.Unmarshal(raw, &tz) != nil || !tzPattern.MatchString(tz) {
			return invalidf("node %q: tz must be a time zone name such as Europe/Kyiv", n.ID)
		}
	}
	return nil
}

// checkFormat reads the number format stat and gauge share:
// {decimals, unit, style}.
func checkFormat(n *Node) error {
	raw, ok := n.Props["format"]
	if !ok || isNull(raw) {
		return nil
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return invalidf("node %q: format must be an object of decimals, unit and style", n.ID)
	}
	for _, k := range sortedKeys(f) {
		v := f[k]
		switch k {
		case "decimals":
			var d int
			if json.Unmarshal(v, &d) != nil || d < 0 || d > MaxDecimals {
				return invalidf("node %q: format.decimals must be 0 to %d", n.ID, MaxDecimals)
			}
		case "unit":
			var u string
			if json.Unmarshal(v, &u) != nil || utf8.RuneCountInString(u) > MaxUnitLength {
				return invalidf("node %q: format.unit must be text of at most %d characters", n.ID, MaxUnitLength)
			}
		case "style":
			var s string
			if json.Unmarshal(v, &s) != nil || !oneOf(s, "percent", "compact") {
				return invalidf("node %q: format.style must be percent or compact", n.ID)
			}
		default:
			return invalidf("node %q: format takes decimals, unit and style, not %q", n.ID, k)
		}
	}
	return nil
}

// numberOrText takes a number, or text: the placeholder ("—") the node
// shows until its bound value arrives.
func numberOrText(n *Node, key string) error {
	raw, ok := n.Props[key]
	if !ok || isNull(raw) {
		return nil
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || utf8.RuneCountInString(s) > MaxDisplayText {
		return invalidf("node %q: %s must be a number or text of at most %d characters", n.ID, key, MaxDisplayText)
	}
	return nil
}

func textProp(n *Node, key string) error {
	raw, ok := n.Props[key]
	if !ok || isNull(raw) {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || utf8.RuneCountInString(s) > MaxDisplayText {
		return invalidf("node %q: %s must be text of at most %d characters", n.ID, key, MaxDisplayText)
	}
	return nil
}

func enumProp(n *Node, key string, allowed ...string) error {
	raw, ok := n.Props[key]
	if !ok || isNull(raw) {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || !oneOf(s, allowed...) {
		return invalidf("node %q: %s must be one of %v", n.ID, key, allowed)
	}
	return nil
}

func propString(n *Node, key string) string {
	var s string
	_ = json.Unmarshal(n.Props[key], &s)
	return s
}

func oneOf(s string, allowed ...string) bool {
	for _, a := range allowed {
		if s == a {
			return true
		}
	}
	return false
}
