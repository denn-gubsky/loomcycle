package runident

import (
	"maps"
	"strings"
	"testing"
)

func TestValidateLabels_RefusesWhatAFilterCouldNotMatch(t *testing.T) {
	nine := map[string]string{}
	for _, c := range "abcdefghi" {
		nine[string(c)] = "x"
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		ok     bool
	}{
		{"none", nil, true},
		{"plain", map[string]string{"project": "p_81", "plan_item": "SF-204"}, true},
		{"colon_and_unicode_in_value", map[string]string{"a.b-c": "x:y Ünï"}, true},
		{"longest", map[string]string{"n" + strings.Repeat("x", 62): strings.Repeat("v", 128)}, true},
		{"empty_name", map[string]string{"": "x"}, false},
		{"upper_case_name", map[string]string{"Project": "x"}, false},
		{"colon_in_name", map[string]string{"a:b": "x"}, false},
		{"name_too_long", map[string]string{"n" + strings.Repeat("x", 63): "x"}, false},
		{"empty_value", map[string]string{"a": ""}, false},
		{"value_too_long", map[string]string{"a": strings.Repeat("v", 129)}, false},
		{"line_break", map[string]string{"a": "x\ny"}, false},
		{"nul", map[string]string{"a": "x\x00"}, false},
		{"broken_utf8", map[string]string{"a": "\xff"}, false},
		{"nine", nine, false},
	} {
		if err := ValidateLabels(tc.labels); (err == nil) != tc.ok {
			t.Errorf("%s: ValidateLabels = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

func TestMergeLabels_AnInheritedLabelMayBeRepeatedNotChanged(t *testing.T) {
	outer := map[string]string{"project": "p1"}
	got, err := MergeLabels(outer, map[string]string{"project": "p1", "part": "ui"})
	if err != nil || !maps.Equal(got, map[string]string{"project": "p1", "part": "ui"}) {
		t.Fatalf("MergeLabels = %v, %v", got, err)
	}
	if len(outer) != 1 {
		t.Errorf("the inherited set was changed: %v", outer)
	}
	if _, err := MergeLabels(outer, map[string]string{"project": "p2"}); err == nil {
		t.Error("a changed inherited label was accepted")
	}
	if got, err := MergeLabels(nil, nil); got != nil || err != nil {
		t.Errorf("nothing merged = %v, %v, want nil", got, err)
	}
}

func TestParentContext_LabelsAloneAreNotZeroAndAreCloned(t *testing.T) {
	pc := &ParentContext{Labels: map[string]string{"project": "p1"}}
	if pc.IsZero() {
		t.Error("a context with labels only reads as empty, so it would not be stored")
	}
	pc.Clone().Labels["project"] = "p2"
	if pc.Labels["project"] != "p1" {
		t.Error("a clone shares its labels with the original")
	}
}
