package builtin

import (
	"strings"
	"testing"
)

// image_results set at create reaches the stored body, the registry a call
// reads and a fork that does not restate it. It is content; inbox spelled out
// is the content of leaving it out, and any other value is refused.
func TestMCPServerDefTool_ImageResultsRoundTrips(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	createDefFor(t, tool, ctx, "canvas", `{`+brURL+`}`)
	same := execDef(t, tool, ctx, `{"op":"create","name":"canvas","discover":false,"overlay":{`+brURL+`,"image_results":"inbox"}}`)
	if decodeResult(t, same.Text)["deduplicated"] != true {
		t.Errorf("the default spelled out is a new version: %s", same.Text)
	}
	for _, overlay := range []string{`{"image_results":"model"}`, `{"description":"moved"}`} {
		res := execDef(t, tool, ctx, `{"op":"fork","name":"canvas","promote":true,"discover":false,"overlay":`+overlay+`}`)
		if res.IsError || decodeResult(t, res.Text)["deduplicated"] == true {
			t.Fatalf("fork %s: %s", overlay, res.Text)
		}
	}
	if got := storedOverlay(t, tool, "", "canvas").ImageResults; got != "model" {
		t.Errorf("stored = %q", got)
	}
	if spec, ok := tool.Registry.Get("", "canvas"); !ok || spec.ImageResults != "model" {
		t.Errorf("registry = %+v, %v", spec, ok)
	}
	res := execDef(t, tool, ctx, `{"op":"create","name":"bad","discover":false,"overlay":{`+brURL+`,"image_results":"both"}}`)
	if !res.IsError || !strings.Contains(res.Text, "image_results") {
		t.Errorf("an unknown value: %s", res.Text)
	}
}
