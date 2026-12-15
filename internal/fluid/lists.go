package fluid

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"unicode/utf8"
)

// Data, lists and feedback of RFC HM Amendment 5, §A5.5 and §A5.6: a list
// whose items carry actions, a table the person sorts and selects rows of,
// a rating and a stepper. An event of a list or a table names a row by its
// key, and the key must be one of the rows the core holds for the node at
// the moment of the event: the stored tree's, or, for a bound list or
// table, the data model's (D31; HeldRows).

// The bounds of §A5.5 and §A5.6.
const (
	MaxListItems   = 500
	MaxItemActions = 4
	MinRatingMax   = 3
	MaxRatingMax   = 10
	// DefaultRatingMax is a rating's max when it sets none.
	DefaultRatingMax = 5
	MinSteps         = 2
	MaxSteps         = 12
)

// Node types of §A5.5 and §A5.6.
const (
	TypeList    = "list"
	TypeRating  = "rating"
	TypeStepper = "stepper"
	TypeTable   = "table"
)

// itemKeyPattern is a list item's key (§A5.5).
var itemKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

var tableSelections = []string{"single", "multi"}

// listItem is one item of a list as the core reads it.
type listItem struct {
	Key     string       `json:"key"`
	Title   string       `json:"title"`
	Actions []itemAction `json:"actions"`
}

type itemAction struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

// itemFields are the keys a stored item may carry.
var itemFields = map[string]bool{"key": true, "title": true, "subtitle": true, "badge": true, "actions": true}

// parseItem reads one item. strict refuses a key it does not know, as the
// agent's tree is held to; a bound item, written by a third party, may
// carry more fields, which nothing reads.
func parseItem(raw json.RawMessage, strict bool) (listItem, string) {
	var f map[string]json.RawMessage
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return listItem{}, "must be an object {key, title, subtitle?, badge?, actions?}"
	}
	if strict {
		for _, k := range sortedKeys(f) {
			if !itemFields[k] {
				return listItem{}, "takes key, title, subtitle, badge and actions, not " + k
			}
		}
	}
	var it listItem
	if json.Unmarshal(f["key"], &it.Key) != nil || !itemKeyPattern.MatchString(it.Key) {
		return listItem{}, "needs a key: letters, digits, _ . : -, at most 64"
	}
	if json.Unmarshal(f["title"], &it.Title) != nil || it.Title == "" || utf8.RuneCountInString(it.Title) > MaxDisplayText {
		return listItem{}, "needs a title, text of 1 to 200 characters"
	}
	for _, k := range []string{"subtitle", "badge"} {
		if v, ok := f[k]; ok && !isNull(v) {
			var s string
			if json.Unmarshal(v, &s) != nil || utf8.RuneCountInString(s) > MaxDisplayText {
				return listItem{}, "has a " + k + " that is not text of at most 200 characters"
			}
		}
	}
	if v, ok := f["actions"]; ok && !isNull(v) {
		var acts []map[string]json.RawMessage
		if json.Unmarshal(v, &acts) != nil || len(acts) > MaxItemActions {
			return listItem{}, "has actions that are not an array of at most 4 {name, label, variant?}"
		}
		for _, a := range acts {
			act, why := parseAction(a)
			if why != "" {
				return listItem{}, why
			}
			for _, prev := range it.Actions {
				if prev.Name == act.Name {
					return listItem{}, "names the action " + act.Name + " twice"
				}
			}
			it.Actions = append(it.Actions, act)
		}
	}
	return it, ""
}

