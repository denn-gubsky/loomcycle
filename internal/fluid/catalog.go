package fluid

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The value rules' bounds.
const (
	DefaultMaxLength = 2000
	MaxMaxLength     = 10000
	MaxOptions       = 100
)

// typeSpec is what the catalog knows of a node type: whether it holds
// children, which gestures it may declare, what its props must say, and how
// to check the value an event of it carries.
type typeSpec struct {
	container bool
	gestures  map[string]bool
	check     func(n *Node) error
	// value checks an event's value against the node. nil: the type sends
	// no events.
	value func(n *Node, v json.RawMessage) error
	// gestureValue checks it by the gesture instead, for a type whose
	// gestures carry different values. Such a type binds no input.
	gestureValue func(n *Node, gesture string, v json.RawMessage) error
	// custom is an x-<name> component's type: the agent's own code, which
	// names its gestures itself and cannot bind or carry a reaction. Every
	// prop of it may be set from the data model ("from").
	custom bool
	// bindable are the props "from" may set from the data model (RFC HR
	// §2). None: the type binds nothing.
	bindable map[string]bool
}

// Custom components (RFC HM §6, Amendment 3): a node of type x-<name> is
// drawn by the file components/<name>.js of the workspace, in a frame of its
// own. The core knows nothing of what it shows or emits, so its events are
// checked by the declared name and the value's size only (§5).
const (
	CustomTypePrefix = "x-"
	// MaxComponentValueBytes bounds the value of one event a component
	// emits.
	MaxComponentValueBytes = 8 << 10
)

var componentNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// ComponentName is the component a node type names: "dial" for x-dial, and
// whether the type is a well-formed custom one.
func ComponentName(nodeType string) (string, bool) {
	name, ok := strings.CutPrefix(nodeType, CustomTypePrefix)
	return name, ok && componentNamePattern.MatchString(name)
}

// ValidComponentName reports whether name may name a component's file.
func ValidComponentName(name string) bool { return componentNamePattern.MatchString(name) }

var customSpec = typeSpec{custom: true, value: valueComponent}

// specOf is the catalog's entry for a node type, or the custom spec for a
// well-formed x-<name>.
func specOf(nodeType string) (typeSpec, bool) {
	if spec, ok := catalog[nodeType]; ok {
		return spec, true
	}
	if _, ok := ComponentName(nodeType); ok {
		return customSpec, true
	}
	return typeSpec{}, false
}

// NodeComponent is the custom component node id of t is drawn by, and
// whether it is one; ErrNoNode when t has no such node. The intake reads it
// to keep each kind of event on its own path: a component's events never
// pass as the person's, and the person's never as a component's.
func NodeComponent(t Tree, id string) (string, bool, error) {
	if t.Root == nil {
		return "", false, invalidf("the surface shows no tree")
	}
	n, _ := find(t.Root, id)
	if n == nil {
		return "", false, fmt.Errorf("%w: %q", ErrNoNode, id)
	}
	name, ok := ComponentName(n.Type)
	return name, ok, nil
}

// UsesComponent reports whether t draws a node with component name: only
// then does the surface serve that component's file.
func UsesComponent(t Tree, name string) bool {
	if t.Root == nil {
		return false
	}
	used := false
	walk(t.Root, nil, func(n, _ *Node) bool {
		if got, ok := ComponentName(n.Type); ok && got == name {
			used = true
			return false
		}
		return true
	})
	return used
}

// ComponentNames are the custom components t draws, each once, in the order
// the tree first names them: the files a persistent surface's park copies
// (RFC IH D24).
func ComponentNames(t Tree) []string {
	var out []string
	if t.Root == nil {
		return nil
	}
	seen := map[string]bool{}
	walk(t.Root, nil, func(n, _ *Node) bool {
		if name, ok := ComponentName(n.Type); ok && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		return true
	})
	return out
}

// valueComponent takes any JSON value up to the bound: what a component
// emits is its own.
func valueComponent(n *Node, v json.RawMessage) error {
	if len(v) > MaxComponentValueBytes {
		return invalidf("node %q: a component's value is %d bytes, over %d", n.ID, len(v), MaxComponentValueBytes)
	}
	return nil
}

func gestures(gs ...string) map[string]bool {
	m := make(map[string]bool, len(gs))
	for _, g := range gs {
		m[g] = true
	}
	return m
}

