package runident

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"
)

// Bounds on a team walk's labels. They are small on purpose: labels ride every
// run-state event of every run in the walk, and the Postgres backplane between
// replicas refuses an event over 7800 bytes.
const (
	MaxLabels          = 8
	MaxLabelValueBytes = 128
)

var labelName = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,62}$`)

// ValidateLabel reports what is wrong with one label, or nil. The value is
// never quoted back: it is the caller's text.
func ValidateLabel(name, value string) error {
	if !labelName.MatchString(name) {
		return fmt.Errorf("label name %q must match %s", cutLabelName(name), labelName)
	}
	if value == "" || len(value) > MaxLabelValueBytes {
		return fmt.Errorf("label %s: a value is 1 to %d bytes", name, MaxLabelValueBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("label %s: the value is not valid UTF-8", name)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("label %s: the value holds a character that cannot be printed", name)
		}
	}
	return nil
}

// ValidateLabels checks a whole set, naming the first bad label in name order.
func ValidateLabels(labels map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		if err := ValidateLabel(name, labels[name]); err != nil {
			return err
		}
	}
	if len(labels) > MaxLabels {
		return fmt.Errorf("at most %d labels, got %d", MaxLabels, len(labels))
	}
	return nil
}

// MergeLabels adds a walk's own labels to those it inherits from the walk it
// is started inside. An inherited label may be repeated but not changed: a
// member's request comes from a model, and a model must not move work into
// another project.
func MergeLabels(inherited, own map[string]string) (map[string]string, error) {
	if len(inherited) == 0 && len(own) == 0 {
		return nil, nil
	}
	out := maps.Clone(inherited)
	if out == nil {
		out = make(map[string]string, len(own))
	}
	for _, name := range slices.Sorted(maps.Keys(own)) {
		if was, ok := out[name]; ok && was != own[name] {
			return nil, fmt.Errorf("label %s is set by the walk this run is in and cannot be changed", name)
		}
		out[name] = own[name]
	}
	if err := ValidateLabels(out); err != nil {
		return nil, err
	}
	return out, nil
}

func cutLabelName(s string) string {
	const most = 64
	if len(s) <= most {
		return s
	}
	return s[:most] + "…"
}
