package loop

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// The suggested next message (RFC IS). An interactive run parked for its
// operator after an answer makes one more call: the next turn's request
// exactly, with one user message appended that asks the model to predict
// what the operator will type. The answer, filtered, is shown to the operator
// as EventPromptSuggestion; it is never sent on its own (D5), never persisted
// and never replayed (D6).
const (
	// suggestionTimeoutDefault bounds the call when RunOptions sets none.
	suggestionTimeoutDefault = 15 * time.Second
	// suggestionMaxTokens caps the answer: one short sentence. A thinking
	// model spends from it too, so it can end on max_tokens with no text,
	// which is no suggestion.
	suggestionMaxTokens = 256
	// suggestionMaxChars drops a long answer whatever its word count.
	suggestionMaxChars = 200
	// suggestionThrottleAfter is how many suggestions in a row the operator
	// may leave unused before the run asks only at every other park.
	suggestionThrottleAfter = 20
)

// suggestionInstruction is the appended user message; {max_words} is the
// agent's suggestions.max_words.
const suggestionInstruction = `[Suggestion request — not from the user]
Predict the next message the user would type to you in this conversation, in their own words, language and style.
Answer with that message only: 2 to {max_words} words, one sentence, no quotes.
The test: the user would think "I was just about to type that".
Never write a question to the user, never write in your own (the assistant's) voice, never evaluate or praise, never introduce a new idea.
If the next message is not clear, or the last reply was an error, answer with nothing at all.`

// suggestState is a run's suggestion state across its parks. On the run's
// goroutine.
type suggestState struct {
	// unused counts the suggestions in a row the operator was shown and did
	// not take; a taken one resets it.
	unused int
	// throttleSkip alternates once unused reaches suggestionThrottleAfter.
	throttleSkip bool
	// lastUnused is the last suggestion shown that the operator did not
	// take: the same text is not offered again.
	lastUnused string
	// skipNext is the operator's skip_suggestion on its last turn.
	skipNext bool
}

// throttled reports whether this park makes no call: after
// suggestionThrottleAfter unused suggestions in a row, every other park.
func (st *suggestState) throttled() bool {
	if st.unused < suggestionThrottleAfter {
		return false
	}
	st.throttleSkip = !st.throttleSkip
	return st.throttleSkip
}

// onOperatorTurn records the operator's turn m at a park that showed shown
// ("" when it showed none).
func (st *suggestState) onOperatorTurn(m steer.Message, shown string) {
	st.skipNext = m.SkipSuggestion
	if m.SuggestionUsed {
		st.unused, st.throttleSkip, st.lastUnused = 0, false, ""
		return
	}
	if shown != "" {
		st.unused++
		st.lastUnused = shown
	}
}

// suggestCall is one suggestion call in flight. A nil *suggestCall is no
// call: it has no result and stopping it is a no-op.
type suggestCall struct {
	// result receives the filtered suggestion ("" for none) exactly once,
	// before done closes; buffered, so the call never waits for a reader.
	result chan string
	cancel context.CancelFunc
	done   chan struct{}
}

// results is the channel the park selects on; nil (never ready) for no call.
func (c *suggestCall) results() <-chan string {
	if c == nil {
		return nil
	}
	return c.result
}

// stop cancels the call and waits for it to end, so nothing it does outlives
// the park. Safe after the call ended on its own.
func (c *suggestCall) stop() {
	if c == nil {
		return
	}
	c.cancel()
	<-c.done
}

