package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// fakeStream serves a canned SSE script as one streamGenerateContent
// response. Asserts the x-goog-api-key header lands and that the
// model name is in the URL path (Gemini reads it from there, not
// from the body).
func fakeStream(t *testing.T, frames []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "test-key" {
			t.Errorf("x-goog-api-key = %q, want test-key", got)
		}
		// URL shape: /v1beta/models/{model}:streamGenerateContent
		if !strings.Contains(r.URL.Path, ":streamGenerateContent") {
			t.Errorf("path = %q, want suffix :streamGenerateContent", r.URL.Path)
		}
		if r.URL.Query().Get("alt") != "sse" {
			t.Errorf("query alt = %q, want sse", r.URL.Query().Get("alt"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for _, f := range frames {
			fmt.Fprint(w, f)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}))
}

func TestStreamTextThenStop(t *testing.T) {
	frames := []string{
		`data: {"candidates":[{"content":{"parts":[{"text":"hello "}],"role":"model"}}]}` + "\n\n",
		`data: {"candidates":[{"content":{"parts":[{"text":"world"}],"role":"model"}}]}` + "\n\n",
		`data: {"candidates":[{"content":{"parts":[],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":42,"candidatesTokenCount":7,"totalTokenCount":49},"modelVersion":"gemini-2.0-flash-001"}` + "\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()

	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "gemini-2.0-flash",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}

	var text strings.Builder
	var done providers.Event
	for ev := range ch {
		switch ev.Type {
		case providers.EventText:
			text.WriteString(ev.Text)
		case providers.EventDone:
			done = ev
		case providers.EventError:
			t.Fatalf("unexpected error: %s", ev.Error)
		}
	}
	if text.String() != "hello world" {
		t.Errorf("text = %q, want hello world", text.String())
	}
	if done.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn (mapped from STOP)", done.StopReason)
	}
	if done.Usage == nil || done.Usage.InputTokens != 42 || done.Usage.OutputTokens != 7 {
		t.Errorf("usage = %+v", done.Usage)
	}
	// modelVersion from chunk envelope MUST land on Usage.Model so
	// downstream cost rollups can attribute. Same regression class
	// as the v0.6.0 OpenAI driver fix.
	if done.Usage.Model != "gemini-2.0-flash-001" {
		t.Errorf("Usage.Model = %q, want gemini-2.0-flash-001 (modelVersion from chunk)", done.Usage.Model)
	}
}

