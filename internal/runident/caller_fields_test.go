package runident

import (
	"strings"
	"testing"
)

func TestMergeCallerFields_FillsRepeatsAndRefusesAChange(t *testing.T) {
	outer := &ParentContext{FunctionKey: "app:a", WalkID: "r_outer", Labels: map[string]string{"project": "p"}}
	for name, tc := range map[string]struct {
		inherited, own *ParentContext
		want           *ParentContext
		refused        string
	}{
		"neither":           {nil, nil, nil, ""},
		"only runtime ones": {&ParentContext{WalkID: "r"}, &ParentContext{WalkID: "r2", State: "s"}, nil, ""},
		"own":               {nil, &ParentContext{FunctionKey: "app:b", WaveID: "w"}, &ParentContext{FunctionKey: "app:b"}, ""},
		"inherited":         {outer, nil, &ParentContext{FunctionKey: "app:a"}, ""},
		"repeated":          {outer, &ParentContext{FunctionKey: "app:a"}, &ParentContext{FunctionKey: "app:a"}, ""},
		"empty field":       {outer, &ParentContext{TierAtRun: "pro"}, &ParentContext{FunctionKey: "app:a", TierAtRun: "pro"}, ""},
		"changed":           {outer, &ParentContext{FunctionKey: "app:b"}, nil, "function_key"},
		"too long":          {nil, &ParentContext{RootAgentRunID: strings.Repeat("x", 257)}, nil, "root_agent_run_id"},
	} {
		got, err := MergeCallerFields(tc.inherited, tc.own)
		if tc.refused != "" {
			if err == nil || !strings.Contains(err.Error(), "parent_context."+tc.refused) {
				t.Errorf("%s: err = %v, want a refusal naming %s", name, err, tc.refused)
			}
			continue
		}
		if err != nil || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, err, tc.want)
			continue
		}
		if got != nil && (got.FunctionKey != tc.want.FunctionKey || got.RootAgentRunID != tc.want.RootAgentRunID ||
			got.TierAtRun != tc.want.TierAtRun || got.WalkID != "" || got.WaveID != "" || got.Labels != nil) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}
