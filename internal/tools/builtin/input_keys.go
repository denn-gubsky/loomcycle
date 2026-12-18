package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/jsonkey"
)

// inputKeys returns the top-level keys of the JSON object raw, each filed under
// jsonkey.Fold of its text, so a lookup by a field's lowercase json name finds
// it however the caller cased it. Nil when raw is not an object.
//
// Why: a tool decodes its input into a struct with encoding/json, which matches
// a key to a field case-insensitively ("Fields" fills `json:"fields"`). A
// presence check on the raw map read case-exactly saw that key as absent, so
// the decoded value and the presence check disagreed: update_chunk answered
// success, bumped the revision and wrote nothing, and a guard keyed on
// presence was skipped for a value the struct did carry.
//
// For presence only: when two spellings of one key are sent, which value is
// kept here is unspecified. Read values from the decoded struct.
func inputKeys(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[jsonkey.Fold(k)] = v
	}
	return out
}
