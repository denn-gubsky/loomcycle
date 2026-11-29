package dockerfilter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fixtureKinds maps each capture in testdata to the canonical struct it
// decodes into.
var fixtureKinds = map[string]func() any{
	"create-session":          func() any { return &createBody{} },
	"create-session-egress":   func() any { return &createBody{} },
	"create-session-git":      func() any { return &createBody{} },
	"create-probe":            func() any { return &createBody{} },
	"create-gateway":          func() any { return &createBody{} },
	"exec-create":             func() any { return &execBody{} },
	"exec-create-interactive": func() any { return &execBody{} },
	"exec-start":              func() any { return &execStartBody{} },
	"network-create":          func() any { return &networkBody{} },
}

// RFC HJ D2: the canonical structs hold exactly the fields the engine's CLI
// sends at the pinned API version: every field of every struct appears in
// some capture, and every key of every capture is a field. A field nobody
// sends would widen what the filter takes; a key no struct has would make
// the filter refuse the engine.
func TestCanonicalStructs_AreExactlyTheCapturedFields(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	if err != nil || len(files) != len(fixtureKinds) {
		t.Fatalf("captures %v (%v), want one per kind in fixtureKinds", files, err)
	}
	seen := map[reflect.Type]map[string]bool{}
	var walk func(v any, t reflect.Type)
	walk = func(v any, t reflect.Type) {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		obj, ok := v.(map[string]any)
		if !ok || t.Kind() != reflect.Struct {
			return
		}
		if seen[t] == nil {
			seen[t] = map[string]bool{}
		}
		s := shapeOf(t)
		for k, val := range obj {
			seen[t][k] = true
			if _, ok := s.byFold[strings.ToLower(k)]; !ok || s.byFold[strings.ToLower(k)] != k {
				panic(fmt.Sprintf("%s: the capture's key %q is no field", t.Name(), k))
			}
			f, _ := t.FieldByNameFunc(func(n string) bool {
				sf, _ := t.FieldByName(n)
				name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
				return name == k
			})
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch {
			case s.nested[k] != nil:
				walk(val, ft)
			case s.mapOf[k] != nil:
				if m, ok := val.(map[string]any); ok {
					et := ft.Elem()
					for _, mv := range m {
						walk(mv, et)
					}
				}
			}
		}
	}
	for name, mk := range fixtureKinds {
		b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: %v", name, r)
				}
			}()
			walk(v, reflect.TypeOf(mk()))
		}()
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(createBody{}), reflect.TypeOf(hostConfig{}), reflect.TypeOf(logConfig{}),
		reflect.TypeOf(restartPolicy{}), reflect.TypeOf(networkingConfig{}), reflect.TypeOf(endpointSettings{}),
		reflect.TypeOf(execBody{}), reflect.TypeOf(execStartBody{}), reflect.TypeOf(networkBody{}), reflect.TypeOf(ipam{})} {
		var never []string
		for _, f := range shapeOf(typ).byFold {
			if !seen[typ][f] {
				never = append(never, f)
			}
		}
		sort.Strings(never)
		if len(never) > 0 {
			t.Errorf("%s: fields no capture sends: %v", typ.Name(), never)
		}
	}
}

// What the filter forwards for each of the engine's captured bodies is that
// body: every value kept, and a key it drops only one whose value was empty
// (null, {}, [] or ""), which the daemon reads as absent.
func TestRebuilt_KeepsEveryValueTheEngineSends(t *testing.T) {
	for name, mk := range fixtureKinds {
		b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		out, err := rebuilt(b, mk())
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var in, got map[string]any
		_ = json.Unmarshal(b, &in)
		_ = json.Unmarshal(out, &got)
		if d := diffKept("", in, got); d != "" {
			t.Errorf("%s: %s", name, d)
		}
	}
}