func TestStreamFunctionCall(t *testing.T) {
	frames := []string{
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"get_weather","args":{"city":"Berlin"}}}],"role":"model"}}]}` + "\n\n",
		`data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10}}` + "\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()

	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, _ := d.Call(context.Background(), providers.Request{
		Model: "gemini-2.0-flash",
		Tools: []providers.ToolSpec{
			{Name: "get_weather", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "weather"}}}},
	})

	var toolCall *providers.ToolUse
	var stop string
	for ev := range ch {
		if ev.Type == providers.EventToolCall {
			toolCall = ev.ToolUse
		}
		if ev.Type == providers.EventDone {
			stop = ev.StopReason
		}
	}
	if toolCall == nil {
		t.Fatal("no tool_call emitted")
	}
	if toolCall.Name != "get_weather" {
		t.Errorf("Name = %q, want get_weather", toolCall.Name)
	}
	var args map[string]any
	if err := json.Unmarshal(toolCall.Input, &args); err != nil {
		t.Fatalf("Input not JSON: %v (raw %s)", err, toolCall.Input)
	}
	if args["city"] != "Berlin" {
		t.Errorf("args = %v, want city=Berlin", args)
	}
	// finishReason was STOP, but pending function calls force the
	// stop_reason remap to tool_use so the loop iterates.
	if stop != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use (function call must override STOP)", stop)
	}
}

// TestRequestShape pins the wire body against Gemini's expected
// schema: contents (with role="model" not "assistant"),
// systemInstruction, tools.functionDeclarations, generationConfig.
// The model name must NOT appear in the body — Gemini reads it from
// the URL path. A regression that smuggled the model into the body
// would make the request 4xx on every Vertex AI gateway.
func TestRequestShape(t *testing.T) {
	captured := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	temp := 0.5
	ch, _ := d.Call(context.Background(), providers.Request{
		Model:       "gemini-2.5-flash",
		Temperature: &temp,
		MaxTokens:   8192,
		Effort:      "high",
		System:      []providers.ContentBlock{{Type: "text", Text: "you are concise"}},
		Tools: []providers.ToolSpec{
			{Name: "calc", Description: "do math", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: []providers.Message{
			{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}},
			{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "hello"}}},
		},
	})
	for range ch {
	}

	body := <-captured
	var w wireRequest
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("body not JSON: %v (raw %s)", err, body)
	}
	// No "model" field in the body.
	if bytes.Contains(body, []byte(`"model":`)) {
		t.Errorf("body carries a model field — Gemini expects model in the URL only:\n%s", body)
	}
	// systemInstruction populated.
	if w.SystemInstruction == nil || len(w.SystemInstruction.Parts) == 0 || w.SystemInstruction.Parts[0].Text != "you are concise" {
		t.Errorf("systemInstruction = %+v, want one text part", w.SystemInstruction)
	}
	// Roles translated: assistant → model.
	if len(w.Contents) != 2 {
		t.Fatalf("contents = %d entries, want 2", len(w.Contents))
	}
	if w.Contents[0].Role != "user" || w.Contents[1].Role != "model" {
		t.Errorf("roles = [%q, %q], want [user, model] (assistant → model translation)", w.Contents[0].Role, w.Contents[1].Role)
	}
	// Tools wrapped in functionDeclarations.
	if len(w.Tools) != 1 || len(w.Tools[0].FunctionDeclarations) != 1 || w.Tools[0].FunctionDeclarations[0].Name != "calc" {
		t.Errorf("tools = %+v, want one functionDeclaration name=calc", w.Tools)
	}
	// generationConfig with thinkingBudget=8192-1024=7168 (effort=high
	// clamped to maxTokens-1024 since 8192 == maxTokens).
	if w.GenerationConfig == nil {
		t.Fatal("generationConfig missing")
	}
	if w.GenerationConfig.ThinkingConfig == nil {
		t.Fatal("thinkingConfig missing for effort=high")
	}
	if got := w.GenerationConfig.ThinkingConfig.ThinkingBudget; got == nil || *got != 7168 {
		t.Errorf("thinkingBudget = %v, want 7168 (clamped from 8192 against maxTokens=8192)", got)
	}
}

// A zero thinking budget is refused by part of the Gemini 3 line with a bare
// 400 "Request contains an invalid argument" (measured: gemini-3.5-flash-lite
// refuses it, gemini-3.8-flash accepts it). An `effort: low` agent sends one,
// and so does any effort whose max_tokens leaves no room for a budget, so a
// fallback onto flash-lite failed the run it was meant to rescue. On Gemini 3
// the driver sends thinkingLevel "low" in its place, and never both fields.
func TestThinkingConfig_Gemini3SendsALevelInPlaceOfAZeroBudget(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		effort     string
		maxTokens  int
		wantLevel  string
		wantBudget int // -1 = the field must be absent
	}{
		{"3.x flash-lite, effort low", "gemini-3.5-flash-lite", "low", 0, "low", -1},
		{"3.x flash, effort low", "gemini-3.8-flash", "low", 0, "low", -1},
		{"3.x, medium clamped to zero by a small max_tokens", "gemini-3.5-flash-lite", "medium", 256, "low", -1},
		{"3.x, high clamped to zero by a small max_tokens", "gemini-3.1-pro-preview", "high", 256, "low", -1},
		{"3.x, medium keeps its budget", "gemini-3.5-flash-lite", "medium", 0, "", 2048},
		{"3.x, high keeps its budget", "gemini-3.8-flash", "high", 0, "", 8192},
		{"2.5 still turns thinking off with a zero budget", "gemini-2.5-flash", "low", 0, "", 0},
		{"model name case does not matter", "Gemini-3.5-Flash-Lite", "low", 0, "low", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := buildRequestBody(providers.Request{
				Model:     tc.model,
				Effort:    tc.effort,
				MaxTokens: tc.maxTokens,
				Messages: []providers.Message{{Role: "user",
					Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
			})
			if err != nil {
				t.Fatalf("buildRequestBody: %v", err)
			}
			var w struct {
				GenerationConfig struct {
					ThinkingConfig map[string]json.RawMessage `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			if err := json.Unmarshal(body, &w); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			tcfg := w.GenerationConfig.ThinkingConfig
			level, hasLevel := tcfg["thinkingLevel"]
			budget, hasBudget := tcfg["thinkingBudget"]
			if tc.wantLevel != "" {
				if !hasLevel || string(level) != `"`+tc.wantLevel+`"` {
					t.Errorf("thinkingLevel = %s, want %q; body: %s", level, tc.wantLevel, body)
				}
			} else if hasLevel {
				t.Errorf("thinkingLevel = %s, want it absent; body: %s", level, body)
			}
			if tc.wantBudget < 0 {
				if hasBudget {
					t.Errorf("thinkingBudget = %s sent beside a level — the API refuses both; body: %s", budget, body)
				}
			} else if !hasBudget || string(budget) != strconv.Itoa(tc.wantBudget) {
				t.Errorf("thinkingBudget = %s, want %d; body: %s", budget, tc.wantBudget, body)
			}
		})
	}
}