func parseAction(a map[string]json.RawMessage) (itemAction, string) {
	if a == nil {
		return itemAction{}, "has an action that is not an object {name, label, variant?}"
	}
	for _, k := range sortedKeys(a) {
		if k != "name" && k != "label" && k != "variant" {
			return itemAction{}, "has an action taking " + k + "; an action takes name, label and variant"
		}
	}
	var act itemAction
	if json.Unmarshal(a["name"], &act.Name) != nil || !namePattern.MatchString(act.Name) {
		return itemAction{}, "has an action whose name is not a-z, 0-9 and _, starting with a letter, at most 32"
	}
	if json.Unmarshal(a["label"], &act.Label) != nil || act.Label == "" || utf8.RuneCountInString(act.Label) > MaxLabel {
		return itemAction{}, "has an action whose label is not text of 1 to 200 characters"
	}
	if v, ok := a["variant"]; ok {
		var s string
		if json.Unmarshal(v, &s) != nil || !contains(nodeVariants, s) {
			return itemAction{}, "has an action whose variant is not primary, secondary, ghost or danger"
		}
	}
	return act, ""
}

// heldItems are the items of a list as the page draws them: each that
// reads as an item, the first of a key, at most MaxListItems. On the
// agent's own tree, which checkList held to the rules, it is every item.
func heldItems(n *Node) []listItem {
	var raws []json.RawMessage
	if json.Unmarshal(n.Props["items"], &raws) != nil {
		return nil
	}
	var out []listItem
	seen := map[string]bool{}
	for _, raw := range raws {
		if len(out) == MaxListItems {
			break
		}
		it, why := parseItem(raw, false)
		if why != "" || seen[it.Key] {
			continue
		}
		seen[it.Key] = true
		out = append(out, it)
	}
	return out
}

func checkList(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	raw, ok := n.Props["items"]
	if !ok || isNull(raw) {
		return nil
	}
	var raws []json.RawMessage
	if json.Unmarshal(raw, &raws) != nil || len(raws) > MaxListItems {
		return invalidf("node %q: items must be an array of at most %d {key, title, subtitle?, badge?, actions?}", n.ID, MaxListItems)
	}
	seen := map[string]bool{}
	for i, r := range raws {
		it, why := parseItem(r, true)
		if why != "" {
			return invalidf("node %q: item %d %s", n.ID, i, why)
		}
		if seen[it.Key] {
			return invalidf("node %q: two items have the key %q", n.ID, it.Key)
		}
		seen[it.Key] = true
	}
	return nil
}

// listAction is the value of a list's action event.
type listAction struct {
	Key    string `json:"key"`
	Action string `json:"action"`
}

func readListAction(v json.RawMessage) (listAction, bool) {
	var a listAction
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.DisallowUnknownFields()
	if dec.Decode(&a) != nil || a.Key == "" || a.Action == "" {
		return listAction{}, false
	}
	return a, true
}

// itemAndAction finds the item and the action of a list's event value.
func itemAndAction(n *Node, v json.RawMessage) (listItem, itemAction, bool) {
	a, ok := readListAction(v)
	if !ok {
		return listItem{}, itemAction{}, false
	}
	for _, it := range heldItems(n) {
		if it.Key != a.Key {
			continue
		}
		for _, act := range it.Actions {
			if act.Name == a.Action {
				return it, act, true
			}
		}
		return listItem{}, itemAction{}, false
	}
	return listItem{}, itemAction{}, false
}

// valueList is a list's action: {key, action}, the key one of its items
// and the action declared on that item. A well-formed key no held item has
// is ErrNoRow (D38); a held item without that action stays ErrInvalid.
func valueList(n *Node, v json.RawMessage) error {
	a, ok := readListAction(v)
	if !ok {
		return invalidf("node %q: a list sends {key, action}", n.ID)
	}
	if !itemKeyPattern.MatchString(a.Key) {
		return invalidf("node %q: an item's key is letters, digits, _ . : -, at most 64", n.ID)
	}
	for _, it := range heldItems(n) {
		if it.Key != a.Key {
			continue
		}
		for _, act := range it.Actions {
			if act.Name == a.Action {
				return nil
			}
		}
		return invalidf("node %q: the list's item of that key has no action of that name", n.ID)
	}
	return fmt.Errorf("%w: node %q: the list holds no item of that key", ErrNoRow, n.ID)
}