func diffKept(where string, in, got map[string]any) string {
	for k, v := range in {
		g, ok := got[k]
		if !ok {
			if !emptyJSON(v) {
				return fmt.Sprintf("%s%s dropped (was %v)", where, k, v)
			}
			continue
		}
		im, iok := v.(map[string]any)
		gm, gok := g.(map[string]any)
		if iok && gok {
			if d := diffKept(where+k+".", im, gm); d != "" {
				return d
			}
			continue
		}
		if !reflect.DeepEqual(v, g) {
			return fmt.Sprintf("%s%s = %v, sent %v", where, k, g, v)
		}
	}
	for k := range got {
		if _, ok := in[k]; !ok {
			return fmt.Sprintf("%s%s added", where, k)
		}
	}
	return ""
}

func emptyJSON(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// RFC HJ §3.1: keys are matched as Go matches them, and anything Go would
// fold onto a field other than by ASCII case is refused, as is a key given
// twice under folding.
func TestDecodeCanonical_MatchesKeysTheWayTheDaemonDoesAndRefusesTheRest(t *testing.T) {
	long := string(rune(0x017f))   // ſ, folds to s
	kelvin := string(rune(0x212a)) // K, folds to k
	for body, want := range map[string]string{
		`{"privileged":true}`:                    "",
		`{"PRIVILEGED":true}`:                    "",
		`{"Privileged":false,"PRIVILEGED":true}`: "twice",
		`{"Privileged":true,"Privileged":false}`: "twice",
		`{"Privi` + long + `eged":true}`:         "only ASCII",
		`{"Lin` + kelvin + `s":["x"]}`:           "only ASCII",
		`{"Privileged":true,"x-y":1}`:            "only ASCII",
		`{"Bogus":1}`:                            "unknown field",
		`{"Tmpfs":{"/tmp":"a","/tmp":"b"}}`:      "twice",
		`{"Tmpfs":{"/TMP":"a","/tmp":"b"}}`:      "",
		`{"LogConfig":{"TYPE":"syslog"}}`:        "",
		`{"LogConfig":{"Type":"x","type":"y"}}`:  "twice",
		`{"LogConfig":{"Bogus":1}}`:              "unknown field",
		`{"Privileged":"yes"}`:                   "cannot unmarshal",
		`{"Memory":1.5}`:                         "cannot unmarshal",
		`[1]`:                                    "not a JSON object",
		`{"Privileged":true} x`:                  "after",
		`{"Privileged` + "\\u0000" + `":true}`:   "only ASCII",
		`{"Privileged":true}`:                    "",
		`{"Memory":` + strings.Repeat("[", 40) + `1` + strings.Repeat("]", 40) + `}`: "too deep",
	} {
		var h hostConfig
		err := decodeCanonical([]byte(body), &h)
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", body, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: err = %v, want %q", body, err, want)
		}
		if want == "" && err == nil && strings.Contains(strings.ToLower(body), "privileged") && (h.Privileged == nil || !*h.Privileged) {
			t.Errorf("%s: Privileged not read as the daemon would read it", body)
		}
	}
}

// RFC HJ §2.3: the ownership record holds under concurrent creates, starts
// and deletes: every container made through the filter is the worker's
// until deleted, and once all are deleted none is on record.
func TestFilter_TheOwnershipRecordHoldsUnderConcurrency(t *testing.T) {
	h := newHarness(t)
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan string, 4*n)
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("loomws-k-r%d", i)
			a := h.call(http.MethodPost, "/containers/create?name="+name, h.fixture("create-probe"))
			var v struct{ Id string }
			if json.Unmarshal([]byte(a.text), &v) != nil || v.Id == "" {
				errs <- "create " + name + ": " + a.text
				return
			}
			ids[i] = v.Id
			if a := h.call(http.MethodPost, "/containers/"+v.Id+"/start", nil); a.status >= 400 {
				errs <- "start " + name + ": " + a.text
			}
			if a := h.call(http.MethodGet, "/containers/"+name+"/json", nil); a.status >= 400 {
				errs <- "inspect " + name + ": " + a.text
			}
			if a := h.call(http.MethodDelete, "/containers/"+v.Id+"?force=1", nil); a.status >= 400 {
				errs <- "delete " + name + ": " + a.text
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	for _, id := range ids {
		if h.f.containers[id] {
			t.Errorf("%s still on record after its delete", id)
		}
	}
	if !slices.Equal(nil, keys(h.f.containers)) {
		t.Errorf("on record after every delete: %v", keys(h.f.containers))
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
