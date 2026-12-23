//go:build !race

// Not under the race detector: it is one goroutine asking the core some ten
// thousands of questions, which takes about a minute there. The census job
// runs it plain on every pull request.

package fluid

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The TypeScript and Python clients type a surface's tree by hand
// (adapters/ts/src/surface-tree.ts, adapters/python/loomcycle/surface_tree.py).
// The catalog's rules are code, so there is nothing to compare those types
// with but what the code answers: this test asks it, and keeps the answers in
// testdata/catalog_shape.json, which each client's drift test reads.
//
//   - Kinds, containers, gestures, binds and from come from the catalog.
//   - A prop, or a key of an object inside one, is known when some value of it
//     is refused and another taken; the names tried are every string this
//     package's source holds. Each must be in catalog_examples.json.
//   - A prop the core does not check is known when the page (shell.js) reads
//     it. Those are found by text (pageReads), so a read from a variable of
//     another name may be missed.
//   - The words of an enum are the strings of the source the core takes.
//
// After a change to the catalog: add the new prop to the examples, run
//
//	go test ./internal/fluid -run TestCatalogShape_Drift -update-catalog-shape
//
// and make both clients' tests pass.

var updateShape = flag.Bool("update-catalog-shape", false, "rewrite testdata/catalog_shape.json")

const (
	shapeFile    = "testdata/catalog_shape.json"
	examplesFile = "testdata/catalog_examples.json"
	// noSuchKey is a key, and noSuchWord a string, no rule knows.
	noSuchKey  = "zz_unknown"
	noSuchWord = "zz none!"
)

// neverTaken are the props a type names only to refuse them.
var neverTaken = map[string][]string{TypeAudio: {"captions", "poster"}}

// noDuration are the sources that are no clip's: the core names a clip's
// length there only to refuse it. The clients have one type for every source.
var noDuration = regexp.MustCompile(`^(image|lottie)\.src$|\.poster$|\.captions\[\]\.src$`)

// drawnAsNothing are the props the page's shared code reads on a type for which
// they do nothing: the clients do not type them.
var drawnAsNothing = map[string][]string{
	TypeAudio: {"captions", "poster", "shape", "width"}, TypeLottie: {"shape"}, TypeVideo: {"shape", "width"},
}

// formatted are the strings held to a form rather than to a list of words, by
// path: the clients type them as any string.
var formatted = regexp.MustCompile(`^(` + strings.Join([]string{
	`date_input\.(min|max)`, `clock\.(at|tz)`, `.*\.(chunk_id|file|inbox|media|name|path|query|read_at|lang|cue)`,
	`.*\.(key|row_key|id)`, `.*\.(motion|sound|lottie)`, `.*\.(points|trail)`, `.*\.from\.[a-z]+`, `.*\.on\.[a-z]+\.event`,
	`theme_switch\.themes\[\]`,
}, "|") + `)$`)

type kindShape struct {
	Container bool     `json:"container,omitempty"`
	Bind      bool     `json:"bind,omitempty"`
	Gestures  []string `json:"gestures,omitempty"`
	From      []string `json:"from,omitempty"`
	Props     []string `json:"props"`
}

type probe struct {
	Why  string         `json:"why"`
	Node map[string]any `json:"node"`
}

// catalogShape is what the clients' types are held to. Props are those of
// the type beside the reserved keys and shared. Accept are nodes the core
// takes and Refuse ones it does not, for a reason a type can state.
type catalogShape struct {
	Note   string               `json:"note"`
	Shared []string             `json:"shared"`
	Types  map[string]kindShape `json:"types"`
	Accept []probe              `json:"accept"`
	Refuse []probe              `json:"refuse"`
}

// sharedProps are the props any catalog node takes. label is one, for a node
// that is a panel of a tabs, and title another, for the tree's root, which may
// be of any type and names the page.
var sharedProps = []string{PropClaimedAt, PropClaimedBy, "label", PropMotion, "title", PropVisibleTo, PropWhen}

// takes reports whether the core takes node in a tree that has the nodes the
// examples' effects name.
func takes(node map[string]any) bool { return refusal(node) == nil }

