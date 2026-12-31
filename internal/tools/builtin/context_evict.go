package builtin

import (
	"context"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	contextItemsDefaultLimit = 20
	contextItemsMaxLimit     = 100
	contextEvictMaxHandles   = 50
)

// contextEvictWhenNow is the only value of op=evict's `when`.
const contextEvictWhenNow = "now"

// contextItemsAnswer is op=context_items' result.
type contextItemsAnswer struct {
	Items []tools.ContextItem `json:"items"`
	Stats tools.EvictStats    `json:"stats"`
	Note  string              `json:"note"`
}

// contextEvictAnswer is op=evict's result: the loop's outcome plus a note.
type contextEvictAnswer struct {
	tools.EvictOutcome
	Note string `json:"note"`
}

// evictorFor returns the run's evictor, or the refusal to answer with.
func evictorFor(ctx context.Context, op string) (tools.ContextEvictor, *tools.Result) {
	// The MCP `context` tool reaches this code with no run behind it, so
	// there is no conversation to list or evict from.
	if tools.IsOffRunPlane(ctx) || tools.RunID(ctx) == "" {
		r := errBusiness(fmt.Sprintf("op=%s is available only inside an agent run", op), "Only an agent can manage its own context; there is none here.")
		return nil, &r
	}
	ev := tools.ContextEvictorOf(ctx)
	if ev == nil {
		r := errValidation("eviction is not available for this run: the agent's definition has no context.evict block, or the run keeps no tool-result history to evict from (context.mode stateful, a code-js agent)",
			"Continue without evicting; op=self shows your context settings.")
		return nil, &r
	}
	return ev, nil
}

// execContextItems lists the run's largest tool results, with the handles
// op=evict takes.
func (c *Context) execContextItems(ctx context.Context, in contextInput) (tools.Result, error) {
	ev, refusal := evictorFor(ctx, "context_items")
	if refusal != nil {
		return *refusal, nil
	}
	limit := contextItemsDefaultLimit
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > contextItemsMaxLimit {
		return errValidation(fmt.Sprintf("limit must be 1 to %d", contextItemsMaxLimit), "Pass a limit in that range, or leave it out."), nil
	}
	out := contextItemsAnswer{Items: ev.Items(limit), Stats: ev.Stats()}
	if len(out.Items) == 0 {
		out.Items = []tools.ContextItem{} // [], not null
		out.Note = "Your context holds no tool results to evict."
	} else {
		out.Note = `To take out results you no longer need, call Context op=evict handles:["..."] with their handles.`
	}
	return okJSONCount(out, len(out.Items))
}

// execEvict asks the loop to replace the named tool results with stubs. The
// text leaves only the context the model is sent; the run's record keeps it.
func (c *Context) execEvict(ctx context.Context, in contextInput) (tools.Result, error) {
	ev, refusal := evictorFor(ctx, "evict")
	if refusal != nil {
		return *refusal, nil
	}
	if len(in.Handles) == 0 {
		return errValidation("missing required field: handles", "Pass handles, an array of handles from op=context_items."), nil
	}
	if len(in.Handles) > contextEvictMaxHandles {
		return errValidation(fmt.Sprintf("handles has %d entries, more than %d", len(in.Handles), contextEvictMaxHandles), "Evict them in several calls."), nil
	}
	if slices.Contains(in.Handles, "") {
		return errValidation("handles holds an empty string", "Pass handles as op=context_items gives them."), nil
	}
	if in.When != "" && in.When != contextEvictWhenNow {
		return errValidation(fmt.Sprintf("when %q is not a value of when", in.When), `Pass when:"now", or leave it out to let the runtime pick the moment.`), nil
	}
	// The reason goes to the loop whole: it caps it after redaction. A cut here
	// could split a secret so that no redactor recognises the half left over.
	out := contextEvictAnswer{EvictOutcome: ev.Request(in.Handles, in.Reason, in.When == contextEvictWhenNow)}
	if out.Accepted == nil {
		out.Accepted = []string{} // [], not null
	}
	out.Note = evictNote(out.EvictOutcome)
	return okJSON(out)
}

// evictNote is the one sentence that says what an eviction did.
func evictNote(o tools.EvictOutcome) string {
	if len(o.Accepted) == 0 {
		return "Nothing to evict: every handle is already evicted or names no tool result in your context (op=context_items lists them)."
	}
	when := "before your next model call"
	if o.Applied == "deferred" {
		when = "at a later moment that spares the prompt cache"
	}
	return fmt.Sprintf("Accepted %d (%d characters): the text leaves your context %s, and the full result stays in the run's record.", len(o.Accepted), o.Chars, when)
}
