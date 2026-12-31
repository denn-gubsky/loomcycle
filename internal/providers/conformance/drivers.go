package conformance

import "strings"

// Dialect is one wire format, as far as cutting a stream needs to know it.
type Dialect struct {
	// Name is also the testdata directory of its recordings.
	Name        string
	contentType string
	// sep ends a frame.
	sep string
	// finish: the frame carries (or is) the provider's finish marker.
	finish func(frame string) bool
	// text: the frame carries answer text.
	text func(frame string) bool
	// tool: the tool call is complete once this frame has been read. Nil when
	// only the finish frame completes it.
	tool func(frame string) bool
	// partOfTool: the frame carries a piece of a tool call's arguments. Nil
	// for a dialect that sends each call in one frame.
	partOfTool func(frame string) bool
}

func has(parts ...string) func(string) bool {
	return func(frame string) bool {
		for _, p := range parts {
			if strings.Contains(frame, p) {
				return true
			}
		}
		return false
	}
}

// The matchers read the compact JSON the providers send. A recording that is
// spaced differently fails body()'s own checks rather than being cut wrongly.
var (
	anthropicMessages = Dialect{
		Name: "anthropic-messages", contentType: "text/event-stream", sep: "\n\n",
		finish:     has(`"stop_reason":"`, "event: message_stop"),
		text:       has(`"type":"text_delta"`),
		tool:       has("event: content_block_stop"),
		partOfTool: has(`"type":"input_json_delta"`),
	}
	openaiChat = Dialect{
		Name: "openai-chat", contentType: "text/event-stream", sep: "\n\n",
		finish: has(`"finish_reason":"`, "[DONE]"),
		text:   func(f string) bool { return strings.Contains(f, `"content":"`) && !strings.Contains(f, `"content":""`) },
		// Nothing marks a call as complete but the next frame, the finish.
		tool: nil,
		partOfTool: func(f string) bool {
			return strings.Contains(f, `"arguments":"`) && !strings.Contains(f, `"arguments":""`)
		},
	}
	geminiV1beta = Dialect{
		Name: "gemini-v1beta", contentType: "text/event-stream", sep: "\n\n",
		finish: has(`"finishReason":"`, `"finishReason": "`),
		text:   has(`"text":"`, `"text": "`),
		tool:   has(`"functionCall"`),
	}
	ollamaChat = Dialect{
		Name: "ollama-chat", contentType: "application/x-ndjson", sep: "\n",
		finish: has(`"done":true`),
		text:   func(f string) bool { return strings.Contains(f, `"content":"`) && !strings.Contains(f, `"content":""`) },
		// The whole call arrives on the done frame (Ollama 0.40).
	}
)

// Gaps today. Each goes with the driver's fix in phase P4 of RFC JL; the test
// fails when one is closed and still listed.
const (
	noMarkerNeeded = "a clean end without the finish marker is reported as done (H2)"
	errorIgnored   = "an error frame is skipped, and the end of the body is reported as done (H3)"
	idleMayBeLost  = "the terminal event is sent under the context the idle timer has just cancelled, so it may be dropped (H1)"
)

// openaiGaps are the gaps of every driver on the OpenAI dialect: they share
// one stream reader.
func openaiGaps() map[Case]Gap {
	return map[Case]Gap{
		ErrorFirst:     {Why: errorIgnored},
		ErrorAfterText: {Why: errorIgnored},
		EOFAfterText:   {Why: noMarkerNeeded},
		EOFAfterTool:   {Why: noMarkerNeeded},
		EOFInTool:      {Why: noMarkerNeeded},
		Idle:           {Why: idleMayBeLost, Sometimes: true},
		// Sometimes, so that this and the fix can merge in either order.
		ForcedTool: {Why: `"stop" with a tool call is reported as end_turn (M2, fixed in its own change)`, Sometimes: true},
	}
}

// Entries are the registered chat drivers that speak to a provider.
func Entries() []Entry {
	return []Entry{
		{
			Driver: "anthropic", Dialect: anthropicMessages, Model: "claude-sonnet-4-6",
			Dirs:       []string{"anthropic-messages"},
			ErrorFrame: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", ErrorStatus: 529,
			Reasoning: true,
			Gaps: map[Case]Gap{
				ErrorFirst:     {Why: "a done event follows the error event"},
				ErrorAfterText: {Why: "a done event follows the error event"},
				EOFAfterText:   {Why: noMarkerNeeded},
				EOFAfterTool:   {Why: noMarkerNeeded},
				EOFInTool:      {Why: noMarkerNeeded},
				Idle:           {Why: idleMayBeLost, Sometimes: true},
			},
		},
		{
			Driver: "openai", Dialect: openaiChat, Model: "gpt-4o-mini",
			Dirs:       []string{"openai-chat"},
			ErrorFrame: `data: {"error":{"message":"The server had an error while processing your request.","type":"server_error","param":null,"code":null}}` + "\n\n", ErrorStatus: 500,
			Gaps: openaiGaps(),
		},
		{
			Driver: "deepseek", Dialect: openaiChat, Model: "deepseek-chat",
			Dirs:       []string{"openai-chat-reasoning", "openai-chat"},
			ErrorFrame: `data: {"error":{"message":"Server overloaded","type":"server_error","param":null,"code":"server_error"}}` + "\n\n", ErrorStatus: 500,
			Reasoning: true,
			Gaps:      openaiGaps(),
		},
		{
			Driver: "vllm", Dialect: openaiChat, Model: "served-model",
			Dirs:       []string{"openai-chat-reasoning", "openai-chat"},
			ErrorFrame: `data: {"error":{"message":"EngineCore encountered an issue.","type":"InternalServerError","param":null,"code":500}}` + "\n\n", ErrorStatus: 500,
			Reasoning: true,
			Gaps:      openaiGaps(),
		},
		{
			Driver: "llamacpp", Dialect: openaiChat, Model: "served-model",
			Dirs:       []string{"openai-chat-reasoning", "openai-chat"},
			ErrorFrame: `data: {"error":{"code":500,"message":"Compute error.","type":"server_error"}}` + "\n\n", ErrorStatus: 500,
			Reasoning: true,
			Gaps:      openaiGaps(),
		},
		{
			Driver: "gemini", Dialect: geminiV1beta, Model: "gemini-2.5-flash",
			Dirs:       []string{"gemini-v1beta"},
			ErrorFrame: `data: {"error":{"code":503,"message":"The model is overloaded. Please try again later.","status":"UNAVAILABLE"}}` + "\n\n", ErrorStatus: 503,
			Gaps: map[Case]Gap{
				ErrorFirst:     {Why: errorIgnored},
				ErrorAfterText: {Why: errorIgnored},
				EOFAfterText:   {Why: noMarkerNeeded},
				EOFAfterTool:   {Why: noMarkerNeeded},
				Idle:           {Why: idleMayBeLost, Sometimes: true},
			},
		},
		{
			Driver: "ollama", Dialect: ollamaChat, Model: "ornith-1.5:35b",
			Dirs:       []string{"ollama-chat"},
			ErrorFrame: `{"error":"llama runner process has terminated: signal: killed"}` + "\n", ErrorStatus: 500,
			Reasoning: true,
			Gaps: map[Case]Gap{
				Idle: {Why: idleMayBeLost, Sometimes: true},
			},
		},
	}
}
