package loop

import "github.com/denn-gubsky/loomcycle/internal/providers"

// orphanToolResultText answers a tool call whose run ended before the call
// returned. It is ordinary tool_result content, marked as an error.
const orphanToolResultText = "cancelled: the run ended before this tool call returned a result"

// answerOrphanToolUses returns msgs with every unanswered tool_use answered.
//
// A run that ends while its tool calls execute (its client went away, it was
// cancelled, the process stopped) can leave a transcript whose assistant turn
// holds tool_use blocks with no tool_result: the loop reports the cancelled
// calls, but the run's events can no longer be stored once its ctx is gone.
// Every provider refuses such a history — Anthropic wants each tool_use
// answered in the very next message, the OpenAI-compatible drivers each
// tool_calls id answered by a tool message right after — so every later turn
// of the session failed at once, and the session could not be recovered.
//
// Repairing the history a run starts from, rather than the stored rows, heals
// sessions already stored that way. A call is answered by an error
// tool_result in the user message straight after its assistant turn: added to
// that message when it already answers some of the turn's calls, otherwise
// inserted as a message of its own. That message is never merged into a
// following user text turn: the OpenAI driver writes a user message's text
// before its tool messages, which would part the tool messages from their
// call.
//
// A tool_use the caller answers itself (a resumed fan-out parent, whose
// reconciled result is appended before the run starts) is answered by the
// time this runs, so it gets no second answer. msgs is not modified; the
// same slice comes back when nothing was unanswered.
func answerOrphanToolUses(msgs []providers.Message) []providers.Message {
	var out []providers.Message // nil until the first repair
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if out != nil {
			out = append(out, m)
		}
		if m.Role != "assistant" {
			continue
		}
		var next *providers.Message
		if i+1 < len(msgs) && msgs[i+1].Role == "user" && leadsWithToolResult(msgs[i+1]) {
			next = &msgs[i+1]
		}
		missing := unansweredToolUses(m, next)
		if len(missing) == 0 {
			continue
		}
		if out == nil {
			out = append(make([]providers.Message, 0, len(msgs)+1), msgs[:i+1]...)
		}
		synthetic := make([]providers.ContentBlock, len(missing))
		for j, tu := range missing {
			synthetic[j] = providers.ContentBlock{
				Type:      "tool_result",
				ToolUseID: tu.ToolUseID,
				// Gemini and Ollama match a result to its call by name.
				ToolName: tu.ToolName,
				Text:     orphanToolResultText,
				IsError:  true,
			}
		}
		if next == nil {
			out = append(out, providers.Message{Role: "user", Content: synthetic})
			continue
		}
		// The results go after the ones already there and before any text,
		// so the turn still leads with its tool results.
		n := 0
		for n < len(next.Content) && next.Content[n].Type == "tool_result" {
			n++
		}
		content := make([]providers.ContentBlock, 0, len(next.Content)+len(synthetic))
		content = append(content, next.Content[:n]...)
		content = append(content, synthetic...)
		content = append(content, next.Content[n:]...)
		fixed := *next
		fixed.Content = content
		out = append(out, fixed)
		i++ // msgs[i+1] is in out now, as fixed
	}
	if out == nil {
		return msgs
	}
	return out
}

// leadsWithToolResult reports whether a user message answers tool calls.
func leadsWithToolResult(m providers.Message) bool {
	return len(m.Content) > 0 && m.Content[0].Type == "tool_result"
}

// unansweredToolUses lists the tool_use blocks of assistant turn a that next
// (the user message right after it, nil when that is not a tool_result turn)
// does not answer, in the turn's order.
func unansweredToolUses(a providers.Message, next *providers.Message) []providers.ContentBlock {
	answered := map[string]bool{}
	if next != nil {
		for _, c := range next.Content {
			if c.Type == "tool_result" {
				answered[c.ToolUseID] = true
			}
		}
	}
	var missing []providers.ContentBlock
	for _, c := range a.Content {
		if c.Type == "tool_use" && !answered[c.ToolUseID] {
			missing = append(missing, c)
		}
	}
	return missing
}