// catalog is version 1 (RFC HM §2.1). Custom x- components are specOf's.
var catalog = map[string]typeSpec{
	// Layout.
	"stack":  {container: true},
	"row":    {container: true},
	"grid":   {container: true},
	"card":   {container: true},
	"screen": {container: true},
	// RFC IR §4.3 (gallery.go).
	TypeGallery: {container: true, check: checkGallery},
	// Content.
	"text":     {bindable: props("text")},
	"heading":  {bindable: props("text")},
	"image":    {},
	"markdown": {},
	// RFC IR §4.5 (clip.go). Playing is the page's own; a gesture is an
	// event only where the node declares it.
	TypeVideo: {gestures: gestures("play", "pause", "ended", "seek"), check: checkClip, gestureValue: valueClip},
	TypeAudio: {gestures: gestures("play", "pause", "ended", "seek"), check: checkClip, gestureValue: valueClip},
	TypeSound: {check: checkSoundNode},
	// RFC IR §4.9 (lottie.go).
	TypeLottie: {gestures: gestures("complete"), check: checkLottieNode, value: valueNone},
	"progress": {bindable: props("value")},
	"badge":    {bindable: props("text")},
	// Live data (RFC HR §5): display only, no gestures.
	"stat":  {check: checkStat, bindable: props("value", "delta", "spark")},
	"gauge": {check: checkGauge, bindable: props("value")},
	"clock": {check: checkClock, bindable: props("at")},
	// A chart's series name their points by pointer themselves (§5).
	"chart": {check: checkChart},
	// A table sorts on the page (no event) and, selectable, sends select
	// (RFC HM Amendment 5, §A5.5; lists.go).
	TypeTable: {gestures: gestures("select"), check: checkTable, value: valueTable, bindable: props("rows")},
	// A map's trail names its points by pointer itself, as a series does
	// (RFC HR §6).
	"map": {check: checkMap, bindable: props("markers", "center")},
	// Feedback.
	"thinking": {},
	"toast":    {},
	// Input.
	"choice":     {gestures: gestures("press"), check: checkChoice, value: valueChoice},
	"choices":    {gestures: gestures("change"), check: checkChoices, value: valueChoices},
	"button":     {gestures: gestures("press"), value: valueNone},
	"text_input": {gestures: gestures("change", "submit"), check: checkTextInput, value: valueText},
	"slider":     {gestures: gestures("change"), check: checkSlider, value: valueSlider},
	"toggle":     {gestures: gestures("change"), check: checkToggle, value: valueToggle},
	// RFC HM Amendment 5, §A5.3 (inputs.go).
	"number_input": {gestures: gestures("change", "submit"), check: checkNumberInput, value: valueNumber},
	"date_input":   {gestures: gestures("change"), check: checkDateInput, value: valueDate},
	// RFC HM Amendment 5, §A5.4 (layout.go). Switching a tab and folding
	// a section are the page's own; a tab switch is an event only where
	// on.change is declared. A dialog's dismiss carries no value.
	TypeTabs:    {container: true, gestures: gestures("change"), check: checkTabs, value: valueTabs},
	TypeSection: {container: true, check: checkSection},
	TypeDialog:  {container: true, gestures: gestures("dismiss"), check: checkDialog, value: valueNone},
	"divider":   {check: checkSteps("spacing")},
	"spacer":    {check: checkSteps("size")},
	// RFC HM Amendment 5, §A5.5 and §A5.6 (lists.go). A list's items and
	// a table's rows bind; an event names a row by its key, checked against
	// the rows the core holds for the node (D31). A stepper only shows.
	TypeList:    {gestures: gestures("action"), check: checkList, value: valueList, bindable: props("items")},
	TypeRating:  {gestures: gestures("change"), check: checkRating, value: valueRating},
	TypeStepper: {check: checkStepper, bindable: props("current")},
	// The person's theme switch (RFC HM Amendment 4, §A4.5): its one event
	// is the core's, so it declares no gesture.
	ThemeSwitchType: {check: checkThemeSwitch, value: valueThemeSwitch},
}

// The form's value check reads the catalog for its inputs' rules, so it
// joins the catalog after the catalog is built.
func init() {
	catalog["form"] = typeSpec{container: true, gestures: gestures("submit"), value: valueForm}
}

func checkChoice(n *Node) error {
	if _, ok := n.Props["value"]; !ok {
		return invalidf("node %q: a choice needs a value", n.ID)
	}
	return nil
}

func valueChoice(n *Node, v json.RawMessage) error {
	if !sameJSON(v, n.Props["value"]) {
		return invalidf("node %q: the value is not the choice's value", n.ID)
	}
	return nil
}

type option struct {
	Value json.RawMessage `json:"value"`
}

func options(n *Node) ([]option, bool) {
	var opts []option
	if err := json.Unmarshal(n.Props["options"], &opts); err != nil {
		return nil, false
	}
	return opts, true
}

func multiple(n *Node) bool {
	var m bool
	_ = json.Unmarshal(n.Props["multiple"], &m)
	return m
}

