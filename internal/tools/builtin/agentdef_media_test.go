package builtin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// TestAgentDef_MediaBlock — the per-agent media block round-trips through
// create, fork and the lookup read path, is replaced whole by a fork that sets
// it, and may only narrow what the operator offers.
func TestAgentDef_MediaBlock(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	noMoney := 0.0
	tool.Cfg.Media = (&config.MediaConfig{
		Defaults:      map[string]string{"picture": "photo"},
		MaxCostPerRun: &noMoney,
		Profiles:      map[string]config.MediaProfile{"photo": {Makes: "picture"}, "draft": {Makes: "picture"}},
	}).Resolved()

	got := storedRouting(t, tool, ctx, `{"op":"create","name":"artist","overlay":{"tier":"middle","system_prompt":"s","media":{"profiles":["photo","draft"],"max_pictures_per_run":3}}}`)
	if want := (&config.AgentMedia{Profiles: []string{"photo", "draft"}, MaxPicturesPerRun: 3}); !reflect.DeepEqual(got.Media, want) {
		t.Fatalf("stored media = %+v, want %+v", got.Media, want)
	}
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"artist","overlay":{"media":{"max_pictures_per_run":2}}}`))
	if deduped, _ := decodeResult(t, res.Text)["deduped"].(bool); res.IsError || deduped {
		t.Fatalf("a fork that changes only media did not mint a version: %s", res.Text)
	}
	got = storedRouting(t, tool, ctx, `{"op":"fork","name":"artist","overlay":{"media":{"profiles":["draft"]}}}`)
	if want := (&config.AgentMedia{Profiles: []string{"draft"}}); !reflect.DeepEqual(got.Media, want) {
		t.Errorf("forked media = %+v, want the overlay's block whole", got.Media)
	}

	for overlay, want := range map[string]string{
		`{"profiles":["other"]}`:            "is not one of the operator's profiles",
		`{"max_pictures_per_run":21}`:       "is above the operator's media.max_pictures_per_run (20)",
		`{"max_audio_seconds_per_run":601}`: "is above the operator's media.max_audio_seconds_per_run (600)",
		`{"max_pictures_per_run":-1}`:       "media.max_pictures_per_run must be >= 0",
		`{"defaults":{"sound":"photo"}}`:    "makes picture",
	} {
		for _, op := range []string{
			`{"op":"create","name":"other","overlay":{"tier":"middle","system_prompt":"s","media":` + overlay + `}}`,
			`{"op":"fork","name":"artist","overlay":{"media":` + overlay + `}}`,
		} {
			if res, _ := tool.Execute(ctx, json.RawMessage(op)); !res.IsError || !strings.Contains(res.Text, want) {
				t.Errorf("%s: got %s, want a refusal with %q", op, res.Text, want)
			}
		}
	}
}