// actionLabel is "<action>: <title>" for a list's event, "" when the value
// names no item's action.
func actionLabel(n *Node, v json.RawMessage) string {
	it, act, ok := itemAndAction(n, v)
	if !ok {
		return ""
	}
	return oneLine(oneLine(act.Label) + ": " + oneLine(it.Title))
}

// tableSelection is a table's selectable, "" when it selects nothing.
func tableSelection(n *Node) string {
	var s string
	_ = json.Unmarshal(n.Props["selectable"], &s)
	return s
}

// checkTableSelect holds a table's sortable and selectable to their forms:
// a selectable table names the field holding each row's key (row_key), and
// only a selectable one declares select.
func checkTableSelect(n *Node) error {
	if err := checkBool(n, "sortable"); err != nil {
		return err
	}
	if err := checkEnum(n, "selectable", tableSelections); err != nil {
		return err
	}
	if _, ok := n.Props["selectable"]; ok && propString(n, "row_key") == "" {
		return invalidf("node %q: a selectable table needs row_key, the field holding each row's key", n.ID)
	}
	if _, ok := n.On["select"]; ok && tableSelection(n) == "" {
		return invalidf("node %q: only a selectable table sends select; set selectable single or multi", n.ID)
	}
	return nil
}

// rowKeys are the keys of a table's rows as the core holds them, in their
// canonical form (rowKey): the value of each row's row_key field that is
// text or a finite number, among the first MaxTableRows rows. A row without
// one, or a row that is no object (bound data may hold one; the page skips
// it), cannot be selected.
func rowKeys(n *Node) map[string]bool {
	field := propString(n, "row_key")
	var rows []json.RawMessage
	if field == "" || json.Unmarshal(n.Props["rows"], &rows) != nil {
		return nil
	}
	out := map[string]bool{}
	for i, raw := range rows {
		if i == MaxTableRows {
			break
		}
		var r map[string]json.RawMessage
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		if k, ok := rowKey(r[field]); ok {
			out[k] = true
		}
	}
	return out
}

// rowKey is a row key's canonical form, so keys compare by a map lookup
// rather than pairwise (a multi-select names up to MaxTableRows of them):
// text tagged "s", and a finite number tagged "n" with its exact value as a
// reduced fraction, so 7 and 7.0 are one key and 7 and "7" are two. ok is
// false for anything else, and for a number not read exactly (exactNumber's
// bounds) or beyond float64, which the page cannot have drawn.
func rowKey(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	v, ok := decodeNumbers(raw)
	if !ok {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return "s" + x, true
	case json.Number:
		if f, err := x.Float64(); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", false
		}
		r, ok := exactNumber(x)
		if !ok {
			return "", false
		}
		return "n" + r.RatString(), true
	}
	return "", false
}

// isRowKey reports whether v is the key of one of the held rows keys.
func isRowKey(keys map[string]bool, v json.RawMessage) bool {
	k, ok := rowKey(v)
	return ok && keys[k]
}

