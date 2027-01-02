package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// Local models write a tool call as text instead of Ollama's structured
// tool_calls: qwen3 as JSON from its second turn on, hermes3 and others as a
// `[tool_use: name]` marker. The driver reads such an answer back as the call
// it is, so the loop iterates instead of ending with the call as its "answer".

// calls renders recovered calls as `name{args}`, arguments in canonical JSON.
func calls(t *testing.T, uses []*providers.ToolUse) string {
	t.Helper()
	out := ""
	for _, u := range uses {
		var args map[string]any
		if err := json.Unmarshal(u.Input, &args); err != nil {
			t.Fatalf("%s: the input is not a JSON object: %s (%v)", u.Name, u.Input, err)
		}
		b, _ := json.Marshal(args)
		out += u.Name + string(b)
	}
	return out
}

func TestTryParseToolCallsFromText_Shapes(t *testing.T) {
	const notACall = ""
	for _, tc := range []struct{ name, text, want string }{
		{"a JSON object", `{"name":"foo","arguments":{"x":1}}`, `foo{"x":1}`},
		// The default the structured path uses: a call without input must
		// still dispatch.
		{"no arguments are an empty object", `{"name":"foo"}`, `foo{}`},
		{"qwen3 batches calls in an array", `[{"name":"a","arguments":{"x":1}},{"name":"b","arguments":{"y":2}}]`, `a{"x":1}b{"y":2}`},
		{"one bad entry spoils the array", `[{"name":"a"},{"arguments":{}}]`, notACall},
		{"a markdown fence", "```json\n{\"name\": \"foo\", \"arguments\": {\"x\":1}}\n```", `foo{"x":1}`},
		{"OpenAI's function envelope", `{"type":"function","function":{"name":"foo","arguments":{"x":1}}}`, `foo{"x":1}`},
		// OpenAI's wire form encodes the arguments twice.
		{"arguments as a JSON string", `{"type":"function","function":{"name":"foo","arguments":"{\"x\":1}"}}`, `foo{"x":1}`},
		// qwen3.6 on 2026-08-17 copied the <tool-result …> framing loomcycle
		// puts around results, and wrote its next call inside it.
		{"in a tool_result tag", `<tool_result> {"type": "function", "function": {"name": "WebSearch", "arguments": {"query": "q"}}} </tool_result>`, `WebSearch{"query":"q"}`},
		{"in our own tag, attributes and all", `<tool-result tool="Context" op="tools">{"name":"foo","arguments":{"x":1}}</tool-result>`, `foo{"x":1}`},
		{"a tag does not rescue prose", `<tool_result>the answer is 42</tool_result>`, notACall},

		{"marker, arguments after it", "[tool_use: search_web]\n{\"query\": \"weather\"}", `search_web{"query":"weather"}`},
		{"marker, arguments inside it", `[tool_use: search_web {"query": "weather"}]`, `search_web{"query":"weather"}`},
		{"marker, no arguments", "[tool_use: ping]", `ping{}`},
		{"marker, arguments in both places", "[tool_use: name {\"x\":1}]\n{\"y\":2}", notACall},
		{"marker never closed", `[tool_use: name {"x":1}`, notACall},
		{"marker, a name starting with a digit", "[tool_use: 99name]", notACall},
		{"marker, a name with spaces", "[tool_use: name with spaces]{\"x\":1}", notACall},
		{"marker, a name with dots", "[tool_use: name.with.dots]", notACall},
		{"marker, no name", "[tool_use: ]", notACall},
		{"marker, prose inside it", `[tool_use: name not json]`, notACall},
		{"marker, broken JSON inside it", `[tool_use: name {bad json}]`, notACall},
		{"marker, prose after it", "[tool_use: name]\nplain prose", notACall},

		// An agent's structured answer (a verdict, a score) is not a call.
		{"no name", `{"arguments":{}}`, notACall},
		{"other JSON", `{"verdict":"keep","score":0.8}`, notACall},
		// Only a text that is a call from end to end is one.
		{"a call, then prose", `{"name":"foo","arguments":{}} and then I'll explain`, notACall},
		{"prose about tool_use", "I would call tool_use here, but I'll think first.", notACall},
		{"prose quoting the marker", "Use [tool_use: name] format — placeholder example.", notACall},
		{"nothing", "  ", notACall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := calls(t, tryParseToolCallsFromText(tc.text)); got != tc.want {
				t.Errorf("%s\nparsed as %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// What a whole answer becomes: the calls the loop gets, the text, which is
// always passed on as the model wrote it, and the stop reason, which is
// tool_use whenever there is a call to run, whatever done_reason says.
func TestStream_ToolCallsTextAndStopReason(t *testing.T) {
	const (
		structured = `"content":"","tool_calls":[{"function":{"name":"foo","arguments":{"path":"/x"}}}]`
		asText     = `{"name": "foo", "arguments": {"path": "/x"}}`
	)
	content := func(s string) string { return `"content":` + jsonString(s) }

	for _, tc := range []struct {
		name string
		// the message of each frame; the last frame is the done frame
		messages   []string
		doneReason string
		noTools    bool // the request offers no tools
		want       string
		wantText   string
		wantStop   string
	}{
		{"a call on the last frame", []string{content(""), structured}, "stop", false, `foo{"path":"/x"}`, "", "tool_use"},
		// The stop reason must remember a call from an earlier frame.
		{"a call on an earlier frame", []string{structured, content("")}, "stop", false, `foo{"path":"/x"}`, "", "tool_use"},
		{"a call written as JSON", []string{content(asText), content("")}, "stop", false, `foo{"path":"/x"}`, asText, "tool_use"},
		{"a call written with the marker", []string{content("[tool_use: foo]\n{\"path\":\"/x\"}")}, "stop", false, `foo{"path":"/x"}`, "[tool_use: foo]\n{\"path\":\"/x\"}", "tool_use"},
		// qwen3 may send the call both ways. It is one call.
		{"a call both structured and as text", []string{structured, content(asText)}, "stop", false, `foo{"path":"/x"}`, asText, "tool_use"},
		// An agent without tools (a filter, a judge) answers in JSON, and its
		// answer must not be taken for a call.
		{"JSON from an agent without tools", []string{content(asText)}, "stop", true, "", asText, "end_turn"},
		{"prose", []string{content("Here is your answer: 42.")}, "stop", false, "", "Here is your answer: 42.", "end_turn"},
		{"prose cut at the token limit", []string{content("truncated…")}, "length", false, "", "truncated…", "max_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames []string
			for i, m := range tc.messages {
				end := `"done":false`
				if i == len(tc.messages)-1 {
					end = fmt.Sprintf(`"done":true,"done_reason":%q`, tc.doneReason)
				}
				frames = append(frames, fmt.Sprintf(`{"model":"m","message":{"role":"assistant",%s},%s}`+"\n", m, end))
			}
			srv := fakeStream(t, frames)
			defer srv.Close()
			req := providers.Request{Model: "m", Tools: []providers.ToolSpec{{Name: "foo", InputSchema: json.RawMessage(`{}`)}}}
			if tc.noTools {
				req.Tools = nil
			}
			ch, err := New("", "", srv.URL, streamhttp.Options{}, nil).Call(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var uses []*providers.ToolUse
			var text, stop string
			for ev := range ch {
				switch ev.Type {
				case providers.EventText:
					text += ev.Text
				case providers.EventToolCall:
					uses = append(uses, ev.ToolUse)
				case providers.EventDone:
					stop = ev.StopReason
				}
			}
			if got := calls(t, uses); got != tc.want || text != tc.wantText || stop != tc.wantStop {
				t.Errorf("calls %q, text %q, stop %q\nwant  %q, text %q, stop %q", got, text, stop, tc.want, tc.wantText, tc.wantStop)
			}
		})
	}
}