// refusal is why the core refuses node, nil when it takes it.
func refusal(node map[string]any) error {
	children := []any{node}
	if node[PropWhen] != nil || node["on"] != nil {
		children = append(children,
			map[string]any{"id": "box", "type": "stack"},
			map[string]any{"id": "ding", "type": "sound", "src": map[string]any{"file": "ding.mp3"}},
			map[string]any{"id": "cat", "type": "lottie", "src": map[string]any{"file": "cat.json"}})
	}
	raw, err := json.Marshal(map[string]any{"id": "root", "type": "stack", "children": children})
	if err != nil {
		return err
	}
	root, err := ParseNode(raw)
	if err != nil {
		return err
	}
	_, err = Apply(Tree{}, Command{Fluid: Version, Kind: KindRender, Tree: root}, Limits{})
	return err
}

func copyJSON[T any](v T) T {
	b, _ := json.Marshal(v)
	var out T
	_ = json.Unmarshal(b, &out)
	return out
}

// sourceStrings are the short string literals of the Go files in dirs, and
// the names their struct tags give JSON keys.
func sourceStrings(t *testing.T, dirs ...string) []string {
	t.Helper()
	tag := regexp.MustCompile(`json:"([a-z_]+)`)
	seen := map[string]bool{}
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if m := tag.FindStringSubmatch(lit.Value); m != nil {
						seen[m[1]] = true
					} else if s, err := strconv.Unquote(lit.Value); err == nil && len(s) <= 32 {
						seen[s] = true
					}
				}
				return true
			})
		}
	}
	return sortedKeys(seen)
}

// shapeProber asks the core about the examples.
type shapeProber struct {
	t        *testing.T
	words    []string // every short string of the source
	names    []string // those that could be a key
	examples map[string][]map[string]any
	values   map[string][]any // what the examples hold under each key
	// At each path of a type: the JSON kinds and the keys the examples show,
	// and the objects seen there without a key.
	kinds   map[string]map[string]bool
	keys    map[string]map[string]bool
	without map[string]map[string]bool
	done    map[string]bool
	out     *catalogShape
	seen    map[string]bool
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, int:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

// generic is one value of each JSON kind, none of which means anything.
var generic = []any{true, 1.0, noSuchWord, []any{}, map[string]any{}}

// garbage is what every checked key refuses some of.
var garbage = []any{map[string]any{noSuchKey: 1.0}, noSuchWord, -1e6, 0.123, true, []any{map[string]any{noSuchKey: 1.0}}, []any{}}

// smallest is node without the props the core's answer does not turn on, those
// in keep kept.
func smallest(node map[string]any, keep ...string) map[string]any {
	node = copyJSON(node)
	want := refusal(node)
	for _, k := range sortedKeys(node) {
		if k == "id" || k == "type" || slices.Contains(keep, k) {
			continue
		}
		v := node[k]
		delete(node, k)
		if got := refusal(node); (got == nil) != (want == nil) || want != nil && got.Error() != want.Error() {
			node[k] = v
		}
	}
	return node
}

func (p *shapeProber) record(accept bool, why string, node map[string]any, keep ...string) {
	node = smallest(node, keep...)
	b, _ := json.Marshal(node)
	if p.seen[string(b)] {
		return
	}
	p.seen[string(b)] = true
	pr := probe{Why: why, Node: node}
	if accept {
		p.out.Accept = append(p.out.Accept, pr)
	} else {
		p.out.Refuse = append(p.out.Refuse, pr)
	}
}

// each visits every value inside v with its path and a way to set it.
func each(path string, v any, set func(any), fn func(path string, v any, set func(any))) {
	fn(path, v, set)
	switch x := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(x) {
			if path == "" || !strings.Contains(path, ".") {
				// The node itself: its own keys but those the catalog tells.
				if k == "id" || k == "type" || k == "children" || k == "on" || k == "from" {
					continue
				}
			}
			each(path+"."+k, x[k], func(nv any) { x[k] = nv }, fn)
		}
	case []any:
		for i := range x {
			each(path+"[]", x[i], func(nv any) { x[i] = nv }, fn)
		}
	}
}

func add(m map[string]map[string]bool, path, k string) {
	if m[path] == nil {
		m[path] = map[string]bool{}
	}
	m[path][k] = true
}

