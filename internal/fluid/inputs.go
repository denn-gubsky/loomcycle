package fluid

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"
)

// Form inputs of RFC HM Amendment 5, §A5.3: display modes of choices and
// toggle, a multi-line text_input, number_input and date_input. Each value
// rule is the core's, checked before any gate; the page holds itself to the
// same rules so it never binds or sends a value the core would refuse.

// The bounds of §A5.3.
const (
	// MaxSegments bounds a segmented choices: past it, a row of segments
	// no longer fits a phone, and a dropdown is the control.
	MaxSegments = 8
	MinRows     = 2
	MaxRows     = 20
	// numberTolerance is how far from the step grid a number may sit, as
	// a fraction of the step: what a browser's decimal-to-binary rounding
	// leaves (0.1 * 3 is 0.30000000000000004).
	numberTolerance = 1e-9
	// MaxTimeZone bounds the IANA zone a date_input's event carries.
	MaxTimeZone = 64
)

var (
	choicesDisplays = []string{"list", "dropdown", "segmented"}
	toggleDisplays  = []string{"switch", "checkbox"}
	dateModes       = []string{"date", "time", "datetime"}
)

// display is a node's display mode, def when it sets none. It assumes the
// type's check has passed.
func display(n *Node, def string) string {
	var s string
	if json.Unmarshal(n.Props["display"], &s) != nil || s == "" {
		return def
	}
	return s
}

// checkEnum refuses prop when set to anything but one of allowed.
func checkEnum(n *Node, prop string, allowed []string) error {
	raw, ok := n.Props[prop]
	if !ok {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || !contains(allowed, s) {
		return invalidf("node %q: a %s's %s must be one of %s", n.ID, n.Type, prop, strings.Join(allowed, ", "))
	}
	return nil
}

// checkBool refuses prop when set to anything but a boolean.
func checkBool(n *Node, prop string) error {
	if raw, ok := n.Props[prop]; ok {
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return invalidf("node %q: a %s's %s must be a boolean", n.ID, n.Type, prop)
		}
	}
	return nil
}

// optNumber reads a numeric prop: ok false when it is set to anything but
// a finite number.
func optNumber(n *Node, prop string) (v float64, set, ok bool) {
	raw, has := n.Props[prop]
	if !has {
		return 0, false, true
	}
	if json.Unmarshal(raw, &v) != nil || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, true, false
	}
	return v, true, true
}

// ChoicesDropdown reports whether n is a choices drawn as a dropdown.
func ChoicesDropdown(n *Node) bool {
	return n != nil && n.Type == "choices" && display(n, "list") == "dropdown"
}

func checkToggle(n *Node) error {
	return checkEnum(n, "display", toggleDisplays)
}

// checkChoicesDisplay holds a choices' display to its modes: a segmented
// one picks one of at most MaxSegments options.
func checkChoicesDisplay(n *Node, count int) error {
	if err := checkEnum(n, "display", choicesDisplays); err != nil {
		return err
	}
	if display(n, "list") == "segmented" {
		if multiple(n) {
			return invalidf("node %q: a segmented choices picks one option; drop multiple, or use display list or dropdown", n.ID)
		}
		if count > MaxSegments {
			return invalidf("node %q: a segmented choices has at most %d options, not %d; use display dropdown", n.ID, MaxSegments, count)
		}
	}
	return nil
}

// checkMultiline holds a text_input's multiline and rows to their forms;
// rows counts only on a multi-line one.
func checkMultiline(n *Node) error {
	if err := checkBool(n, "multiline"); err != nil {
		return err
	}
	if raw, ok := n.Props["rows"]; ok {
		var r int
		if json.Unmarshal(raw, &r) != nil || r < MinRows || r > MaxRows {
			return invalidf("node %q: rows must be %d to %d", n.ID, MinRows, MaxRows)
		}
	}
	return nil
}

// numberSpec is a number_input's bounds and grid.
type numberSpec struct {
	min, max, step         float64
	hasMin, hasMax, stepOK bool
	required               bool
}

func numberSpecOf(n *Node) (numberSpec, error) {
	var s numberSpec
	var ok bool
	if s.min, s.hasMin, ok = optNumber(n, "min"); !ok {
		return s, invalidf("node %q: a number_input's min must be a number", n.ID)
	}
	if s.max, s.hasMax, ok = optNumber(n, "max"); !ok {
		return s, invalidf("node %q: a number_input's max must be a number", n.ID)
	}
	if s.hasMin && s.hasMax && s.min >= s.max {
		return s, invalidf("node %q: a number_input needs min < max", n.ID)
	}
	if s.step, s.stepOK, ok = optNumber(n, "step"); !ok || (s.stepOK && s.step <= 0) {
		return s, invalidf("node %q: a number_input's step must be a number above 0", n.ID)
	}
	if err := checkBool(n, "required"); err != nil {
		return s, err
	}
	var req bool
	_ = json.Unmarshal(n.Props["required"], &req)
	s.required = req
	return s, nil
}

func checkNumberInput(n *Node) error {
	_, err := numberSpecOf(n)
	return err
}

