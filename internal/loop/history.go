package loop

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// route is what a run's next call goes to.
type route struct {
	provider      providers.Provider
	model, effort string
}

func (o *RunOptions) route() route { return route{o.Provider, o.Model, o.Effort} }

func (o *RunOptions) setRoute(r route) { o.Provider, o.Model, o.Effort = r.provider, r.model, r.effort }

// name is the route as the transcript names it.
func (r route) name() string {
	if r.provider == nil {
		return r.model
	}
	return r.provider.ID() + "/" + r.model
}

func (r route) is(o route) bool {
	return r.name() == o.name() && r.effort == o.effort
}

// historyChange says how a history comes to be sent to a new route.
type historyChange struct {
	// from is the route the history was written on.
	from route
	// foreign picks the assistant turns whose reasoning the new route may not
	// be sent. nil clears none.
	foreign func(providers.Message) bool
	// needsReasoning: the next requests are ones a thinking model with the
	// ThinkingDowngrader rule refuses when a turn lacks its reasoning.
	needsReasoning bool
	// when completes "… on <when>" in the events.
	when string
}

// prepareHistoryFor makes messages safe to send to the route to, and returns
// the route to use, which is another one when to's model could not take them.
// Every way a run comes to call a model that did not write its history goes
// through here: a fallback, a queue-aware move, an operator's retune, and the
// start of a continued or resumed run.
//
// It does not check images: a caller refuses such a move before it makes it.
func prepareHistoryFor(to route, messages []providers.Message, c historyChange, emit func(providers.Event)) route {
	// Cache-loss event when switching AWAY from a native-prompt-cache provider
	// (Anthropic today) to one without it. The cache_control breakpoints in the
	// system block (and on system_prompt segments) live only on providers that
	// advertise NativePromptCache; a switch off one drops that state so downstream
	// iterations run cache-cold. Keyed on Capabilities().NativePromptCache rather
	// than the literal id "anthropic" (RFC BF P2a) so an operator who names their
	// Anthropic provider anything still gets the event, and a hypothetical second
	// native-cache provider is covered without a code change. Switches INTO a
	// native-cache provider don't emit — the new provider has no cache to lose.
	if c.from.provider != nil && c.from.provider.Capabilities().NativePromptCache && !to.provider.Capabilities().NativePromptCache {
		emit(providers.Event{
			Type: providers.EventCacheInvalidated,
			Text: fmt.Sprintf("native prompt-cache breakpoints lost on switch from %s to %s; this run's downstream iterations will be cache-cold", c.from.provider.ID(), to.provider.ID()),
		})
	}

	// Reasoning strip. `Message.Reasoning` is a single string field with no
	// provenance. The OpenAI driver (which also backs DeepSeek) echoes it back
	// as `reasoning_content` on the wire. DeepSeek's API 400s on reasoning it
	// did not produce with "The reasoning_content in the thinking mode must be
	// passed back to the API."
	//
	// Production bug (2026-05-13): a tier=low run on gemini-2.5-flash
	// fell back to deepseek-v4-flash mid-conversation after a gemini
	// 503; the conversation carried Reasoning-populated assistant
	// turns into the deepseek request and deepseek 400'd. Fixed by
	// zeroing the field at fallback time so the new provider gets
	// a clean history.
	//
	// The Anthropic thinking-block signature goes too: it is only valid for
	// the model that produced it, and the deepseek→other→anthropic bounce must
	// not replay a stale seal.
	stripped := 0
	for i := range messages {
		m := &messages[i]
		if m.Role == "assistant" && m.Reasoning != "" && c.foreign != nil && c.foreign(*m) {
			m.Reasoning, m.ReasoningSignature, m.ReasoningFrom = "", "", ""
			stripped++
		}
	}
	if stripped > 0 {
		emit(providers.Event{
			Type: providers.EventReasoningInvalidated,
			Text: fmt.Sprintf("cleared reasoning_content from %d assistant turn(s) on %s; another model's reasoning would be refused", stripped, c.when),
		})
	}

	// Thinking-model downgrade (exp7 R2). A DeepSeek-family thinking model
	// requires provider-produced reasoning_content on every assistant turn and
	// 400s ("reasoning_content ... must be passed back") on a turn lacking it.
	// The strip can't fix this (it removes reasoning, can't synthesise it), so
	// downgrade to the non-thinking sibling for the remaining iterations rather
	// than let the request 400. No assistant turn yet ⇒ nothing to satisfy ⇒ no
	// downgrade (a fresh history is fine for a thinking model).
	if !c.needsReasoning || !hasReasoningLessAssistantTurn(messages) {
		return to
	}
	dg, ok := providers.As[providers.ThinkingDowngrader](to.provider)
	if !ok {
		return to
	}
	sibling, downgraded := dg.NonThinkingSibling(to.model, to.effort)
	if !downgraded {
		return to
	}
	emit(providers.Event{
		Type: providers.EventModelDowngraded,
		Text: fmt.Sprintf("downgraded %s to non-thinking %s on %s (dropped the effort hint): the history carries assistant turns without reasoning_content, which the thinking model would reject", to.model, sibling, c.when),
	})
	// Also drop the effort hint. A "non-thinking sibling" is only actually
	// non-thinking if the request doesn't ALSO carry a reasoning_effort
	// that turns thinking back ON. Production 2026-07-01: an ollama-local
	// qwen3.6 crash fell back to deepseek-v4-pro, the loop downgraded it, and
	// the call STILL 400'd because effort=high kept thinking on.
	return route{provider: to.provider, model: sibling}
}