// free are values the clients leave open: any JSON, or an object the core
// does not look inside.
var free = regexp.MustCompile(`(^choice\.value|^choices\.options\[\]\.value|^chart\.series\[\]\.points\[\]|^table\.rows\[\]|^map\.trail\[\])`)

// probeNode asks about every value of one example.
func (p *shapeProber) probeNode(node map[string]any) {
	typ := node["type"].(string)
	each(typ, any(node), func(any) {}, func(path string, v any, set func(any)) {
		if free.MatchString(path) {
			return
		}
		if path != typ {
			p.probeKinds(path, v, set, node)
		}
		if s, ok := v.(string); ok {
			p.probeWords(path, s, set, node)
		}
		if obj, ok := v.(map[string]any); ok {
			p.probeKeys(path, typ, obj, node)
		}
	})
}

// probeKinds finds the JSON kinds the core takes at path: the examples must
// show each, and one it refuses is for the clients to refuse.
func (p *shapeProber) probeKinds(path string, v any, set func(any), node map[string]any) {
	if p.done["kind "+path] {
		return
	}
	p.done["kind "+path] = true
	defer set(v)
	var taken, refused []any
	for _, g := range generic {
		if set(g); takes(node) {
			taken = append(taken, g)
		} else {
			refused = append(refused, g)
		}
	}
	if len(refused) == 0 {
		return // the core does not read it
	}
	for _, g := range taken {
		if !p.kinds[path][jsonKind(g)] {
			p.t.Errorf("%s takes a %s, which no example shows: add one to %s", path, jsonKind(g), examplesFile)
		}
	}
	for _, g := range refused {
		if !p.kinds[path][jsonKind(g)] {
			set(g)
			p.record(false, path+" is no "+jsonKind(g), node)
		}
	}
}

// topProp is the node's own prop a path is in.
func topProp(path string) string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '.' || r == '[' })[1]
}

// probeWords finds the words an enum takes.
func (p *shapeProber) probeWords(path, s string, set func(any), node map[string]any) {
	if p.done["word "+path] || formatted.MatchString(path) {
		return
	}
	defer set(s)
	if set(noSuchWord); takes(node) {
		return // any text
	}
	p.done["word "+path] = true
	p.record(false, path+" has no such word", node)
	for _, w := range p.words {
		if set(w); takes(node) {
			p.record(true, path+" "+w, node, topProp(path))
		}
	}
}

// probeKeys finds the keys the object at path takes: the examples must show
// each. One no example is without, and the core refuses to do without, is
// required.
func (p *shapeProber) probeKeys(path, typ string, obj, node map[string]any) {
	for _, k := range sortedKeys(obj) {
		if path == typ && (k == "id" || k == "type") || p.without[path][k] || p.done["need "+path+"."+k] {
			continue
		}
		v := obj[k]
		if delete(obj, k); !takes(node) {
			p.done["need "+path+"."+k] = true
			p.record(false, path+" needs "+k, node)
		}
		obj[k] = v
	}
	// The shared objects are the same on every type: one is enough.
	if p.done["keys "+path] || path != typ && typ != "stack" && regexp.MustCompile(`^[a-z_]+\.(motion|when)`).MatchString(path) {
		return
	}
	p.done["keys "+path] = true
	obj[noSuchKey] = 1.0
	strict := !takes(node)
	if strict {
		p.record(false, path+" has no such key", node)
	}
	delete(obj, noSuchKey)
	if path != typ {
		// Asked some hundred times below, of a node with nothing else in it.
		full := maps.Clone(node)
		defer maps.Copy(node, full)
		for _, k := range sortedKeys(full) {
			if k == "id" || k == "type" || k == topProp(path) {
				continue
			}
			if delete(node, k); !takes(node) {
				node[k] = full[k]
			}
		}
	}
	unknown := map[int]string{}
	if !strict && !p.checksMore(path, typ, obj, node) {
		return
	}
	for _, k := range p.names {
		if p.keys[path][k] || path == typ && (reservedKeys[k] || slices.Contains(sharedProps, k)) {
			continue
		}
		if strict {
			if p.strictKnows(obj, node, k, unknown) && !(k == durationKey && noDuration.MatchString(path)) {
				p.t.Errorf("%s takes %q, which no example shows: add it to %s", path, k, examplesFile)
			}
			continue
		}
		refuses, accepts := false, false
		for _, v := range slices.Concat(garbage, p.values[k]) {
			if obj[k] = v; takes(node) {
				accepts = true
			} else {
				refuses = true
			}
			if refuses && accepts {
				break
			}
		}
		delete(obj, k)
		switch {
		case refuses && accepts:
			p.t.Errorf("%s takes %q, which no example shows: add it to %s", path, k, examplesFile)
		case refuses && !slices.Contains(neverTaken[path], k):
			p.t.Errorf("%s refuses every %q tried: show a good one in %s, or name it in neverTaken", path, k, examplesFile)
		}
	}
}