// valueTable is a table's select: one row's key (single), or an array of
// distinct rows' keys (multi), each a key of a row the core holds. The form
// is checked first (ErrInvalid), then whether the rows are held: a
// well-formed key of no held row is ErrNoRow (D38). Both checks are linear
// in the keys: each is read once into its canonical form and looked up.
func valueTable(n *Node, v json.RawMessage) error {
	keys := rowKeys(n)
	if tableSelection(n) != "multi" {
		k, ok := rowKey(v)
		if !ok {
			return invalidf("node %q: the value is not a row's key, text or a finite number", n.ID)
		}
		if !keys[k] {
			return fmt.Errorf("%w: node %q: the value is not the key of one of the table's rows", ErrNoRow, n.ID)
		}
		return nil
	}
	var picked []json.RawMessage
	if json.Unmarshal(v, &picked) != nil || picked == nil {
		return invalidf("node %q: a multi-select table sends an array of its rows' keys", n.ID)
	}
	// A table holds at most MaxTableRows rows, so no selection names more.
	if len(picked) > MaxTableRows {
		return invalidf("node %q: the value names more rows than a table holds (%d)", n.ID, MaxTableRows)
	}
	canon := make([]string, len(picked))
	seen := make(map[string]bool, len(picked))
	for i, p := range picked {
		k, ok := rowKey(p)
		if !ok {
			return invalidf("node %q: value %d is not a row's key, text or a finite number", n.ID, i)
		}
		if seen[k] {
			return invalidf("node %q: value %d is selected twice", n.ID, i)
		}
		seen[k] = true
		canon[i] = k
	}
	for i, k := range canon {
		if !keys[k] {
			return fmt.Errorf("%w: node %q: value %d is not the key of one of the table's rows", ErrNoRow, n.ID, i)
		}
	}
	return nil
}