// thinks reports whether calls on r need the reasoning of earlier turns.
func thinks(r route) bool {
	dg, ok := providers.As[providers.ThinkingDowngrader](r.provider)
	if !ok {
		return false
	}
	_, downgrades := dg.NonThinkingSibling(r.model, r.effort)
	return downgrades
}

// hasReasoningLessAssistantTurn reports whether the history contains an
// assistant turn with no reasoning_content. A DeepSeek-family thinking model
// rejects such a turn.
func hasReasoningLessAssistantTurn(messages []providers.Message) bool {
	for i := range messages {
		if messages[i].Role == "assistant" && messages[i].Reasoning == "" {
			return true
		}
	}
	return false
}

// anyReasoning marks every turn's reasoning foreign.
func anyReasoning(providers.Message) bool { return true }

// sendsTools reports whether the run's requests carry tools. DeepSeek asks for
// the reasoning of earlier turns only in a request that does, and ignores it
// in one that does not, so a plain chat keeps its thinking model. A move the
// runtime makes by itself does not rely on this and always downgrades.
func (o *RunOptions) sendsTools() bool { return o.Dispatcher != nil && len(o.Tools) > 0 }

// prepareStartHistory checks the history a continued or resumed run starts
// from against the model it starts on. The transcript it was rebuilt from may
// lack reasoning that the model requires, and may hold some another model wrote.
func prepareStartHistory(opts *RunOptions, messages []providers.Message, emit func(providers.Event)) {
	if len(opts.PriorMessages) == 0 {
		return
	}
	now := opts.route()
	opts.setRoute(prepareHistoryFor(now, messages, historyChange{
		from:           now,
		foreign:        func(m providers.Message) bool { return m.ReasoningFrom != now.name() },
		needsReasoning: opts.sendsTools(),
		when:           "continuing a stored conversation",
	}, emit))
}

// OperatorRoute is ReResolveOnOperatorTurn's answer: what the run's routing,
// as retuned, resolves to now.
type OperatorRoute struct {
	Provider      providers.Provider
	Model, Effort string
	// Adopted, when non-nil, is called once the run is on the route, and not
	// when the run keeps the one it had.
	Adopted func(ctx context.Context)
}

// reResolveForOperatorTurn swaps the run's live provider/model/effort when the
// operator retuned it while it was parked. messages is the history the next
// call sends (nil for a stateful run, which sends none).
//
// Silent on no-op, loud on change: an unchanged run is byte-identical to before
// this existed, and a changed one says so on the transcript, because a model
// that swaps mid-conversation with no trace makes the transcript a misleading
// record of what produced what.
func reResolveForOperatorTurn(ctx context.Context, opts *RunOptions, messages []providers.Message, emit func(providers.Event)) {
	if opts.ReResolveOnOperatorTurn == nil {
		return
	}
	asked, err := opts.ReResolveOnOperatorTurn(ctx)
	if err != nil {
		// Continue on the settings we have. A run that cannot re-read its own
		// configuration should not stop mid-conversation over it.
		slog.WarnContext(ctx, "loop: could not re-resolve routing for the operator's turn", "err", err)
		return
	}
	if asked == nil || asked.Provider == nil {
		return
	}
	from, to := opts.route(), route{asked.Provider, asked.Model, asked.Effort}
	if to.is(from) {
		return
	}
	// EventOverride, NOT EventProviderFallback. A fallback means the runtime
	// moved the run because something failed; this means a person chose to. A
	// reader who cannot tell them apart will read a deliberate retune as an
	// outage — and the two want opposite responses.
	say := func(text, fromModel, toModel string, fields ...string) {
		emit(providers.Event{Type: providers.EventOverride, Text: text, Override: &providers.OverrideInfo{
			Source: "operator", FromModel: fromModel, ToModel: toModel, Fields: fields,
		}})
	}
	if messagesHaveImage(messages) && !providers.SeesImages(to.provider, to.model) {
		// No pair: the run is not using what the operator asked for.
		say(fmt.Sprintf("routing change by operator not applied: the conversation carries an image and %s does not take image input; the run stays on %s", to.name(), from.name()),
			"", "", "model")
		return
	}

	moved := to.name() != from.name()
	change := historyChange{
		from: from,
		// A change of effort alone on a model that thinks already sends it a
		// history it has been taking.
		needsReasoning: opts.sendsTools() && (moved || !thinks(from)),
		when:           "the operator's change to " + to.name(),
	}
	if moved {
		sameProvider := from.provider != nil && from.provider.ID() == to.provider.ID()
		change.foreign = func(m providers.Message) bool {
			// A signature seals the block to its model. Reasoning without one
			// stays with its provider: clearing it would downgrade a retune
			// between two thinking models that share it.
			return !sameProvider || m.ReasoningSignature != ""
		}
	}
	to = prepareHistoryFor(to, messages, change, emit)
	if asked.Adopted != nil {
		asked.Adopted(ctx)
	}
	if to.is(from) {
		return // the downgrade led back to where the run was, and said so
	}
	opts.setRoute(to)

	// Fields is what THIS event reports — the server emits a separate one at
	// retune time listing the keys the request set. See OverrideInfo.Fields.
	var fields []string
	if to.name() != from.name() {
		fields = append(fields, "model")
	}
	text := "routing changed by operator: " + from.name() + " → " + to.name()
	if to.effort != from.effort {
		fields = append(fields, "effort")
		text += fmt.Sprintf(" (effort %s → %s)", effortName(from.effort), effortName(to.effort))
	}
	say(text, from.name(), to.name(), fields...)
}

func effortName(e string) string {
	if e == "" {
		return "unset"
	}
	return e
}
