//go:build !race

// Not under the race detector: one goroutine asks the core tens of thousands
// of questions. The census job runs it plain (its name has "Every").

package fluid

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// oddValues are what an agent may have sent as a prop no rule read yet.
var oddValues = []string{`320`, `"x"`, `[1]`, `{"a": 1}`}

// TestStoredTree_EveryTreeThatReadsTakesAWriteElsewhere: a stored tree may hold a
// value a later rule refuses. Whatever ParseTree reads, a patch of another
// node, a person's prepared reaction and a claim must be taken.
func TestStoredTree_EveryTreeThatReadsTakesAWriteElsewhere(t *testing.T) {
	var shape struct {
		Shared []string `json:"shared"`
		Types  map[string]struct {
			Props []string `json:"props"`
		} `json:"types"`
	}
	var examples map[string][]map[string]json.RawMessage
	for file, into := range map[string]any{"testdata/catalog_shape.json": &shape, "testdata/catalog_examples.json": &examples} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	props := map[string]bool{"src": true, "poster": true}
	for _, p := range shape.Shared {
		props[p] = true
	}
	for _, s := range shape.Types {
		for _, p := range s.Props {
			props[p] = true
		}
	}
	delete(props, PropClaimedBy) // the core's own
	delete(props, PropClaimedAt)

	read, failed := 0, map[string]string{}
	try := func(what, node, then string) {
		if then == "" {
			then = `{"op": "update", "id": "zz-h", "props": {"text": "b"}}`
		}
		tr, err := ParseTree([]byte(`{"rev": 3, "root": {"id": "zz-r", "type": "stack", "children": [` + node +
			`{"id": "zz-h", "type": "heading", "text": "a"},
			 {"id": "zz-b", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [` + then + `]}}}]}}`))
		if err != nil {
			return // not a tree a store can hold
		}
		read++
		patch, err := ParseCommand([]byte(`{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "zz-h", "props": {"text": "c"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		_, perr := Apply(tr, patch, Limits{})
		_, _, rerr := React(tr, "zz-b", "go", Limits{})
		_, cerr := Claim(tr, "zz-b", "bob", time.Unix(0, 0), Limits{})
		for by, err := range map[string]error{"patch": perr, "reaction": rerr, "claim": cerr} {
			if err != nil {
				failed[what+" by a "+by] = err.Error()
			}
		}
	}
	for typ, spec := range catalog {
		base := map[string]json.RawMessage{}
		if ex := examples[typ]; len(ex) > 0 {
			for k, v := range ex[0] {
				base[k] = v
			}
		}
		base["id"], base["type"] = json.RawMessage(`"n"`), json.RawMessage(`"`+typ+`"`)
		for p := range props {
			for _, v := range oddValues {
				node := map[string]json.RawMessage{}
				for k, b := range base {
					node[k] = b
				}
				node[p] = json.RawMessage(v)
				raw, err := json.Marshal(node)
				if err != nil {
					t.Fatal(err)
				}
				what := fmt.Sprintf("%s.%s = %s", typ, p, v)
				try(what, string(raw)+",", "")
				try(what+" in a then", "", `{"op": "insert", "parent": "zz-r", "node": `+string(raw)+`}`)
				delete(node, p)
				if raw, err = json.Marshal(node); err != nil {
					t.Fatal(err)
				}
				// Setting it is refused when the reaction is made, as ever:
				// only the agent's patch and the claim must pass.
				if _, err := ParseNode(raw); err == nil && !spec.custom {
					tryUpdate(t, what, string(raw), p, v, failed)
				}
			}
		}
	}
	if read < 1000 {
		t.Fatalf("only %d trees were read: the test asks nothing", read)
	}
	n := 0
	for what, err := range failed {
		if n++; n <= 20 {
			t.Errorf("%s: %s", what, err)
		}
	}
	if n > 20 {
		t.Errorf("and %d more", n-20)
	}
}

func tryUpdate(t *testing.T, what, node, prop, value string, failed map[string]string) {
	t.Helper()
	tr, err := ParseTree([]byte(`{"rev": 3, "root": {"id": "zz-r", "type": "stack", "children": [` + node + `,
		{"id": "zz-h", "type": "heading", "text": "a"},
		{"id": "zz-b", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "n", "props": {"` + prop + `": ` + value + `}}]}}}]}}`))
	if err != nil {
		return
	}
	patch := Command{Fluid: Version, Kind: KindPatch, Ops: []PatchOp{{Op: PatchUpdate, ID: "zz-h", Props: map[string]json.RawMessage{"text": json.RawMessage(`"c"`)}}}}
	if _, err := Apply(tr, patch, Limits{}); err != nil {
		failed[what+" in a then's update by a patch"] = err.Error()
	}
	if _, err := Claim(tr, "zz-b", "bob", time.Unix(0, 0), Limits{}); err != nil {
		failed[what+" in a then's update by a claim"] = err.Error()
	}
}