// TestEffortBudget pins the effort → thinkingBudget translation.
// Mirrors the same effort vocabulary the loop uses for Anthropic so
// operator semantics stay consistent across providers.
func TestEffortBudget(t *testing.T) {
	cases := []struct {
		effort    string
		maxTokens int
		want      int
	}{
		{"", 0, -1},
		{"low", 0, 0},
		{"medium", 0, 2048},
		{"high", 0, 8192},
		{"high", 16384, 8192},
		{"high", 8192, 7168}, // clamps to maxTokens-1024
		{"high", 1500, 0},    // would clamp below 1024 → drop
		{"medium", 4096, 2048},
		{"medium", 1024, 768}, // clamps to maxTokens-256
		{"medium", 256, 0},    // budget would be 0 after clamp
		{"unknown", 0, -1},
	}
	for _, tc := range cases {
		got := geminiEffortBudget(tc.effort, tc.maxTokens)
		if got != tc.want {
			t.Errorf("geminiEffortBudget(%q, %d) = %d, want %d", tc.effort, tc.maxTokens, got, tc.want)
		}
	}
}

// A result rebuilt from a stored transcript, or sent by a gateway client,
// carries its call's id and no tool name. Gemini needs the name.
func TestFunctionResponse_TakesItsNameFromTheCall(t *testing.T) {
	call := func(id, name string) providers.ContentBlock {
		return providers.ContentBlock{Type: "tool_use", ToolUseID: id, ToolName: name, ToolInput: json.RawMessage(`{}`)}
	}
	result := func(id, name string) providers.ContentBlock {
		return providers.ContentBlock{Type: "tool_result", ToolUseID: id, ToolName: name, Text: "ok"}
	}
	body, err := buildRequestBody(providers.Request{Model: "gemini-2.5-flash", Messages: []providers.Message{
		{Role: "assistant", Content: []providers.ContentBlock{call("a", "Read"), call("b", "Grep")}},
		{Role: "user", Content: []providers.ContentBlock{result("b", ""), result("a", "")}},
		{Role: "assistant", Content: []providers.ContentBlock{call("a", "Write")}}, // an id used again
		{Role: "user", Content: []providers.ContentBlock{result("a", "")}},
		{Role: "user", Content: []providers.ContentBlock{result("a", "Own")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var w wireRequest
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range w.Contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil {
				got = append(got, p.FunctionResponse.Name)
			}
		}
	}
	if want := []string{"Grep", "Read", "Write", "Own"}; !slices.Equal(got, want) {
		t.Errorf("functionResponse names = %q, want %q", got, want)
	}
}

// TestFunctionResponseRoundtrip pins that a tool_result content
// block translates to a functionResponse part with the loomcycle
// text wrapped under {"content": "..."}. Required by Gemini's
// schema — bare strings aren't accepted in functionResponse.response.
func TestFunctionResponseRoundtrip(t *testing.T) {
	body, err := buildRequestBody(providers.Request{
		Model: "gemini-2.0-flash",
		Messages: []providers.Message{
			{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "do it"}}},
			{Role: "assistant", Content: []providers.ContentBlock{
				{Type: "tool_use", ToolName: "get_weather", ToolUseID: "x", ToolInput: json.RawMessage(`{"city":"Berlin"}`)},
			}},
			{Role: "user", Content: []providers.ContentBlock{
				{Type: "tool_result", ToolName: "get_weather", ToolUseID: "x", Text: "sunny, 22°C"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("buildRequestBody: %v", err)
	}
	var w wireRequest
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if len(w.Contents) != 3 {
		t.Fatalf("contents = %d, want 3", len(w.Contents))
	}
	// 3rd message: user role (loomcycle role) carrying a
	// functionResponse part. Gemini interprets it correctly because
	// of the part shape; role stays "user" on the wire.
	last := w.Contents[2]
	if len(last.Parts) != 1 || last.Parts[0].FunctionResponse == nil {
		t.Fatalf("third content lacks functionResponse: %+v", last)
	}
	fr := last.Parts[0].FunctionResponse
	if fr.Name != "get_weather" {
		t.Errorf("functionResponse.name = %q, want get_weather", fr.Name)
	}
	var resp map[string]string
	if err := json.Unmarshal(fr.Response, &resp); err != nil {
		t.Fatalf("functionResponse.response not JSON: %v (raw %s)", err, fr.Response)
	}
	if resp["content"] != "sunny, 22°C" {
		t.Errorf("functionResponse.response.content = %q, want sunny, 22°C", resp["content"])
	}
}

// --- probe / list models ---

func TestListModels_StripsModelsPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("path = %q, want /models", r.URL.Path)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "test-key" {
			t.Errorf("x-goog-api-key = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"models": [
				{"name":"models/gemini-2.5-flash"},
				{"name":"models/gemini-2.0-flash"},
				{"name":"models/gemini-1.5-pro-001"}
			]
		}`))
	}))
	defer srv.Close()

	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	models, err := d.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := []string{"gemini-2.5-flash", "gemini-2.0-flash", "gemini-1.5-pro-001"}
	if len(models) != len(want) {
		t.Fatalf("got %d models, want %d (got %v)", len(models), len(want), models)
	}
	for i, m := range models {
		if m != want[i] {
			t.Errorf("models[%d] = %q, want %q", i, m, want[i])
		}
	}
}

func TestProbe_PropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"API key invalid"}}`))
	}))
	defer srv.Close()

	d := New("bad-key", srv.URL, streamhttp.Options{}, nil)
	if err := d.Probe(context.Background()); err == nil {
		t.Fatal("Probe with 401 didn't surface an error")
	}
}