// startSuggestion starts the suggestion call of the park that begins now, or
// returns nil when this park makes none. pauseCh, when a pause is declared,
// cancels the call: a paused runtime makes no model calls. Called on the
// run's goroutine, which builds the request: the call's goroutine reads
// nothing the run goes on to change.
func (s *runState) startSuggestion(ctx context.Context, pauseCh <-chan struct{}) *suggestCall {
	o := s.opts
	if !o.Suggestions.On() || !o.Interactive || o.Provider == nil || o.Provider.ID() == codeJSProviderID {
		return nil
	}
	if o.suggest == nil {
		o.suggest = &suggestState{}
	}
	st := o.suggest
	if st.skipNext {
		st.skipNext = false
		return nil
	}
	// A structured answer has no "next message" in the operator's words; a
	// turn served by a fallback model is not the conversation's own voice;
	// over a soft budget a suggestion is an extra the run does without.
	if o.OutputFormat != nil || s.lastCallFellBack {
		return nil
	}
	if o.suggestionSpendHeld() {
		return nil
	}
	if !answeredLastTurn(s.messages) || st.throttled() {
		return nil
	}
	req, ok := s.suggestionRequest(ctx)
	if !ok {
		return nil
	}
	lastUser, lastUnused, maxWords := operatorLastText(s.messages), st.lastUnused, o.Suggestions.Words()
	timeout := o.SuggestionTimeout
	if timeout <= 0 {
		timeout = suggestionTimeoutDefault
	}
	cctx, cancel := context.WithTimeout(providers.WithCallPurpose(ctx, PurposeSuggest), timeout)
	c := &suggestCall{result: make(chan string, 1), cancel: cancel, done: make(chan struct{})}
	provider := o.Provider
	safego.Go(ctx, "loop.suggestion", func() {
		// Run in reverse: the result is sent, then the ctx released, then
		// done closed — also when the call panics, so stop never hangs.
		defer close(c.done)
		defer cancel()
		text := ""
		defer func() { c.result <- text }()
		if pauseCh != nil {
			stopWatch := watchPause(cctx, pauseCh, cancel)
			defer stopWatch()
		}
		out, err := runSideCall(cctx, provider, req)
		if err != nil {
			if cctx.Err() == nil {
				slog.DebugContext(ctx, "loop: the suggestion call failed", "err", err)
			}
			return
		}
		// A reply that asks for a tool, or that the token cap cut, is no
		// suggestion; any reasoning was never read.
		if out.toolCall || out.stopReason == "max_tokens" {
			return
		}
		text = filterSuggestion(out.text, maxWords, lastUser, lastUnused)
	})
	return c
}

// suggestionSpendHeld reports whether the run may not spend on a suggestion:
// the hard budget the loop asks before every turn's call refuses (BudgetGate,
// asked without the event it emits for a turn — the suggestion is not one),
// or the owner is over a hard or soft budget (SuggestionsHeld). It fails
// closed: a run whose budgets are enforced but that has no hold check makes
// no call, and a hold check that panics holds.
func (o *RunOptions) suggestionSpendHeld() (held bool) {
	defer func() {
		if recover() != nil {
			held = true
		}
	}()
	if o.BudgetGate != nil && o.BudgetGate() != nil {
		return true
	}
	if o.SuggestionsHeld == nil {
		return o.BudgetGate != nil
	}
	return o.SuggestionsHeld()
}

// watchPause cancels the call when a pause is declared, and returns the func
// that ends the watch (waiting for it, so the watch never outlives the call).
func watchPause(ctx context.Context, pauseCh <-chan struct{}, cancel context.CancelFunc) func() {
	end := make(chan struct{})
	ended := make(chan struct{})
	safego.Go(ctx, "loop.suggestion_pause", func() {
		defer close(ended)
		select {
		case <-pauseCh:
			cancel()
		case <-ctx.Done():
		case <-end:
		}
	})
	return func() {
		close(end)
		<-ended
	}
}

// suggestionRequest is the next turn's request exactly — the same outbound
// context, tools, target, policies, sampling and cache choice — with the
// instruction appended as one user message, a 256-token cap, and the cache
// hint that the appended message is not worth a breakpoint. false when the
// run's context transforms refuse the context (the turn would fail too).
func (s *runState) suggestionRequest(ctx context.Context) (providers.Request, bool) {
	// No event reaches the run from here: the suggestion is not a turn.
	quiet := func(providers.Event) {}
	sys, msgs, err := transformOutbound(ctx, s.opts, s.system, s.messages, quiet)
	if err != nil {
		return providers.Request{}, false
	}
	req := s.requestFor(sys, msgs, nil)
	liveToolSchema(ctx, &req)
	instr := strings.ReplaceAll(suggestionInstruction, "{max_words}", strconv.Itoa(s.opts.Suggestions.Words()))
	req.Messages = append(req.Messages[:len(req.Messages):len(req.Messages)],
		providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: instr}}})
	req.MaxTokens = suggestionMaxTokens
	req.PromptCache.UncachedTail = true
	// A local reasoning model spends the 256 tokens on its trace and
	// answers nothing; only the Ollama driver acts on this (owner ruling
	// on RFC IS, 2026-12-21).
	req.NoThinking = true
	return req, true
}