func checkChoices(n *Node) error {
	opts, ok := options(n)
	if !ok || len(opts) == 0 || len(opts) > MaxOptions {
		return invalidf("node %q: choices needs options, 1 to %d of {value, label}", n.ID, MaxOptions)
	}
	for i, o := range opts {
		if len(o.Value) == 0 {
			return invalidf("node %q: option %d has no value", n.ID, i)
		}
	}
	if raw, ok := n.Props["multiple"]; ok {
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return invalidf("node %q: multiple must be a boolean", n.ID)
		}
	}
	return checkChoicesDisplay(n, len(opts))
}

func isOption(opts []option, v json.RawMessage) bool {
	for _, o := range opts {
		if sameJSON(o.Value, v) {
			return true
		}
	}
	return false
}

func valueChoices(n *Node, v json.RawMessage) error {
	opts, _ := options(n)
	if !multiple(n) {
		if !isOption(opts, v) {
			return invalidf("node %q: the value is not one of its options", n.ID)
		}
		return nil
	}
	var picked []json.RawMessage
	if err := json.Unmarshal(v, &picked); err != nil {
		return invalidf("node %q: a multiple choices sends an array of option values", n.ID)
	}
	for i, p := range picked {
		if !isOption(opts, p) {
			return invalidf("node %q: value %d is not one of its options", n.ID, i)
		}
		for _, q := range picked[:i] {
			if sameJSON(p, q) {
				return invalidf("node %q: value %d is picked twice", n.ID, i)
			}
		}
	}
	return nil
}

func valueNone(n *Node, v json.RawMessage) error {
	if !isNull(v) {
		return invalidf("node %q: a %s sends no value", n.ID, n.Type)
	}
	return nil
}

func maxLength(n *Node) int {
	var m int
	if raw, ok := n.Props["max_length"]; ok && json.Unmarshal(raw, &m) == nil && m > 0 {
		return m
	}
	return DefaultMaxLength
}

func checkTextInput(n *Node) error {
	if raw, ok := n.Props["max_length"]; ok {
		var m int
		if json.Unmarshal(raw, &m) != nil || m < 1 || m > MaxMaxLength {
			return invalidf("node %q: max_length must be 1 to %d", n.ID, MaxMaxLength)
		}
	}
	return checkMultiline(n)
}

func valueText(n *Node, v json.RawMessage) error {
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return invalidf("node %q: a text_input sends a string", n.ID)
	}
	if utf8.RuneCountInString(s) > maxLength(n) {
		return invalidf("node %q: the text is over its max_length %d", n.ID, maxLength(n))
	}
	return nil
}

// sliderRange is min..max, 0..100 when unset.
func sliderRange(n *Node) (lo, hi float64, ok bool) {
	lo, hi = 0, 100
	if raw, has := n.Props["min"]; has && json.Unmarshal(raw, &lo) != nil {
		return 0, 0, false
	}
	if raw, has := n.Props["max"]; has && json.Unmarshal(raw, &hi) != nil {
		return 0, 0, false
	}
	return lo, hi, lo < hi && !math.IsInf(lo, 0) && !math.IsInf(hi, 0)
}

func checkSlider(n *Node) error {
	if _, _, ok := sliderRange(n); !ok {
		return invalidf("node %q: a slider needs numbers min < max", n.ID)
	}
	return nil
}

func valueSlider(n *Node, v json.RawMessage) error {
	var f float64
	if err := json.Unmarshal(v, &f); err != nil {
		return invalidf("node %q: a slider sends a number", n.ID)
	}
	lo, hi, _ := sliderRange(n)
	if f < lo || f > hi {
		return invalidf("node %q: the value is outside %v..%v", n.ID, lo, hi)
	}
	return nil
}

func valueToggle(n *Node, v json.RawMessage) error {
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return invalidf("node %q: a toggle sends a boolean", n.ID)
	}
	return nil
}

// valueForm checks a submit's object: each key a bind key of an input in
// the form, each value by that input's rule. A key left out is allowed.
func valueForm(n *Node, v json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(v, &fields); err != nil || fields == nil {
		return invalidf("node %q: a form sends an object of its inputs' bind keys", n.ID)
	}
	inputs := map[string]*Node{}
	walk(n, nil, func(c, _ *Node) bool {
		if c != n && c.Bind != "" {
			inputs[c.Bind] = c
		}
		return true
	})
	for _, k := range sortedKeys(fields) {
		in, ok := inputs[k]
		if !ok {
			return invalidf("node %q: %q is not the bind key of an input in the form", n.ID, k)
		}
		if err := catalog[in.Type].value(in, fields[k]); err != nil {
			return err
		}
	}
	return nil
}