// doublingRefs is a schema whose 40 definitions each refer twice to the next:
// small to send, 2^40 schemas once inlined.
func doublingRefs() string {
	var b strings.Builder
	for i := range 40 {
		fmt.Fprintf(&b, `"D%d":{"type":"object","properties":{"a":{"$ref":"#/$defs/D%d"},"b":{"$ref":"#/$defs/D%d"}}},`, i, i+1, i+1)
	}
	return `{"type":"object","properties":{"x":{"$ref":"#/$defs/D0"}},"$defs":{` + b.String() + `"D40":{"type":"object"}}}`
}

// wideRefs refers 50,000 times to one definition of 100,000 values, which is
// copied each time though nothing of it is used.
func wideRefs() string {
	wide := `"w":[` + strings.Repeat(`0,`, 100_000) + `0]`
	refs := strings.Repeat(`{"$ref":"#/$defs/W"},`, 50_000)
	return `{"type":"object","anyOf":[` + refs + `{}],"$defs":{"W":{"$ref":"#/$defs/None",` + wide + `}}}`
}

// longRefs refers 10,000 times to one definition with a text of 20 KB: 200 MB
// once inlined.
func longRefs() string {
	var b strings.Builder
	for i := range 10_000 {
		fmt.Fprintf(&b, `"p%d":{"$ref":"#/$defs/L"},`, i)
	}
	return `{"type":"object","properties":{` + b.String() + `"q":{}},"$defs":{"L":{"type":"string","description":"` + strings.Repeat("x", 20_000) + `"}}}`
}