// ratingMax is a rating's max: DefaultRatingMax when unset.
func ratingMax(n *Node) int {
	m := DefaultRatingMax
	if raw, ok := n.Props["max"]; ok {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

func ratingHalf(n *Node) bool {
	var b bool
	_ = json.Unmarshal(n.Props["allow_half"], &b)
	return b
}

// ratingValue reports whether v is a rating's value: a number in 0..max in
// steps of 1, or of 0.5 when the rating allows halves.
func ratingValue(n *Node, v json.RawMessage) bool {
	var f float64
	if json.Unmarshal(v, &f) != nil || f < 0 || f > float64(ratingMax(n)) {
		return false
	}
	if ratingHalf(n) {
		f *= 2
	}
	return f == math.Trunc(f)
}

func checkRating(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	if raw, ok := n.Props["max"]; ok {
		var m float64
		if json.Unmarshal(raw, &m) != nil || m < MinRatingMax || m > MaxRatingMax || m != math.Trunc(m) {
			return invalidf("node %q: a rating's max is a whole number from %d to %d", n.ID, MinRatingMax, MaxRatingMax)
		}
	}
	if err := checkBool(n, "allow_half"); err != nil {
		return err
	}
	if raw, ok := n.Props["value"]; ok && !ratingValue(n, raw) {
		return invalidf("node %q: a rating's value is a number from 0 to its max, in steps of %s", n.ID, ratingStep(n))
	}
	return nil
}

func ratingStep(n *Node) string {
	if ratingHalf(n) {
		return "0.5"
	}
	return "1"
}

// valueRating is a rating's change.
func valueRating(n *Node, v json.RawMessage) error {
	if !ratingValue(n, v) {
		return invalidf("node %q: a rating sends a number from 0 to %d, in steps of %s", n.ID, ratingMax(n), ratingStep(n))
	}
	return nil
}

func checkStepper(n *Node) error {
	if err := textProp(n, "label"); err != nil {
		return err
	}
	var steps []string
	if json.Unmarshal(n.Props["steps"], &steps) != nil || len(steps) < MinSteps || len(steps) > MaxSteps {
		return invalidf("node %q: a stepper needs steps, %d to %d labels", n.ID, MinSteps, MaxSteps)
	}
	for i, s := range steps {
		if s == "" || utf8.RuneCountInString(s) > MaxLabel {
			return invalidf("node %q: step %d's label is text of 1 to %d characters", n.ID, i, MaxLabel)
		}
	}
	if raw, ok := n.Props["current"]; ok {
		var f float64
		if json.Unmarshal(raw, &f) != nil || f < 0 || f >= float64(len(steps)) || f != math.Trunc(f) {
			return invalidf("node %q: a stepper's current is the index of one of its %d steps", n.ID, len(steps))
		}
	}
	return nil
}

// heldProps are the props whose rows an event of a type is checked
// against: a list's items and a table's rows.
var heldProps = map[string]string{TypeList: "items", TypeTable: "rows"}

// HeldRows is t with node id's rows as the core holds them at the moment
// of an event (D31): a list's items or a table's rows read from the data
// model d where the node binds them and d holds an array there, as the page
// draws them; else the stored tree's. Only the nodes on the path to id are
// copied, so t is left as it was.
func HeldRows(t Tree, d Data, id string) Tree {
	if t.Root == nil {
		return t
	}
	n := FindNode(t, id)
	if n == nil {
		return t
	}
	prop, ok := heldProps[n.Type]
	if !ok {
		return t
	}
	ptr, ok := n.From[prop]
	if !ok {
		return t
	}
	arr, ok := lookupData(d.Values, ptr).([]any)
	if !ok {
		return t
	}
	raw, err := json.Marshal(arr)
	if err != nil {
		return t
	}
	out := t
	out.Root = withProp(t.Root, id, prop, raw)
	return out
}

// lookupData reads the value at pointer ptr in values, nil when it names
// nothing.
func lookupData(values map[string]any, ptr string) any {
	tokens, err := ParsePointer(ptr)
	if err != nil {
		return nil
	}
	var cur any = values
	for _, tok := range tokens {
		next, found, err := child(cur, tok)
		if err != nil || !found {
			return nil
		}
		cur = next
	}
	return cur
}

// withProp is n's subtree with node id's prop set to raw, copying only the
// nodes on the way to it.
func withProp(n *Node, id, prop string, raw json.RawMessage) *Node {
	if n.ID == id {
		c := *n
		c.Props = make(map[string]json.RawMessage, len(n.Props))
		for k, v := range n.Props {
			c.Props[k] = v
		}
		c.Props[prop] = raw
		return &c
	}
	for i, k := range n.Children {
		if got := withProp(k, id, prop, raw); got != k {
			c := *n
			c.Children = append([]*Node{}, n.Children...)
			c.Children[i] = got
			return &c
		}
	}
	return n
}

// SnapshotRowPart is where a snapshot's select on a table, or its tap on a
// list's action or a rating's value, lands (RFC IE §4.9 over §A5.5 and
// §A5.6): the part of node id the shell marks with that name and whose key
// is match, the JSON the shell writes for it. t must hold the node's rows
// as the core does (HeldRows). An error says why the value names no part.
func SnapshotRowPart(t Tree, id string, value json.RawMessage) (part, match string, err error) {
	n := FindNode(t, id)
	if n == nil {
		return "", "", invalidf("no node %q in the tree", id)
	}
	switch n.Type {
	case TypeTable:
		if tableSelection(n) == "" {
			return "", "", invalidf("table %q is not selectable", id)
		}
		if !isRowKey(rowKeys(n), value) {
			return "", "", invalidf("table %q has no row of key %s", id, value)
		}
		return "row", compactValue(value), nil
	case TypeList:
		it, act, ok := itemAndAction(n, value)
		if !ok {
			return "", "", invalidf("list %q has no item's action {key, action} of %s", id, value)
		}
		b, _ := json.Marshal([]string{it.Key, act.Name})
		return "action", string(b), nil
	case TypeRating:
		if !ratingValue(n, value) || isZero(value) {
			return "", "", invalidf("rating %q takes a value from %s to %d, in steps of %s", id, ratingStep(n), ratingMax(n), ratingStep(n))
		}
		return "star", compactValue(value), nil
	}
	return "", "", invalidf("%q is a %s: this step takes a selectable table, a list or a rating", id, n.Type)
}

func isZero(v json.RawMessage) bool {
	var f float64
	return json.Unmarshal(v, &f) == nil && f == 0
}

// compactValue is v as one compact line of JSON; the driver reads it back
// and writes it as the page does.
func compactValue(v json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, v) != nil {
		return string(v)
	}
	return b.String()
}