// checksMore reports whether an object that keeps unknown keys checks one of
// p.names the examples do not show: all of them at once, which is quick, since
// the answer is nearly always no.
func (p *shapeProber) checksMore(path, typ string, obj, node map[string]any) bool {
	full := maps.Clone(obj)
	defer func() {
		clear(obj)
		maps.Copy(obj, full)
	}()
	for _, v := range garbage {
		for _, k := range p.names {
			if !p.keys[path][k] && !slices.Contains(neverTaken[path], k) && !(path == typ && (reservedKeys[k] || slices.Contains(sharedProps, k))) {
				obj[k] = v
			}
		}
		if !takes(node) {
			return true
		}
	}
	return false
}

// strictKnows reports whether an object that refuses unknown keys knows k: it
// takes some value of it, or refuses one with other words than it has for a
// key it does not know. (null is no evidence: it may stand for absent.) unknown
// keeps what it says to noSuchKey with each of the generic values.
func (p *shapeProber) strictKnows(obj, node map[string]any, k string, unknown map[int]string) bool {
	say := func(key string, v any) string {
		obj[key] = v
		err := refusal(node)
		delete(obj, key)
		if err == nil {
			return ""
		}
		return err.Error()
	}
	for i, v := range slices.Concat(generic, p.values[k]) {
		if v == nil {
			continue
		}
		other, ok := unknown[i]
		if !ok {
			if other = say(noSuchKey, v); i < len(generic) {
				unknown[i] = other
			}
		}
		got := say(k, v)
		if got == "" || got != strings.ReplaceAll(other, noSuchKey, k) {
			return true
		}
		if strings.Contains(got, strconv.Quote(k)) {
			return false // it names the key as one it does not know
		}
	}
	return false
}

// gesturesAndBinds asks about what the catalog tells: on, bind, from and
// children.
func (p *shapeProber) gesturesAndBinds(typ string, spec typeSpec, allGestures []string) kindShape {
	base := func(i int) map[string]any { return copyJSON(p.examples[typ][i]) }
	first := func(why string, edit func(n map[string]any)) bool {
		for i := range p.examples[typ] {
			n := base(i)
			if edit(n); takes(n) {
				p.record(true, why, n, "on", "bind", "from", "children")
				return true
			}
		}
		n := base(0)
		edit(n)
		p.record(false, why, n)
		return false
	}
	k := kindShape{Container: spec.container, Gestures: sortedKeys(spec.gestures), From: sortedKeys(spec.bindable)}
	on := map[string]any{}
	for _, g := range k.Gestures {
		on[g] = map[string]any{"event": g}
	}
	if len(on) > 0 && !first(typ+" with every gesture", func(n map[string]any) { n["on"] = on }) {
		p.t.Errorf("no example of %s takes its gestures %v", typ, k.Gestures)
	}
	for _, g := range allGestures {
		if !spec.gestures[g] {
			first(typ+" has no gesture "+g, func(n map[string]any) { n["on"] = map[string]any{g: map[string]any{"event": g}} })
			break
		}
	}
	// A lottie takes a bind too, but its one gesture carries no value to keep:
	// the docs do not list it, and the clients do not type it.
	k.Bind = typ != TypeLottie && first(typ+" and bind", func(n map[string]any) { n["bind"] = "key" })
	from := map[string]any{}
	for _, f := range k.From {
		from[f] = "/data/" + f
	}
	if len(from) > 0 && !first(typ+" with every from", func(n map[string]any) { delete(n, "src"); n["from"] = from }) {
		p.t.Errorf("no example of %s binds %v", typ, k.From)
	}
	first(typ+" binds no "+noSuchKey, func(n map[string]any) { delete(n, "src"); n["from"] = map[string]any{noSuchKey: "/x"} })
	for _, child := range []map[string]any{
		{"id": "kid", "type": "text", "text": "Hi"},
		{"id": "kid", "type": "text", "text": "Hi", "label": "Hi"},
		{"id": "kid", "type": "sound", "src": map[string]any{"file": "a.mp3"}, "label": "Hi"},
		{"id": "kid", "type": "image", "emoji": "🦉", "label": "Hi"},
		{"id": "kid", "type": "x-dial", "label": "Hi", "turns": 3.0},
	} {
		first(fmt.Sprintf("%s holding a %s", typ, child["type"]), func(n map[string]any) { n["children"] = []any{child}; delete(n, "selected") })
	}
	return k
}