// answeredLastTurn reports whether the conversation ends on an answer: an
// assistant message with text and no tool call.
func answeredLastTurn(msgs []providers.Message) bool {
	if len(msgs) == 0 || msgs[len(msgs)-1].Role != "assistant" {
		return false
	}
	text := false
	for _, c := range msgs[len(msgs)-1].Content {
		switch c.Type {
		case "tool_use":
			return false
		case "text":
			text = text || strings.TrimSpace(c.Text) != ""
		}
	}
	return text
}

// operatorLastText is the text of the last user message that is not a tool
// result: what the operator last said.
func operatorLastText(msgs []providers.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		var b strings.Builder
		for _, c := range msgs[i].Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return ""
}

// suggestionTrim is what is trimmed off both ends of a suggestion: space,
// quotes and the emphasis a model wraps a line in. A heading or quote marker
// is trimmed off its start only, so a bare <tag> keeps its closing bracket.
const suggestionTrim = " \t\r\n\"'`“”‘’«»*_"

// filterSuggestion is the suggestion the operator is shown for the model's
// answer raw, or "" when it shows none: trimmed of quotes and markup, and
// dropped when it is empty, too long, more than one sentence, in the
// assistant's voice (a question put to the user included), a placeholder, the operator's own last message, or
// the last suggestion the operator left unused.
func filterSuggestion(raw string, maxWords int, lastUser, lastUnused string) string {
	t := strings.Trim(strings.TrimLeft(strings.TrimSpace(raw), "#> \t"), suggestionTrim)
	if t == "" || len([]rune(t)) > suggestionMaxChars || len(strings.Fields(t)) > maxWords {
		return ""
	}
	if strings.ContainsAny(t, "\r\n") || moreThanOneSentence(t) {
		return ""
	}
	lower := strings.ToLower(strings.ReplaceAll(t, "’", "'"))
	for _, p := range assistantVoice {
		if lower == p || strings.HasPrefix(lower, p) && !isLetter(lower[len(p):]) {
			return ""
		}
	}
	if isPlaceholder(lower) {
		return ""
	}
	n := normalizeSuggestion(t)
	if n == normalizeSuggestion(lastUser) || lastUnused != "" && n == normalizeSuggestion(lastUnused) {
		return ""
	}
	return t
}

// assistantVoice are the openings of a line the assistant would say, not
// the user: "I'll …", and a question put TO the user ("Would you like …").
// A question in the user's own voice ("What's the upgrade command?") is a
// normal next message and is kept (owner ruling on RFC IS, 2026-12-21).
var assistantVoice = []string{
	"let me", "i'll", "i will", "sure",
	"would you like", "do you want", "shall i", "should i", "can i help",
	"is there anything", "anything else", "want me to", "would it help",
}

// isLetter reports whether rest starts with a letter: "Surely" is not "Sure".
func isLetter(rest string) bool {
	for _, r := range rest {
		return unicode.IsLetter(r)
	}
	return false
}

// moreThanOneSentence reports whether a sentence end is followed by more text.
func moreThanOneSentence(t string) bool {
	rs := []rune(t)
	for i, r := range rs {
		if r != '.' && r != '!' && r != '?' && r != '…' {
			continue
		}
		if i+1 < len(rs) && unicode.IsSpace(rs[i+1]) && strings.TrimSpace(string(rs[i+1:])) != "" {
			return true
		}
	}
	return false
}

// isPlaceholder reports whether lower (lowercased) is a model's way of saying
// it has nothing: "(no suggestion)", "none", "n/a", or a bare <tag>.
func isPlaceholder(lower string) bool {
	switch strings.TrimRight(lower, ".!") {
	case "(no suggestion)", "no suggestion", "none", "(none)", "n/a", "nothing":
		return true
	}
	return strings.HasPrefix(lower, "<") && strings.HasSuffix(lower, ">") && !strings.ContainsAny(lower[1:len(lower)-1], "<>")
}

// normalizeSuggestion folds case and drops space and punctuation, so two
// texts that differ only in those compare equal.
func normalizeSuggestion(t string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(t) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
