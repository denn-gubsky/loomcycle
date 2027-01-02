package openai

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// The hint goes out as it is, to every model: one that does not take it answers
// with a clear 400, where a check here would drop the operator's setting
// silently. No hint sends no field.
func TestEffortTranslation_PassesTheHintThrough(t *testing.T) {
	for _, c := range []struct {
		model, effort string
		want          any
	}{
		{"gpt-5.5", "low", "low"},
		{"gpt-5.5", "medium", "medium"},
		{"gpt-5.5", "high", "high"},
		{"gpt-4o-mini", "high", "high"}, // not a reasoning model
		{"gpt-5.5", "", nil},
	} {
		body, err := buildRequestBody(providers.Request{
			Model:    c.model,
			Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "x"}}}},
			Effort:   c.effort,
		})
		if err != nil {
			t.Fatalf("buildRequestBody: %v", err)
		}
		var w map[string]any
		if err := json.Unmarshal(body, &w); err != nil {
			t.Fatal(err)
		}
		if got, sent := w["reasoning_effort"]; got != c.want || sent != (c.want != nil) {
			t.Errorf("%s with effort %q: reasoning_effort = %v (sent: %v), want %v", c.model, c.effort, got, sent, c.want)
		}
	}
}

func TestCapabilities_SupportsEffortIsTrue(t *testing.T) {
	// Pin the SupportsEffort=true contract so a future Capabilities
	// edit can't quietly flip it to false (which would make the
	// loop log "effort dropped" on every OpenAI run, misleading
	// operators about what the driver actually does).
	d := New("test-key", "", streamhttp.Options{}, nil)
	if !d.Capabilities().SupportsEffort {
		t.Error("OpenAI driver must report SupportsEffort=true")
	}
}