// valueNumber is a number_input's value rule: a finite number within min
// and max, on the step grid counted from min (from 0 with no min), or null
// when the person cleared the field and it is not required.
func valueNumber(n *Node, v json.RawMessage) error {
	s, err := numberSpecOf(n)
	if err != nil {
		return err
	}
	if isNull(v) {
		if s.required {
			return invalidf("node %q: a required number_input sends a number", n.ID)
		}
		return nil
	}
	var f float64
	if err := json.Unmarshal(v, &f); err != nil {
		return invalidf("node %q: a number_input sends a number or null", n.ID)
	}
	if (s.hasMin && f < s.min) || (s.hasMax && f > s.max) {
		return invalidf("node %q: the number is outside %s", n.ID, numberRange(s))
	}
	if s.stepOK {
		k := (f - s.min) / s.step
		if math.Abs(k-math.Round(k)) > numberTolerance {
			return invalidf("node %q: the number is not on the step %v from %v", n.ID, s.step, s.min)
		}
	}
	return nil
}

func numberRange(s numberSpec) string {
	lo, hi := "-∞", "∞"
	if s.hasMin {
		lo = jsonNumber(s.min)
	}
	if s.hasMax {
		hi = jsonNumber(s.max)
	}
	return lo + ".." + hi
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

// A date_input's value (D29) is the person's wall-clock time with no zone,
// in the mode's one form, so it compares as text. The time layouts read
// what the form's pattern already fixed: a real day of a real month, an
// hour 00-23.
var dateForms = map[string]struct {
	pattern *regexp.Regexp
	layout  string
	example string
}{
	"date":     {regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`), "2006-01-02", "YYYY-MM-DD"},
	"time":     {regexp.MustCompile(`^\d{2}:\d{2}$`), "15:04", "HH:MM"},
	"datetime": {regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$`), "2006-01-02T15:04", "YYYY-MM-DDTHH:MM"},
}

func dateMode(n *Node) string {
	var s string
	if json.Unmarshal(n.Props["mode"], &s) != nil || s == "" {
		return "date"
	}
	return s
}

// validDate reports whether s is a value of the mode's form.
func validDate(mode, s string) bool {
	f, ok := dateForms[mode]
	if !ok || !f.pattern.MatchString(s) {
		return false
	}
	_, err := time.Parse(f.layout, s)
	return err == nil
}

// dateBound reads a date_input's min or max: "" when unset.
func dateBound(n *Node, prop string) (string, error) {
	raw, ok := n.Props[prop]
	if !ok {
		return "", nil
	}
	mode := dateMode(n)
	var s string
	if json.Unmarshal(raw, &s) != nil || !validDate(mode, s) {
		return "", invalidf("node %q: a %s date_input's %s must be %s", n.ID, mode, prop, dateForms[mode].example)
	}
	return s, nil
}

func checkDateInput(n *Node) error {
	if err := checkEnum(n, "mode", dateModes); err != nil {
		return err
	}
	lo, err := dateBound(n, "min")
	if err != nil {
		return err
	}
	hi, err := dateBound(n, "max")
	if err != nil {
		return err
	}
	if lo != "" && hi != "" && lo > hi {
		return invalidf("node %q: a date_input needs min <= max", n.ID)
	}
	return nil
}

// valueDate is a date_input's value rule: a string of its mode's form,
// within min and max.
func valueDate(n *Node, v json.RawMessage) error {
	mode := dateMode(n)
	var s string
	if json.Unmarshal(v, &s) != nil || !validDate(mode, s) {
		return invalidf("node %q: a %s date_input sends %s", n.ID, mode, dateForms[mode].example)
	}
	lo, _ := dateBound(n, "min")
	hi, _ := dateBound(n, "max")
	if (lo != "" && s < lo) || (hi != "" && s > hi) {
		return invalidf("node %q: the %s is outside its min and max", n.ID, mode)
	}
	return nil
}

// ValidDateValue reports whether s is a value node id of t, a date_input,
// may send. A snapshot's type step on a date_input is checked by it before
// the browser starts.
func ValidDateValue(t Tree, id, s string) bool {
	n := FindNode(t, id)
	if n == nil || n.Type != "date_input" {
		return false
	}
	raw, _ := json.Marshal(s)
	return valueDate(n, raw) == nil
}

// The page's IANA zone, as Intl reports it ("Europe/Kyiv",
// "America/Argentina/Buenos_Aires", "Etc/GMT+3", "UTC"). It is display
// context, so it is held to the shape of a zone name and nothing more: the
// core never loads it.
var timeZonePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,2}$`)

// ValidTimeZone reports whether s may travel as an event's tz.
func ValidTimeZone(s string) bool {
	return len(s) <= MaxTimeZone && timeZonePattern.MatchString(s)
}

// takesTimeZone reports whether an event of n may carry the page's zone:
// a date_input's, or a form's that holds one.
func takesTimeZone(n *Node) bool {
	found := false
	walk(n, nil, func(c, _ *Node) bool {
		if c.Type == "date_input" && (c == n || c.Bind != "") {
			found = true
			return false
		}
		return true
	})
	return found
}
