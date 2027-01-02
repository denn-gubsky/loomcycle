package builtin

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// defRowKeys are the keys a stored version carries beside its definition. A
// caller that edits a version and sends it back may send them along; the
// server sets every one itself, so they are ignored rather than refused.
var defRowKeys = map[string]bool{
	"def_id":                   true,
	"version":                  true,
	"parent_def_id":            true,
	"created_at":               true,
	"created_by_agent_id":      true,
	"created_by_run_id":        true,
	"bootstrapped_from_static": true,
	"content_sha256":           true,
	"retired":                  true,
}

// besideOverlay explains, for a key that belongs to the call and not to the
// definition, where it goes. Reached only for a kind whose definition has no
// such field.
var besideOverlay = map[string]string{
	"name":        "; a definition's name is given beside the overlay, not inside it",
	"description": "; a version's description is given beside the overlay, not inside it",
}

// checkOverlayKeys refuses an overlay that would not be read as written: a key
// no field of t takes, a key repeated, or a key matched only by ignoring its
// case. Go's decoder drops the first, lets the last of two win and accepts the
// third, so a misspelt or newer setting became a definition without it, and
// nothing said so. Applied to what an author sends, never to a stored
// definition: a later version may have written it, and it must stay readable.
//
// ignored are top-level keys that are let through without effect: defRowKeys,
// or nil for a kind that refuses those too.
func checkOverlayKeys(overlay json.RawMessage, t reflect.Type, ignored map[string]bool) error {
	for _, is := range teamgraph.KeyIssuesOf(overlay, t) {
		if !ignored[is.Path] {
			return fmt.Errorf("overlay: %s%s", is.Msg, besideOverlay[is.Path])
		}
	}
	return nil
}

// checkAgentOverlayKeys is checkOverlayKeys for an agent. A field a release
// removed is not a field any more, but its refusal names the replacement.
func checkAgentOverlayKeys(overlay json.RawMessage) error {
	if err := config.RefuseRemovedAuthoring(nil, overlay); err != nil {
		return fmt.Errorf("AgentDef tool: %w", err)
	}
	return checkOverlayKeys(overlay, reflect.TypeOf(mergedDef{}), defRowKeys)
}
