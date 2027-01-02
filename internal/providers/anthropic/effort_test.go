package anthropic

import "testing"

// The models that take a thinking budget. The mapping is asymmetric (low means
// "answer fast", so no thinking), some models get nothing at any effort, and the
// budget has to stay below max_tokens, or the API refuses the call.
func TestEffortTranslation_BudgetedModels(t *testing.T) {
	budget := func(n int) any { return map[string]any{"type": "enabled", "budget_tokens": n} }
	for _, c := range []struct {
		name, model, effort string
		maxTokens           int // 0: the driver's default
		want                any // the thinking field; nil: none
	}{
		{"medium", "claude-sonnet-4-6", "medium", 0, budget(2048)},
		{"high, with room for it", "claude-opus-4-6", "high", 16384, budget(8192)},
		{"low is no thinking", "claude-sonnet-4-6", "low", 0, nil},
		{"no effort is no thinking", "claude-sonnet-4-6", "", 0, nil},
		{"haiku 4.5 refuses thinking at any effort", "claude-haiku-4-5", "high", 0, nil},
		{"a budget over max_tokens leaves 1024 for the answer", "claude-sonnet-4-6", "high", 4096, budget(3072)},
		{"a budget equal to max_tokens does too", "claude-sonnet-4-6", "high", 8192, budget(7168)},
		{"the smallest budget the API takes", "claude-sonnet-4-6", "medium", 2048, budget(1024)},
		{"a budget under 1024 is no thinking", "claude-sonnet-4-6", "medium", 2047, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := baseReq()
			req.Model, req.Effort, req.MaxTokens = c.model, c.effort, c.maxTokens
			if got := bodyOf(t, req)["thinking"]; !jsonEqual(got, c.want) {
				t.Errorf("thinking = %v, want %v", got, c.want)
			}
		})
	}
}
