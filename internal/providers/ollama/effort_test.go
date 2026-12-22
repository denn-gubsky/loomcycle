package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// Ollama maps the agent's effort hint to its top-level `think` flag, which
// turns a reasoning model's thinking trace on/off. These tests pin both the
// capability contract and the effort→think wire translation.

func TestCapabilities_SupportsEffortIsTrue(t *testing.T) {
	// SupportsEffort=true: the loop forwards the effort hint to the driver,
	// which translates it into `think` rather than dropping it.
	d := New("", "", "http://localhost:11434", streamhttp.Options{}, nil)
	caps := d.Capabilities()
	if !caps.SupportsEffort {
		t.Error("Ollama driver must report SupportsEffort=true (effort drives `think`)")
	}
	if !caps.SupportsThinking {
		t.Error("Ollama driver must report SupportsThinking=true")
	}
}

func TestBuildRequestBody_EffortMapsToThink(t *testing.T) {
	d := New("", "", "http://localhost:11434", streamhttp.Options{}, nil)
	req := func(effort string) providers.Request {
		return providers.Request{
			Model:  "qwen3",
			Effort: effort,
			Messages: []providers.Message{
				{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}},
			},
		}
	}

	cases := []struct {
		effort   string
		wantSet  bool // is `think` present on the wire?
		wantBool bool // its value when present
	}{
		{"high", true, true},
		{"medium", true, true},
		{"low", true, false},
		{"", false, false},
	}
	for _, c := range cases {
		// numCtx=0: the unpinned/window-unknown case, where Call omits
		// options.num_ctx. Irrelevant to the effort→think mapping under test.
		body, err := d.buildRequestBody(req(c.effort), 0)
		if err != nil {
			t.Fatalf("effort %q: buildRequestBody: %v", c.effort, err)
		}
		var w struct {
			Think *bool `json:"think"`
		}
		if err := json.Unmarshal(body, &w); err != nil {
			t.Fatalf("effort %q: unmarshal: %v", c.effort, err)
		}
		if c.wantSet {
			if w.Think == nil {
				t.Errorf("effort %q: want think=%v, got omitted", c.effort, c.wantBool)
			} else if *w.Think != c.wantBool {
				t.Errorf("effort %q: want think=%v, got %v", c.effort, c.wantBool, *w.Think)
			}
		} else if w.Think != nil {
			t.Errorf("effort %q: want think omitted, got %v", c.effort, *w.Think)
		}
	}
}

// NoThinking (RFC IS suggestion calls) sends think:false whatever the
// effort, so a thinking model answers instead of spending its token cap on
// a trace.
func TestBuildRequestBody_NoThinkingSendsThinkFalseOverEffort(t *testing.T) {
	d := New("", "", "http://localhost:11434", streamhttp.Options{}, nil)
	for _, effort := range []string{"", "low", "medium", "high"} {
		body, err := d.buildRequestBody(providers.Request{
			Model: "qwen4", Effort: effort, NoThinking: true,
			Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
		}, 0)
		if err != nil {
			t.Fatalf("effort %q: %v", effort, err)
		}
		var w struct {
			Think *bool `json:"think"`
		}
		if err := json.Unmarshal(body, &w); err != nil {
			t.Fatal(err)
		}
		if w.Think == nil || *w.Think {
			t.Errorf("effort %q with NoThinking: think = %v, want false", effort, w.Think)
		}
	}
}

// A model that cannot reason must still answer a NoThinking call. The fake
// server refuses `think` the way Ollama does: only think:true, which it
// answers with "does not support thinking" (measured against Ollama with
// qwen2.5:0.5b on 2026-12-21; think:false was accepted).
func TestCall_NoThinkingOnANonThinkingModelIsNoError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Think *bool `json:"think"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Think != nil && *body.Think {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"\"qwen2.5:0.5b\" does not support thinking"}`)
			return
		}
		_, _ = io.WriteString(w, `{"model":"qwen2.5:0.5b","message":{"role":"assistant","content":"ok"},"done":false}`+"\n")
		_, _ = io.WriteString(w, `{"model":"qwen2.5:0.5b","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":3,"eval_count":1}`+"\n")
	}))
	defer srv.Close()

	d := New("", "", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model: "qwen2.5:0.5b", NoThinking: true,
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for ev := range ch {
		if ev.Type == providers.EventError {
			t.Fatalf("NoThinking on a non-thinking model: error event %q", ev.Text)
		}
		if ev.Type == providers.EventText {
			text += ev.Text
		}
	}
	if text != "ok" {
		t.Errorf("text = %q, want ok", text)
	}
}