// pageReads are the props shell.js reads of nodes, by its text.
type pageReads struct {
	// types are what the page reads of each type: in the type's entry in the
	// types table and in the functions that entry hands the node to.
	types map[string]map[string]bool
	// root is what it reads of the tree's root, of whatever type.
	root map[string]bool
	// all is what it reads of a node anywhere: every variable of a name that
	// holds one, and the lists of props it goes through.
	all map[string]bool
}

// nodeReads adds to into what text reads from the variables names: a member,
// a quoted key or a destructured one.
func nodeReads(text string, into map[string]bool, names ...string) {
	of := `\b(?:` + strings.Join(names, "|") + `)\b`
	for _, m := range regexp.MustCompile(of+`(?:\??\.([a-z_]+)\b|\["([a-z_]+)"\])`).FindAllStringSubmatch(text, -1) {
		into[m[1]+m[2]] = true
	}
	for _, m := range regexp.MustCompile(`\{([^{}]*)\} = `+of+`(?:;|,| \|\|)`).FindAllStringSubmatch(text, -1) {
		for _, f := range regexp.MustCompile(`(?:^|,)\s*([a-z_]+)\b`).FindAllStringSubmatch(m[1], -1) {
			into[f[1]] = true
		}
	}
}

func readPage(t *testing.T) pageReads {
	t.Helper()
	b, err := os.ReadFile("shell/shell.js")
	if err != nil {
		t.Fatal(err)
	}
	js := regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(string(b), "")
	out := pageReads{types: map[string]map[string]bool{}, root: map[string]bool{}, all: map[string]bool{}}
	nodeReads(js, out.root, "tree")
	delete(out.root, "tree") // snap.tree.tree, a snapshot's
	nodeReads(js, out.all, "node", "n", "tree")
	delete(out.all, "tree")
	delete(out.all, "node") // n.node, a finding's

	funcs := map[string]string{}
	// A node's children, by the name a loop or a callback gives each.
	child := regexp.MustCompile(`for \(const (\w+) of \(?(?:node|n)\.children\b|\b(?:node|n)\.children(?: \|\| \[\]\))?\.\w+\(\(?(\w+)\)? =>`)
	for _, m := range regexp.MustCompile(`(?m)^  function (\w+)\(.*\{(.*\}$|(?s:.*?)^  \}$)`).FindAllStringSubmatch(js, -1) {
		funcs[m[1]] = m[0]
		for _, c := range child.FindAllStringSubmatch(m[0], -1) {
			nodeReads(m[0], out.all, c[1]+c[2])
		}
	}

	// Reads by a computed name go through one of two lists.
	for _, m := range regexp.MustCompile(`\b(?:node|n|tree)\[([^"\]]+)\]?`).FindAllStringSubmatch(js, -1) {
		if !slices.Contains([]string{"k", "prop", "OWN_PROPS[node.type"}, m[1]) {
			t.Errorf("the page reads a node's prop by a computed name, %s: teach readPage which props those are", m[0])
		}
	}
	list := regexp.MustCompile(`const HOST_TEXT_PROPS = \[(.*)\];`).FindStringSubmatch(js)
	own := regexp.MustCompile(`const OWN_PROPS = \{(.*)\};`).FindStringSubmatch(js)
	table := regexp.MustCompile(`(?ms)^  const types = \{\n(.*?)^  \};$`).FindStringSubmatch(js)
	if list == nil || own == nil || table == nil {
		t.Fatal("shell.js has no types table, HOST_TEXT_PROPS or OWN_PROPS written as readPage knows them")
	}
	for _, m := range regexp.MustCompile(`"([a-z_]+)"`).FindAllStringSubmatch(list[1], -1) {
		out.all[m[1]] = true
	}

	entry := regexp.MustCompile(`(?m)^    ([a-z_]+): `)
	// A function the node is handed to, or the state that holds it.
	calls := regexp.MustCompile(`\b(\w+)\((?:[^()]*, *)?(?:node|n|st)\b|(?:create|update): (\w+)\b`)
	// They read what any node has, another node, or (the last two) a prop by
	// the node's type, which OWN_PROPS tells.
	general := map[string]bool{"build": true, "send": true, "handler": true, "create": true, "findNode": true, "bound": true, "pageOwn": true, "ownInitial": true}
	at := entry.FindAllStringSubmatchIndex(table[1], -1)
	for i, m := range at {
		end := len(table[1])
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		props, visited := map[string]bool{}, map[string]bool{}
		var visit func(text string)
		visit = func(text string) {
			nodeReads(text, props, "node", "n")
			for _, c := range calls.FindAllStringSubmatch(text, -1) {
				if f := c[1] + c[2]; !visited[f] && !general[f] {
					visited[f] = true
					visit(funcs[f])
				}
			}
		}
		visit(table[1][m[0]:end])
		out.types[table[1][m[2]:m[3]]] = props
	}
	for _, m := range regexp.MustCompile(`([a-z_]+): "([a-z_]+)"`).FindAllStringSubmatch(own[1], -1) {
		if out.types[m[1]] == nil {
			t.Fatalf("OWN_PROPS names %s, which the types table has not", m[1])
		}
		out.types[m[1]][m[2]] = true
	}
	return out
}