// Gemini's function_declarations.parameters is a subset of OpenAPI: a JSON
// Schema keyword outside it is a 400 INVALID_ARGUMENT for the whole call, where
// every other provider accepts it silently.
func TestSanitizeGeminiSchema_RewritesWhatGeminiRefuses(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"unsupported keywords go at every depth, the rest stays",
			`{"type":"object","properties":{"op":{"type":"string","enum":["get","set"]},"value":{"type":"object","additionalProperties":false}},
			  "required":["op"],"additionalProperties":false,"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"channel-input"}`,
			`{"properties":{"op":{"enum":["get","set"],"type":"string"},"value":{"type":"object"}},"required":["op"],"type":"object"}`},
		// The shape zod-to-json-schema writes.
		{"a $ref is inlined at each place that uses it",
			`{"type":"object","properties":{"primary":{"$ref":"#/$defs/Address"},"billing":{"$ref":"#/$defs/Address"}},
			  "$defs":{"Address":{"type":"object","properties":{"street":{"type":"string"}},"required":["street"]}}}`,
			`{"properties":{"billing":{"properties":{"street":{"type":"string"}},"required":["street"],"type":"object"},` +
				`"primary":{"properties":{"street":{"type":"string"}},"required":["street"],"type":"object"}},"type":"object"}`},
		{"older drafts say definitions for $defs",
			`{"type":"object","properties":{"x":{"$ref":"#/definitions/Inner"}},"definitions":{"Inner":{"type":"object","properties":{"v":{"type":"string"}}}}}`,
			`{"properties":{"x":{"properties":{"v":{"type":"string"}},"type":"object"}},"type":"object"}`},
		{"a type that contains itself is inlined once, then any value",
			`{"type":"object","properties":{"node":{"$ref":"#/$defs/Tree"}},
			  "$defs":{"Tree":{"type":"object","properties":{"value":{"type":"string"},"child":{"$ref":"#/$defs/Tree"}}}}}`,
			`{"properties":{"node":{"properties":{"child":{},"value":{"type":"string"}},"type":"object"}},"type":"object"}`},
		{"a $ref to nothing is any value",
			`{"type":"object","properties":{"x":{"$ref":"#/$defs/Missing"}}}`,
			`{"properties":{"x":{}},"type":"object"}`},
		// Every variant past the first was lost once, so a tool built from a
		// discriminated union could be called in one way only.
		{"oneOf becomes the union of its variants",
			`{"type":"object","properties":{"action":{"oneOf":[
			  {"type":"object","properties":{"kind":{"type":"string"},"name":{"type":"string"}},"required":["kind","name"]},
			  {"type":"object","properties":{"kind":{"type":"string"},"id":{"type":"string"}},"required":["kind","id"]}]}}}`,
			`{"properties":{"action":{"properties":{"id":{"type":"string"},"kind":{"type":"string"},"name":{"type":"string"}},"required":["kind"],"type":"object"}},"type":"object"}`},
		// The first variant's value was the only one kept once, which told the
		// model that the other variants do not exist.
		{"a discriminator with const offers every variant's value",
			`{"anyOf":[
			  {"type":"object","properties":{"kind":{"type":"string","const":"create"},"name":{"type":"string"}},"required":["kind","name"]},
			  {"type":"object","properties":{"kind":{"type":"string","const":"delete"},"id":{"type":"string"}},"required":["kind","id"]}]}`,
			`{"properties":{"id":{"type":"string"},"kind":{"enum":["create","delete"],"type":"string"},"name":{"type":"string"}},"required":["kind"],"type":"object"}`},
		{"a discriminator with enum too, and a value two variants share is listed once",
			`{"oneOf":[
			  {"type":"object","properties":{"kind":{"type":"string","enum":["create","copy"]}},"required":["kind"]},
			  {"type":"object","properties":{"kind":{"type":"string","enum":["copy","delete"]}},"required":["kind"]},
			  {"type":"object","properties":{"kind":{"type":"string","const":"purge"}},"required":["kind"]}]}`,
			`{"properties":{"kind":{"enum":["create","copy","delete","purge"],"type":"string"}},"required":["kind"],"type":"object"}`},
		// Gemini takes an enum on a string only.
		{"a merged enum says it is of strings",
			`{"anyOf":[{"type":"object","properties":{"kind":{"const":"a"}}},{"type":"object","properties":{"kind":{"const":"b"}}}]}`,
			`{"properties":{"kind":{"enum":["a","b"],"type":"string"}},"type":"object"}`},
		{"a merged enum of other values is left out",
			`{"anyOf":[{"type":"object","properties":{"ok":{"type":"boolean","const":true}}},{"type":"object","properties":{"ok":{"type":"boolean","const":false}}}]}`,
			`{"properties":{"ok":{"type":"boolean"}},"type":"object"}`},
		{"a union of literals keeps them all",
			`{"type":"object","properties":{"mode":{"anyOf":[{"type":"string","const":"fast"},{"type":"string","const":"slow"}]}}}`,
			`{"properties":{"mode":{"enum":["fast","slow"],"type":"string"}},"type":"object"}`},
		{"a property one variant leaves open is open",
			`{"anyOf":[{"type":"object","properties":{"kind":{"type":"string","const":"a"}}},{"type":"object","properties":{"kind":{"type":"string"}}},{"type":"object","properties":{"kind":{"type":"string","const":"c"}}}]}`,
			`{"properties":{"kind":{"type":"string"}},"type":"object"}`},
		{"a property of two types keeps the first",
			`{"anyOf":[{"type":"object","properties":{"v":{"type":"string","enum":["a"]}}},{"type":"object","properties":{"v":{"type":"number","enum":[1]}}}]}`,
			`{"properties":{"v":{"enum":["a"],"type":"string"}},"type":"object"}`},
		{"what the schema around a union requires stays required",
			`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"anyOf":[{"properties":{"a":{"type":"string"}},"required":["a"]},{"properties":{"b":{"type":"string"}},"required":["b"]}]}`,
			`{"properties":{"a":{"type":"string"},"b":{"type":"string"},"id":{"type":"string"}},"required":["id"],"type":"object"}`},
		{"a variant of the surrounding type is used though one of another type comes first",
			`{"type":"object","oneOf":[{"type":"array","items":{"type":"string"}},{"type":"object","properties":{"f":{"type":"string"}},"required":["f"]}]}`,
			`{"properties":{"f":{"type":"string"}},"required":["f"],"type":"object"}`},
		{"anyOf too",
			`{"type":"object","properties":{"u":{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"b":{"type":"number"}}}]}}}`,
			`{"properties":{"u":{"properties":{"a":{"type":"string"},"b":{"type":"number"}},"type":"object"}},"type":"object"}`},
		{"allOf merges into the schema that holds it",
			`{"type":"object","allOf":[{"properties":{"a":{"type":"string"}},"required":["a"]},{"properties":{"b":{"type":"number"}},"required":["b"]}]}`,
			`{"properties":{"a":{"type":"string"},"b":{"type":"number"}},"required":["a","b"],"type":"object"}`},
		{"a property two parts of allOf declare keeps the first",
			`{"type":"object","allOf":[{"properties":{"k":{"type":"string","enum":["a"]}},"required":["k"]},{"properties":{"k":{"type":"string","enum":["a","b"]}}}]}`,
			`{"properties":{"k":{"enum":["a"],"type":"string"}},"required":["k"],"type":"object"}`},
		// An object with "items" is malformed, and a 400 again.
		{"a variant of another type adds none of its structure",
			`{"oneOf":[{"type":"object","properties":{"f":{"type":"string"}},"required":["f"]},{"type":"array","items":{"type":"string"}}]}`,
			`{"properties":{"f":{"type":"string"}},"required":["f"],"type":"object"}`},
		// Gemini's Schema has no const, and its enum is of strings only.
		{"a string const is an enum of one value, at every depth",
			`{"type":"object","properties":{"v":{"const":"1"},"list":{"type":"array","items":{"type":"string","const":"x"}}}}`,
			`{"properties":{"list":{"items":{"enum":["x"],"type":"string"},"type":"array"},"v":{"enum":["1"],"type":"string"}},"type":"object"}`},
		{"a const or enum of other values leaves the type",
			`{"type":"object","properties":{"ok":{"type":"boolean","const":true},"n":{"type":"integer","enum":[1,2]}}}`,
			`{"properties":{"n":{"type":"integer"},"ok":{"type":"boolean"}},"type":"object"}`},
		{"a property named const, and a default that holds one, are not the keyword",
			`{"type":"object","properties":{"const":{"type":"string"},"o":{"type":"object","default":{"const":1}}}}`,
			`{"properties":{"const":{"type":"string"},"o":{"default":{"const":1},"type":"object"}},"type":"object"}`},
		{"an object the variants declare with other fields has the fields of all",
			`{"anyOf":[
			  {"type":"object","properties":{"p":{"type":"object","properties":{"ok":{"type":"boolean","const":true},"a":{"type":"string"}},"required":["ok","a"]}}},
			  {"type":"object","properties":{"p":{"type":"object","properties":{"ok":{"type":"boolean","const":false},"b":{"type":"string"}},"required":["ok","b"]}}}]}`,
			`{"properties":{"p":{"properties":{"a":{"type":"string"},"b":{"type":"string"},"ok":{"type":"boolean"}},"required":["ok"],"type":"object"}},"type":"object"}`},
		// A tenant's MCP server could hold the runtime with one tool otherwise.
		{"what grows without end when inlined passes as it is", doublingRefs(), doublingRefs()},
		{"so does a wide definition used many times", wideRefs(), wideRefs()},
		{"so does a long text used many times", longRefs(), longRefs()},
		// Gemini then answers with a clear 400; the driver does not hide it.
		{"what is not JSON passes as it is", `not json`, `not json`},
		{"so does an empty schema", ``, ``},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := string(sanitizeGeminiSchema(json.RawMessage(c.in))); got != c.want {
				t.Errorf("got  %.2000s\nwant %.2000s", got, c.want)
			}
		})
	}
}

