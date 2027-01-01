package teamgraph

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
)

// Bounds on the arrangement a layout names. They keep a presentation field
// small; they say nothing about which arrangements exist.
const (
	MaxLayoutOptions          = 8
	MaxLayoutOptionValueBytes = 64
)

var layoutName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// validateLayout checks the form of `layout.pattern` and `layout.options`.
// Which names mean anything is the client's business, so an unknown one is
// accepted and kept.
func validateLayout(out *issues, l *Layout) {
	if l == nil {
		return
	}
	if l.Pattern != "" && !layoutName.MatchString(l.Pattern) {
		out.top("layout.pattern", "team definition: layout.pattern must match %s", layoutName)
	}
	if len(l.Options) == 0 {
		return
	}
	if l.Pattern == "" {
		out.top("layout.options", "team definition: layout.options needs layout.pattern, the arrangement they are for")
	}
	if len(l.Options) > MaxLayoutOptions {
		out.top("layout.options", "team definition: layout.options has %d entries, at most %d", len(l.Options), MaxLayoutOptions)
	}
	for _, name := range slices.Sorted(maps.Keys(l.Options)) {
		at := PathKey("layout.options", name)
		if !layoutName.MatchString(name) {
			out.top(at, "team definition: layout option name %q must match %s", name, layoutName)
		}
		if !layoutScalar(l.Options[name]) {
			out.top(at, "team definition: layout option %q must be a number, true, false or a text, at most %d bytes", name, MaxLayoutOptionValueBytes)
		}
	}
}

// layoutScalar reports whether raw is a number, a boolean or a text within the
// bound. An object, a list and null are not.
func layoutScalar(raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch v := v.(type) {
	case string:
		return len(v) <= MaxLayoutOptionValueBytes
	case float64, bool:
		return len(raw) <= MaxLayoutOptionValueBytes
	}
	return false
}