func TestCatalogShape_DriftFromTheClientsTypes(t *testing.T) {
	raw, err := os.ReadFile(examplesFile)
	if err != nil {
		t.Fatal(err)
	}
	p := &shapeProber{
		t: t, words: sourceStrings(t, ".", "media"), values: map[string][]any{},
		kinds: map[string]map[string]bool{}, keys: map[string]map[string]bool{}, without: map[string]map[string]bool{},
		done: map[string]bool{}, seen: map[string]bool{},
		out: &catalogShape{
			Note:   "Written by TestCatalogShape_DriftFromTheClientsTypes (internal/fluid/catalog_shape_test.go); do not edit.",
			Shared: sharedProps, Types: map[string]kindShape{},
		},
	}
	if err := json.Unmarshal(raw, &p.examples); err != nil {
		t.Fatal(err)
	}
	// An enum's words: no spaces, no prose.
	word := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_:/+-]{0,31}$`)
	p.words = slices.DeleteFunc(p.words, func(w string) bool { return !word.MatchString(w) })
	for _, w := range sourceStrings(t, ".") {
		if namePattern.MatchString(w) {
			p.names = append(p.names, w)
		}
	}
	all := map[string]bool{}
	for typ, spec := range catalog {
		for g := range spec.gestures {
			all[g] = true
		}
		if len(p.examples[typ]) == 0 {
			t.Fatalf("%s has no node of type %q: add one that shows every prop it takes", examplesFile, typ)
		}
	}
	for typ, nodes := range p.examples {
		if _, ok := catalog[typ]; !ok {
			t.Fatalf("%s: the catalog has no type %q", examplesFile, typ)
		}
		for _, n := range nodes {
			n["id"], n["type"] = "n", typ
			each(typ, any(n), func(any) {}, func(path string, v any, _ func(any)) {
				add(p.kinds, path, jsonKind(v))
				if obj, ok := v.(map[string]any); ok {
					for k, kv := range obj {
						add(p.keys, path, k)
						if !slices.ContainsFunc(p.values[k], func(v any) bool { return reflect.DeepEqual(v, kv) }) {
							p.values[k] = append(p.values[k], copyJSON(kv))
						}
					}
				}
			})
		}
	}
	// What an object somewhere does without is not required there.
	for typ, nodes := range p.examples {
		for _, n := range nodes {
			each(typ, any(n), func(any) {}, func(path string, v any, _ func(any)) {
				if obj, ok := v.(map[string]any); ok {
					for k := range p.keys[path] {
						if _, has := obj[k]; !has {
							add(p.without, path, k)
						}
					}
				}
			})
		}
	}
	page := readPage(t)
	for _, typ := range sortedKeys(catalog) {
		for i, n := range p.examples[typ] {
			if !takes(n) {
				t.Fatalf("%s: the core refuses example %d of %s", examplesFile, i, typ)
			}
			p.record(true, typ+" example", n, sortedKeys(n)...)
		}
		k := p.gesturesAndBinds(typ, catalog[typ], sortedKeys(all))
		for _, n := range p.examples[typ] {
			p.probeNode(copyJSON(n))
		}
		if page.types[typ] == nil {
			t.Errorf("shell.js draws no %s, or its types table is written in a new way", typ)
		}
		for _, prop := range sortedKeys(page.types[typ]) {
			if !reservedKeys[prop] && !slices.Contains(sharedProps, prop) && !p.keys[typ][prop] && !slices.Contains(drawnAsNothing[typ], prop) {
				t.Errorf("the page reads %q of a %s, which no example shows: add it to %s", prop, typ, examplesFile)
			}
		}
		k.Props = []string{}
		for _, prop := range sortedKeys(p.keys[typ]) {
			if !reservedKeys[prop] && !slices.Contains(sharedProps, prop) {
				k.Props = append(k.Props, prop)
			}
		}
		p.out.Types[typ] = k
	}
	for _, prop := range sortedKeys(page.root) {
		if !reservedKeys[prop] && !slices.Contains(sharedProps, prop) {
			t.Errorf("the page reads %q of the tree's root, which may be of any type: add it to sharedProps and show it in %s", prop, examplesFile)
		}
	}
	for _, prop := range sortedKeys(page.all) {
		known := func(typ string) bool { return p.keys[typ][prop] }
		if !reservedKeys[prop] && !slices.Contains(sharedProps, prop) && !slices.ContainsFunc(sortedKeys(catalog), known) {
			t.Errorf("the page reads %q of a node, which no example shows: add it to %s", prop, examplesFile)
		}
	}
	p.handlers()
	if t.Failed() {
		return
	}

	got := p.encode()
	if *updateShape {
		if err := os.WriteFile(shapeFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, _ := os.ReadFile(shapeFile)
	if !bytes.Equal(got, want) {
		t.Errorf("the catalog takes other nodes than %s says. Run\n\tgo test ./internal/fluid -run TestCatalogShape_Drift -update-catalog-shape\nand bring the clients' types up to date (adapters/ts/src/surface-tree.ts, adapters/python/loomcycle/surface_tree.py)", shapeFile)
	}
}

// handlers asks about an on entry, its reaction and the custom component's.
func (p *shapeProber) handlers() {
	text := map[string]any{"id": "new", "type": "text", "text": "Hi"}
	entry := map[string]any{
		"event": "go", "wake": true, "exclusive": true, "claim": true, "share": true,
		"effects": []any{map[string]any{"motion": "box", "attention": "pulse"}},
		"then": []any{
			map[string]any{"op": "replace", "id": "a", "node": text},
			map[string]any{"op": "update", "id": "box", "props": map[string]any{"text": "Hi", "tone": nil, "bind": nil, "on": nil, "from": map[string]any{"text": "/x"}}},
			map[string]any{"op": "insert", "parent": "box", "node": text, "index": 0.0},
			map[string]any{"op": "insert", "parent": "box", "node": text},
			map[string]any{"op": "remove", "id": "box"},
		},
	}
	button := func(e map[string]any) map[string]any {
		return map[string]any{"id": "n", "type": "button", "on": map[string]any{"press": e}}
	}
	if !takes(button(entry)) {
		p.t.Fatal("the core refuses the full on entry")
	}
	p.record(true, "a full on entry", button(entry), "on")
	known := func(where string, obj map[string]any, node map[string]any, skip ...string) {
		unknown := map[int]string{}
		for _, k := range append([]string{noSuchKey}, p.names...) {
			if _, ok := obj[k]; ok || slices.Contains(skip, k) {
				continue
			}
			if k != noSuchKey && p.strictKnows(obj, node, k, unknown) {
				p.t.Errorf("%s takes %q: show it in handlers and type it in the clients", where, k)
			}
			if k == noSuchKey {
				obj[k] = 1.0
				p.record(false, where+" has no such key", node)
			}
			delete(obj, k)
		}
	}
	full := copyJSON(button(entry))
	known("an on entry", full["on"].(map[string]any)["press"].(map[string]any), full)
	ops := full["on"].(map[string]any)["press"].(map[string]any)["then"].([]any)
	for _, op := range ops {
		op := op.(map[string]any)
		// An op of one kind is told apart from another's fields by value.
		known(op["op"].(string), op, full, "op", "id", "node", "props", "parent", "index")
	}
	for _, k := range []string{"event"} {
		n := copyJSON(button(entry))
		delete(n["on"].(map[string]any)["press"].(map[string]any), k)
		p.record(takes(n), "an on entry needs "+k, n)
	}
	for _, props := range []map[string]any{{"id": "x"}, {"type": "text"}, {"children": []any{}}} {
		n := button(map[string]any{"event": "go", "then": []any{map[string]any{"op": "update", "id": "box", "props": props}}})
		p.record(takes(n), "an update cannot change "+sortedKeys(props)[0], n)
	}
	n := button(map[string]any{"event": "go", "then": []any{map[string]any{"op": "move", "id": "box"}}})
	p.record(takes(n), "no op move", n)

	custom := func(extra map[string]any) map[string]any {
		n := map[string]any{"id": "n", "type": "x-dial", "turns": 3.0, "motion": "its own", "on": map[string]any{"turned": map[string]any{"event": "turned", "wake": true}}}
		for k, v := range extra {
			n[k] = v
		}
		return n
	}
	for _, extra := range []map[string]any{
		{}, {"children": []any{text}}, {"bind": "k"}, {"from": map[string]any{"turns": "/x"}},
		{"on": map[string]any{"turned": map[string]any{"event": "turned", "then": []any{map[string]any{"op": "remove", "id": "box"}}}}},
	} {
		n := custom(extra)
		p.record(takes(n), "a custom component "+strings.Join(sortedKeys(extra), ""), n, sortedKeys(n)...)
	}
	n = map[string]any{"id": "n", "type": "no_such_type"}
	p.record(takes(n), "no such type", n)
	p.record(takes(map[string]any{"type": "text"}), "a node needs an id", map[string]any{"type": "text"})
}

// encode writes one probe a line, so a change reads as one.
func (p *shapeProber) encode() []byte {
	var b bytes.Buffer
	line := func(v any) string {
		var l bytes.Buffer
		enc := json.NewEncoder(&l)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		return strings.TrimSpace(l.String())
	}
	fmt.Fprintf(&b, "{\n\"note\": %s,\n\"shared\": %s,\n\"types\": {\n", line(p.out.Note), line(p.out.Shared))
	types := sortedKeys(p.out.Types)
	for i, typ := range types {
		fmt.Fprintf(&b, "  %q: %s%s\n", typ, line(p.out.Types[typ]), comma(i, len(types)))
	}
	b.WriteString("},\n\"accept\": [\n")
	for i, pr := range p.out.Accept {
		fmt.Fprintf(&b, "  %s%s\n", line(pr), comma(i, len(p.out.Accept)))
	}
	b.WriteString("],\n\"refuse\": [\n")
	for i, pr := range p.out.Refuse {
		fmt.Fprintf(&b, "  %s%s\n", line(pr), comma(i, len(p.out.Refuse)))
	}
	b.WriteString("]\n}\n")
	return b.Bytes()
}

func comma(i, n int) string {
	if i < n-1 {
		return ","
	}
	return ""
}