// TestSanitizeGeminiSchema_RealisticMcpSchema — regression
// fixture mirroring a real jobs-search-agent MCP tool input
// schema (Zod's discriminatedUnion → JSON-Schema oneOf+$ref;
// nested objects with their own $defs; additionalProperties at
// multiple levels). Without the v0.8.x sanitizer, Gemini's
// function-calling API rejects this with `400 INVALID_ARGUMENT`
// at deeply nested paths
// (tools[0].function_declarations[*].parameters.properties[*].value...).
// The post-sanitize output must contain NO `$ref` / `$defs` /
// `oneOf` / `additionalProperties` and remain valid JSON.
func TestSanitizeGeminiSchema_RealisticMcpSchema(t *testing.T) {
	in := json.RawMessage(`{
		"$schema":"http://json-schema.org/draft-07/schema#",
		"type":"object",
		"additionalProperties":false,
		"properties":{
			"applicationId":{"type":"string"},
			"patch":{
				"type":"object",
				"additionalProperties":false,
				"properties":{
					"status":{"$ref":"#/$defs/Status"},
					"answers":{
						"type":"array",
						"items":{"$ref":"#/$defs/Answer"}
					},
					"feedback":{
						"oneOf":[
							{"$ref":"#/$defs/PositiveFeedback"},
							{"$ref":"#/$defs/NegativeFeedback"}
						]
					}
				}
			}
		},
		"required":["applicationId","patch"],
		"$defs":{
			"Status":{
				"type":"string",
				"enum":["draft","submitted","won","lost"]
			},
			"Answer":{
				"type":"object",
				"additionalProperties":false,
				"properties":{
					"questionId":{"type":"string"},
					"value":{"type":"string"}
				},
				"required":["questionId","value"]
			},
			"PositiveFeedback":{
				"type":"object",
				"additionalProperties":false,
				"properties":{
					"kind":{"type":"string","enum":["positive"]},
					"highlights":{"type":"array","items":{"type":"string"}}
				},
				"required":["kind"]
			},
			"NegativeFeedback":{
				"type":"object",
				"additionalProperties":false,
				"properties":{
					"kind":{"type":"string","enum":["negative"]},
					"concerns":{"type":"array","items":{"type":"string"}}
				},
				"required":["kind"]
			}
		}
	}`)
	got := sanitizeGeminiSchema(in)
	gotStr := string(got)

	for _, banned := range []string{"$ref", "$defs", "definitions", "oneOf", "anyOf", "allOf", "additionalProperties", "$schema", "$id"} {
		if strings.Contains(gotStr, banned) {
			t.Errorf("banned key %q leaked into Gemini-bound schema: %s", banned, gotStr)
		}
	}
	// Output must still be valid JSON.
	var roundtrip any
	if err := json.Unmarshal(got, &roundtrip); err != nil {
		t.Fatalf("output not valid JSON: %v\nraw: %s", err, gotStr)
	}
	// And it must still describe the surface — `applicationId`
	// is the load-bearing field for the tool call to make sense.
	if !strings.Contains(gotStr, `"applicationId"`) {
		t.Errorf("applicationId lost from sanitized schema: %s", gotStr)
	}
	// Both discriminated-union variants merge: PositiveFeedback's
	// `highlights` AND NegativeFeedback's `concerns` survive.
	// (Pre-fix this test would have caught the first-variant-wins
	// regression — second variant's payload was dropped entirely.)
	if !strings.Contains(gotStr, `"highlights"`) {
		t.Errorf("PositiveFeedback.highlights missing — first oneOf variant dropped: %s", gotStr)
	}
	if !strings.Contains(gotStr, `"concerns"`) {
		t.Errorf("NegativeFeedback.concerns missing — second oneOf variant dropped (discriminated-union footgun): %s", gotStr)
	}
}
