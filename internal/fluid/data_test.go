package fluid

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func mustData(t *testing.T, raw string) Data {
	t.Helper()
	d, err := ParseData([]byte(raw))
	if err != nil {
		t.Fatalf("ParseData: %v", err)
	}
	return d
}

func mustOps(t *testing.T, raw string) []DataOp {
	t.Helper()
	ops, err := ParseDataOps([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDataOps: %v", err)
	}
	return ops
}

func valuesJSON(t *testing.T, d Data) string {
	t.Helper()
	b, err := json.Marshal(d.Values)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil, want a %s refusal", code)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error %v does not wrap ErrInvalid", err)
	}
	if got := DataErrorCode(err); got != code {
		t.Fatalf("code %q (%v), want %q", got, err, code)
	}
}

func TestParsePointer_ReadsRFC6901(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"/", []string{""}},
		{"/a", []string{"a"}},
		{"/a/b/0", []string{"a", "b", "0"}},
		{"/a~1b", []string{"a/b"}},
		{"/m~0n", []string{"m~n"}},
		{"/~01", []string{"~1"}},
		{"/a//b", []string{"a", "", "b"}},
	}
	for _, c := range cases {
		got, err := ParsePointer(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParsePointer(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"a", "a/b", "/a~", "/a~2", "/~x", "/" + strings.Repeat("a/", MaxDataDepth), "/" + strings.Repeat("x", MaxPointerBytes)} {
		_, err := ParsePointer(bad)
		wantCode(t, err, DataCodeInvalidPointer)
	}
}

func TestApplyDataOps_SetCreatesTheObjectsOnTheWay(t *testing.T) {
	next, err := ApplyDataOps(mustData(t, ""), mustOps(t, `[{"op":"set","path":"/weather/kyiv/temp","value":-3}]`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := valuesJSON(t, next); got != `{"weather":{"kyiv":{"temp":-3}}}` || next.Rev != 1 {
		t.Fatalf("rev %d, values %s", next.Rev, got)
	}
}

func TestApplyDataOps_SetReplacesAnArrayItemByIndex(t *testing.T) {
	cur := mustData(t, `{"rev":4,"values":{"list":[1,2,3],"esc/aped":{"t~x":0}}}`)
	next, err := ApplyDataOps(cur, mustOps(t, `[{"op":"set","path":"/list/1","value":"two"},{"op":"set","path":"/esc~1aped/t~0x","value":9}]`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := valuesJSON(t, next); got != `{"esc/aped":{"t~x":9},"list":[1,"two",3]}` || next.Rev != 5 {
		t.Fatalf("rev %d, values %s", next.Rev, got)
	}
}

func TestApplyDataOps_KeepsLargeNumbersExactly(t *testing.T) {
	next, err := ApplyDataOps(mustData(t, ""), mustOps(t, `[{"op":"set","path":"/id","value":9007199254740993}]`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(next)
	if back := mustData(t, string(b)); valuesJSON(t, back) != `{"id":9007199254740993}` {
		t.Fatalf("round trip gave %s", valuesJSON(t, back))
	}
	var viaJSON Data
	if err := json.Unmarshal(b, &viaJSON); err != nil || valuesJSON(t, viaJSON) != `{"id":9007199254740993}` {
		t.Fatalf("json.Unmarshal gave %s, %v", valuesJSON(t, viaJSON), err)
	}
}

func TestApplyDataOps_AppendDropsTheOldestPastMax(t *testing.T) {
	cur := mustData(t, `{"rev":1,"values":{"s":[1,2,3]}}`)
	next, err := ApplyDataOps(cur, mustOps(t, `[{"op":"append","path":"/s","value":4,"max":3},{"op":"append","path":"/new/series","value":{"t":1,"v":2}}]`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := valuesJSON(t, next); got != `{"new":{"series":[{"t":1,"v":2}]},"s":[2,3,4]}` {
		t.Fatalf("values %s", got)
	}
	// An array a set made longer than max is cut to it by the next append.
	long, _ := ApplyDataOps(mustData(t, ""), mustOps(t, `[{"op":"set","path":"/s","value":[1,2,3,4,5]},{"op":"append","path":"/s","value":6,"max":2}]`), DataOptions{})
	if got := valuesJSON(t, long); got != `{"s":[5,6]}` {
		t.Fatalf("values %s", got)
	}
}

func TestApplyDataOps_AppendDefaultsToMaxAppend(t *testing.T) {
	d := mustData(t, "")
	var err error
	for i := 0; i < MaxAppend+5; i++ {
		if d, err = ApplyDataOps(d, mustOps(t, fmt.Sprintf(`[{"op":"append","path":"/s","value":%d}]`, i)), DataOptions{MaxBytes: MaxMaxDataBytes}); err != nil {
			t.Fatal(err)
		}
	}
	s := d.Values["s"].([]any)
	if len(s) != MaxAppend || s[0] != json.Number("5") {
		t.Fatalf("len %d, first %v", len(s), s[0])
	}
}

func TestApplyDataOps_RemoveDeletesAKeyOrAnItemAndIgnoresTheAbsent(t *testing.T) {
	cur := mustData(t, `{"rev":2,"values":{"a":{"b":1,"c":2},"l":[1,2,3],"nest":[[1,2]]}}`)
	next, err := ApplyDataOps(cur, mustOps(t, `[
	  {"op":"remove","path":"/a/b"},{"op":"remove","path":"/l/0"},{"op":"remove","path":"/nest/0/1"},
	  {"op":"remove","path":"/gone"},{"op":"remove","path":"/gone/deeper"},{"op":"remove","path":"/l/9"}]`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := valuesJSON(t, next); got != `{"a":{"c":2},"l":[2,3],"nest":[[1]]}` || next.Rev != 3 {
		t.Fatalf("rev %d, values %s", next.Rev, got)
	}
}

func TestApplyDataOps_RefusesWhatNoWriteMayDo(t *testing.T) {
	cur := mustData(t, `{"rev":1,"values":{"n":5,"l":[1]}}`)
	cases := []struct{ name, ops, code string }{
		{"no ops", `[]`, DataCodeInvalidOp},
		{"unknown op", `[{"op":"merge","path":"/a","value":1}]`, DataCodeInvalidOp},
		{"set without value", `[{"op":"set","path":"/a"}]`, DataCodeInvalidOp},
		{"set with max", `[{"op":"set","path":"/a","value":1,"max":2}]`, DataCodeInvalidOp},
		{"remove with value", `[{"op":"remove","path":"/a","value":1}]`, DataCodeInvalidOp},
		{"append max zero", `[{"op":"append","path":"/a","value":1,"max":0}]`, DataCodeInvalidOp},
		{"append max over the bound", `[{"op":"append","path":"/a","value":1,"max":1001}]`, DataCodeInvalidOp},
		{"the root", `[{"op":"set","path":"","value":{}}]`, DataCodeInvalidPointer},
		{"no leading slash", `[{"op":"set","path":"a","value":1}]`, DataCodeInvalidPointer},
		{"bad index", `[{"op":"set","path":"/l/01","value":1}]`, DataCodeInvalidPointer},
		{"dash index", `[{"op":"set","path":"/l/-","value":1}]`, DataCodeInvalidPointer},
		{"index past the end", `[{"op":"set","path":"/l/1","value":1}]`, DataCodeNoPath},
		{"through a missing item", `[{"op":"set","path":"/l/3/x","value":1}]`, DataCodeNoPath},
		{"through a scalar", `[{"op":"set","path":"/n/x","value":1}]`, DataCodeNotAContainer},
		{"append to a scalar", `[{"op":"append","path":"/n","value":1}]`, DataCodeNotAnArray},
		{"feeds", `[{"op":"set","path":"/_feeds/kyiv","value":{"ok":true}}]`, DataCodeReservedPath},
		{"remove feeds", `[{"op":"remove","path":"/_feeds"}]`, DataCodeReservedPath},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ApplyDataOps(cur, mustOps(t, c.ops), DataOptions{})
			wantCode(t, err, c.code)
		})
	}
}

func TestParseDataOps_RefusesUnknownFieldsAndDuplicateKeys(t *testing.T) {
	for _, raw := range []string{
		`{"op":"set"}`,
		`[{"op":"set","path":"/a","value":1,"extra":true}]`,
		`[{"op":"set","path":"/a","value":{"k":1,"K":2}}]`,
		`[{"op":"set","op":"remove","path":"/a"}]`,
	} {
		_, err := ParseDataOps([]byte(raw))
		wantCode(t, err, DataCodeInvalidOp)
	}
}

func TestApplyDataOps_IsAllOrNone(t *testing.T) {
	cur := mustData(t, `{"rev":7,"values":{"a":{"b":1},"l":[1,2]}}`)
	before := valuesJSON(t, cur)
	_, err := ApplyDataOps(cur, mustOps(t, `[{"op":"set","path":"/a/b","value":2},{"op":"append","path":"/l","value":3},{"op":"remove","path":"/l/0"},{"op":"append","path":"/a/b","value":3}]`), DataOptions{})
	wantCode(t, err, DataCodeNotAnArray)
	if !strings.Contains(err.Error(), "op 3") {
		t.Errorf("error %q does not name the op", err)
	}
	if got := valuesJSON(t, cur); got != before || cur.Rev != 7 {
		t.Fatalf("a refused write changed the model: rev %d, %s", cur.Rev, got)
	}
}

func TestApplyDataOps_RefusesAStaleBaseRev(t *testing.T) {
	cur := mustData(t, `{"rev":3,"values":{}}`)
	stale, fresh := 2, 3
	_, err := ApplyDataOps(cur, mustOps(t, `[{"op":"set","path":"/a","value":1}]`), DataOptions{BaseRev: &stale})
	wantCode(t, err, DataCodeStaleRev)
	if next, err := ApplyDataOps(cur, mustOps(t, `[{"op":"set","path":"/a","value":1}]`), DataOptions{BaseRev: &fresh}); err != nil || next.Rev != 4 {
		t.Fatalf("a current base_rev: rev %d, %v", next.Rev, err)
	}
}

func TestApplyDataOps_RefusesAModelOverItsByteBound(t *testing.T) {
	big := `[{"op":"set","path":"/s","value":"` + strings.Repeat("x", 200) + `"}]`
	_, err := ApplyDataOps(mustData(t, ""), mustOps(t, big), DataOptions{MaxBytes: 100})
	wantCode(t, err, DataCodeTooLarge)
	if _, err := ApplyDataOps(mustData(t, ""), mustOps(t, big), DataOptions{MaxBytes: 300}); err != nil {
		t.Fatalf("within 300 bytes: %v", err)
	}
	// The default is 64 KiB, and no setting lifts the bound past 1 MiB.
	over64k := `[{"op":"set","path":"/s","value":"` + strings.Repeat("x", DefaultMaxDataBytes) + `"}]`
	wantCode(t, func() error { _, err := ApplyDataOps(mustData(t, ""), mustOps(t, over64k), DataOptions{}); return err }(), DataCodeTooLarge)
	over1m := `[{"op":"set","path":"/s","value":"` + strings.Repeat("x", MaxMaxDataBytes) + `"}]`
	wantCode(t, func() error {
		_, err := ApplyDataOps(mustData(t, ""), mustOps(t, over1m), DataOptions{MaxBytes: 4 * MaxMaxDataBytes})
		return err
	}(), DataCodeTooLarge)
}

func TestApplyDataOps_RefusesValuesNestedPastTheBound(t *testing.T) {
	deep := strings.Repeat("[", MaxDataDepth) + strings.Repeat("]", MaxDataDepth)
	_, err := ApplyDataOps(mustData(t, ""), mustOps(t, `[{"op":"set","path":"/a","value":`+deep+`}]`), DataOptions{})
	wantCode(t, err, DataCodeTooDeep)
}

func TestApplyDataOps_OnlyTheCoreWritesUnderFeeds(t *testing.T) {
	ops := mustOps(t, `[{"op":"set","path":"/_feeds/kyiv","value":{"ok":true,"at":"2026-12-07T10:00:00Z"}}]`)
	_, err := ApplyDataOps(mustData(t, ""), ops, DataOptions{})
	wantCode(t, err, DataCodeReservedPath)
	next, err := ApplyDataOps(mustData(t, ""), ops, DataOptions{Core: true})
	if err != nil {
		t.Fatal(err)
	}
	// A key that only starts like the reserved one is anyone's.
	if _, err := ApplyDataOps(next, mustOps(t, `[{"op":"set","path":"/_feedsx","value":1},{"op":"set","path":"/x/_feeds","value":1}]`), DataOptions{}); err != nil {
		t.Fatalf("a key beside _feeds: %v", err)
	}
}

func TestNewData_StartsAtRevisionOneAndChecksAsAWriteDoes(t *testing.T) {
	d, err := NewData(json.RawMessage(`{"weather":{"kyiv":{"temp":null}}}`), DataOptions{})
	if err != nil || d.Rev != 1 || valuesJSON(t, d) != `{"weather":{"kyiv":{"temp":null}}}` {
		t.Fatalf("rev %d, %v", d.Rev, err)
	}
	_, err = NewData(json.RawMessage(`[1]`), DataOptions{})
	wantCode(t, err, DataCodeInvalidOp)
	_, err = NewData(json.RawMessage(`{"_feeds":{}}`), DataOptions{})
	wantCode(t, err, DataCodeReservedPath)
	_, err = NewData(json.RawMessage(`{"s":"`+strings.Repeat("x", 100)+`"}`), DataOptions{MaxBytes: 50})
	wantCode(t, err, DataCodeTooLarge)
}

func TestParseData_ReadsWhatApplyStored(t *testing.T) {
	if d := mustData(t, ""); d.Rev != 0 || len(d.Values) != 0 {
		t.Fatalf("empty: %+v", d)
	}
	if b, _ := json.Marshal(mustData(t, "null")); string(b) != `{"rev":0,"values":{}}` {
		t.Fatalf("empty model encodes as %s", b)
	}
	next, _ := ApplyDataOps(mustData(t, ""), mustOps(t, `[{"op":"set","path":"/a","value":[1.50,"x",{"y":true}]}]`), DataOptions{})
	b, _ := json.Marshal(next)
	if back := mustData(t, string(b)); back.Rev != 1 || valuesJSON(t, back) != `{"a":[1.50,"x",{"y":true}]}` {
		t.Fatalf("read back rev %d, %s", back.Rev, valuesJSON(t, back))
	}
	for _, bad := range []string{`[1]`, `{"rev":1,"values":[1]}`, `{"rev":"x"}`} {
		if _, err := ParseData([]byte(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseData(%s) = %v", bad, err)
		}
	}
}
