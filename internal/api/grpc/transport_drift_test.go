package grpc

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Every field of a decision event's payload is on every transport: the proto
// message, the TS adapter's interface, the Python adapter's dataclass and its
// decode. The fields are read from the Go struct, so a field added there fails
// here until each transport carries it; a transport that lacks one delivers
// the event with that part silently missing.
func TestDecisionEvents_EveryTransportCarriesEveryField(t *testing.T) {
	const (
		proto = "../../../proto/loomcycle.proto"
		ts    = "../../../adapters/ts/src/types.ts"
		py    = "../../../adapters/python/loomcycle/events.py"
	)
	for _, ev := range []struct {
		name      string
		payload   any
		minFields int // what the struct had when this was written: an empty read must not pass
		pyDecode  string
		pyVar     string
	}{
		{"HookDecision", providers.HookDecisionInfo{}, 9, "hd = HookDecision(", "h"},
		{"TeamDecision", providers.TeamDecisionInfo{}, 5, "td = TeamDecision(", "d"},
		{"TeamStep", providers.TeamStepInfo{}, 12, "ts = TeamStep(", "s"},
		{"ReviewVerdict", providers.ReviewVerdictInfo{}, 3, "rv = ReviewVerdict(", "v"},
	} {
		var fields []string
		rt := reflect.TypeOf(ev.payload)
		for i := range rt.NumField() {
			name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			if name == "-" {
				continue // kept off every wire
			}
			fields = append(fields, name)
		}
		if len(fields) < ev.minFields {
			t.Fatalf("read %d fields from %s", len(fields), rt)
		}
		for _, tc := range []struct {
			what, path, start, end string
			spell                  func(string) []string
		}{
			{"proto", proto, "message " + ev.name + " {", "\n}",
				func(f string) []string { return []string{" " + f + " = "} }},
			{"TS interface", ts, "export interface " + ev.name + "Info {", "\n}",
				func(f string) []string { return []string{" " + f + ":", " " + f + "?:"} }},
			{"Python dataclass", py, "class " + ev.name + ":", "\n\n\n",
				func(f string) []string { return []string{" " + f + ":"} }},
			{"Python decode", py, ev.pyDecode, ")",
				func(f string) []string { return []string{f + "=" + ev.pyVar + "." + f} }},
		} {
			t.Run(ev.name+"/"+tc.what, func(t *testing.T) {
				b, err := os.ReadFile(tc.path)
				if err != nil {
					t.Skipf("%s not readable from here: %v", tc.path, err)
				}
				_, blk, ok := strings.Cut(string(b), tc.start)
				if !ok {
					t.Fatalf("%q not found", tc.start)
				}
				blk, _, _ = strings.Cut(blk, tc.end)
				for _, f := range fields {
					found := false
					for _, s := range tc.spell(f) {
						found = found || strings.Contains(blk, s)
					}
					if !found {
						t.Errorf("does not carry %s", f)
					}
				}
			})
		}
	}
}
