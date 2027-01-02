package resolve

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fixtureLibrary returns the May-2026 default matrix — same shape the
// example yaml ships, adapted to the resolver's Candidate type. Used
// across the tests so each one starts from the realistic operator
// config rather than a contrived two-row table.
func fixtureLibrary() (priority []string, tiers map[string][]Candidate) {
	priority = []string{"deepseek", "ollama-local", "openai", "anthropic"}
	tiers = map[string][]Candidate{
		"low": {
			{Provider: "deepseek", Model: "deepseek-v4-flash"},
			{Provider: "ollama-local", Model: "gemma4:9b"},
			{Provider: "openai", Model: "gpt-5.4-mini"},
			{Provider: "anthropic", Model: "claude-haiku-4-5"},
		},
		"middle": {
			{Provider: "deepseek", Model: "deepseek-v4-pro"},
			{Provider: "ollama-local", Model: "qwen3.6:27b"},
			{Provider: "openai", Model: "gpt-5.4"},
			{Provider: "anthropic", Model: "claude-sonnet-4-6"},
		},
		"high": {
			// DeepSeek deliberately absent at high tier per the
			// May-2026 matrix.
			{Provider: "ollama-local", Model: "kimi-k2.6"},
			{Provider: "openai", Model: "gpt-5.5"},
			{Provider: "anthropic", Model: "claude-opus-4-7"},
		},
	}
	return
}

// seedAll marks every (provider, model) in the library as listed +
// every provider as reachable. Equivalent to "every provider has its
// API key set, stub-probe pre-seeded everything" — the steady state
// the resolver is designed for. Tests then individually flip flags
// via SetProviderReachable/MarkStalled to exercise edge cases.
func seedAll(t *testing.T, r *Resolver, tiers map[string][]Candidate) {
	t.Helper()
	for _, cands := range tiers {
		for _, c := range cands {
			r.SeedModel(c.Provider, c.Model)
		}
	}
	for _, providerID := range []string{"anthropic", "openai", "deepseek", "ollama-local"} {
		r.SetProviderReachable(providerID, true)
	}
}

// ---- Pin-path tests ----

// ---- Tier-path tests ----

// ---- Validation tests ----

// ---- Probe / matrix-update tests ----

func TestSetReachable_NilModelsKeepsPriorList(t *testing.T) {
	// Transient probe failure: SetReachable(provider, false, nil)
	// should mark unreachable but NOT blank the model list. The
	// next successful probe will re-populate; meanwhile the
	// reachability flag alone gates Resolve.
	r := NewResolver([]string{"deepseek"}, map[string][]Candidate{
		"low": {{Provider: "deepseek", Model: "deepseek-v4-flash"}},
	})
	r.SeedModel("deepseek", "deepseek-v4-flash")
	r.SetProviderReachable("deepseek", true)

	// Transient failure — pass nil for listed models.
	r.SetReachable("deepseek", false, nil, "EOF on /v1/models")

	snap := r.Snapshot()["deepseek"]
	if snap.Reachable {
		t.Error("provider should be unreachable after probe failure")
	}
	if _, ok := snap.Models["deepseek-v4-flash"]; !ok {
		t.Error("model list should be preserved on transient probe failure (nil listed)")
	}
}

// ---- ClearStall tests (clear-on-success, 2026-05-15) ----

// TestClearStall_RestoresStalledModelToAvailable is the headline path:
// a model marked stalled by an earlier transient failure becomes
// available again after ClearStall, without waiting for the periodic
// probe. The live incident that motivated this fix: free-tier middle
// had only two candidates and both were stalled simultaneously, so the
// next request 503'd even though the operator had observed successful
// calls against one of them seconds earlier.
func TestClearStall_RestoresStalledModelToAvailable(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)
	r.MarkStalled("deepseek", "deepseek-v4-flash", "transient 5xx")

	// Sanity: while stalled, resolver falls through past deepseek.
	dec, err := r.Resolve(AgentRequest{Name: "ats-filter", Tier: "low"})
	if err != nil {
		t.Fatalf("Resolve while stalled: %v", err)
	}
	if dec.Provider != "ollama-local" {
		t.Fatalf("decision = %+v, want ollama-local (deepseek stalled)", dec)
	}

	r.ClearStall("deepseek", "deepseek-v4-flash")

	// After clear, deepseek is preferred again (library priority).
	dec, err = r.Resolve(AgentRequest{Name: "ats-filter", Tier: "low"})
	if err != nil {
		t.Fatalf("Resolve after clear: %v", err)
	}
	if dec.Provider != "deepseek" {
		t.Errorf("decision = %+v, want deepseek (stall cleared by ClearStall)", dec)
	}
	if snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]; snap.Stalled || snap.LastError != "" {
		t.Errorf("model status after clear = %+v, want {Stalled:false, LastError:\"\"}", snap)
	}
}

// TestClearStall_NoOpOnNonStalledModel: ClearStall against a healthy
// (provider, model) must not perturb its status. The loop calls
// ClearStall on every successful iteration, including the common case
// where there was no prior stall — must be cheap and side-effect-free.
func TestClearStall_NoOpOnNonStalledModel(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)
	before := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if before.Stalled {
		t.Fatal("fixture invariant violated: model should not be stalled before ClearStall")
	}

	r.ClearStall("deepseek", "deepseek-v4-flash")

	after := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if after != before {
		t.Errorf("ClearStall on non-stalled model perturbed status: before=%+v after=%+v", before, after)
	}
}

// TestClearStall_NoOpOnUnknownProviderOrModel: ClearStall must not
// create a matrix entry for an unknown (provider, model). The loop
// call passes whatever (provider, model) the iteration ran against,
// and a misconfigured agent could in principle land here with a pair
// that was never seeded.
func TestClearStall_NoOpOnUnknownProviderOrModel(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	r.ClearStall("never-heard-of-it", "ghost-model")
	if _, ok := r.Snapshot()["never-heard-of-it"]; ok {
		t.Error("ClearStall on unknown provider created a matrix entry")
	}

	// Known provider, unknown model — same no-op shape.
	r.ClearStall("deepseek", "deepseek-v9-nonexistent")
	if _, ok := r.Snapshot()["deepseek"].Models["deepseek-v9-nonexistent"]; ok {
		t.Error("ClearStall on unknown model created a model entry under a known provider")
	}
}

// ---- Excluded-flag tests (PR 2) ----

func TestSetExcluded_VisibleInSnapshot(t *testing.T) {
	// Operators reading Snapshot() must be able to distinguish
	// "deliberately excluded" from "probe failed". The Excluded
	// flag is the wire-stable signal for that.
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	r.SetExcluded("anthropic", "ANTHROPIC_API_KEY not set")
	r.SetReachable("openai", false, nil, "EOF on /v1/models")

	snap := r.Snapshot()
	if !snap["anthropic"].Excluded {
		t.Error("anthropic should be Excluded=true (no key)")
	}
	if snap["anthropic"].LastError == "" {
		t.Error("anthropic LastError should carry the exclusion reason")
	}
	if snap["openai"].Excluded {
		t.Error("openai should be Excluded=false (probe attempted, failed)")
	}
	if snap["openai"].Reachable {
		t.Error("openai Reachable should be false")
	}
}

func TestSetReachable_ClearsExcludedFlag(t *testing.T) {
	// Operator adds the API key after startup; periodic re-probe
	// runs and SetReachable is called. The Excluded flag should
	// clear so the operator can tell at a glance "this provider
	// is now actively probed, not deliberately excluded".
	r := NewResolver([]string{"anthropic"}, map[string][]Candidate{
		"low": {{Provider: "anthropic", Model: "claude-haiku-4-5"}},
	})
	r.SetExcluded("anthropic", "ANTHROPIC_API_KEY not set")

	// Re-probe succeeds.
	r.SetReachable("anthropic", true, []string{"claude-haiku-4-5"}, "")

	snap := r.Snapshot()["anthropic"]
	if snap.Excluded {
		t.Error("Excluded flag should clear after a successful probe (operator added the key)")
	}
	if !snap.Reachable {
		t.Error("Reachable should be true after successful probe")
	}
}

func TestSnapshot_IsACopy(t *testing.T) {
	// Snapshot's job is operator observability — callers should
	// not be able to mutate resolver state by writing to the
	// returned map. Verifies the deep-copy behaviour.
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	snap := r.Snapshot()
	snap["fake"] = Availability{Reachable: true}
	if _, ok := r.Snapshot()["fake"]; ok {
		t.Error("Snapshot mutation leaked back into resolver state")
	}
}

// ---- v0.8.2 user_tier overlay tests ----

// freeTierOverlay is a typical "free" user-tier policy: gemini-free +
// ollama-local only. Anthropic and DeepSeek are NOT in the priority,
// so any agent with agent.Providers including only those will refuse
// for free users (option A).
func freeTierOverlay() *UserTierOverlay {
	return &UserTierOverlay{
		Name:             "free",
		ProviderPriority: []string{"gemini", "ollama-local"},
		Tiers: map[string][]Candidate{
			"low":    {{Provider: "gemini", Model: "gemini-2.0-flash"}, {Provider: "ollama-local", Model: "llama-local"}},
			"middle": {{Provider: "gemini", Model: "gemini-2.0-flash"}, {Provider: "ollama-local", Model: "llama-local"}},
			"high":   {{Provider: "gemini", Model: "gemini-2.5-pro"}},
		},
		FallbackOnError: false, // free tier doesn't cascade — cost cap
	}
}

// highTierOverlay is the opposite end: anthropic-only, premium models.
func highTierOverlay() *UserTierOverlay {
	return &UserTierOverlay{
		Name:                "high",
		ProviderPriority:    []string{"anthropic"},
		Tiers:               nil, // falls through to library tiers for the anthropic candidates
		FallbackOnError:     true,
		MaxFallbackAttempts: 3,
	}
}

// TestForceProbe_NoCallbackIsNoOp pins the nil-safe contract: a
// resolver without SetForceProbeCallback called returns immediately
// from ForceProbe rather than panicking. Tests + simple consumers
// can call ForceProbe unconditionally.
func TestForceProbe_NoCallbackIsNoOp(t *testing.T) {
	r := NewResolver(nil, nil)
	// Must not panic. No assertion on side effects — the contract is
	// just "safe to call."
	r.ForceProbe(context.Background())
}

// TestForceProbe_InvokesRegisteredCallback — when a callback is
// registered, ForceProbe calls it with the supplied ctx.
func TestForceProbe_InvokesRegisteredCallback(t *testing.T) {
	r := NewResolver(nil, nil)
	called := false
	var receivedCtx context.Context
	r.SetForceProbeCallback(func(ctx context.Context) {
		called = true
		receivedCtx = ctx
	})

	ctx := context.WithValue(context.Background(), struct{ k int }{1}, "test")
	r.ForceProbe(ctx)
	if !called {
		t.Error("callback not invoked")
	}
	if receivedCtx == nil {
		t.Error("callback got nil ctx")
	}
}

// TestForceProbe_ReplacingCallbackUsesLatest — SetForceProbeCallback
// replaces any prior registration. The latest fn is what ForceProbe
// invokes.
func TestForceProbe_ReplacingCallbackUsesLatest(t *testing.T) {
	r := NewResolver(nil, nil)
	old := 0
	new := 0
	r.SetForceProbeCallback(func(ctx context.Context) { old++ })
	r.SetForceProbeCallback(func(ctx context.Context) { new++ })
	r.ForceProbe(context.Background())
	if old != 0 {
		t.Errorf("old callback called %d times; expected 0 (should have been replaced)", old)
	}
	if new != 1 {
		t.Errorf("new callback called %d times; expected 1", new)
	}
}

// ---- MarkRateLimited tests (v0.12.7+) ----

// TestMarkRateLimited_SelfRecoversAfterCooldown — once the cooldown
// expires (RateLimitedUntil <= now) the model is available again
// WITHOUT any probe running. The expiry check is read-only in
// isAvailableLocked; no rewrite needed.
func TestMarkRateLimited_SelfRecoversAfterCooldown(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	// 1ns cooldown — instantly expires.
	r.MarkRateLimited("deepseek", "deepseek-v4-flash", 1*time.Nanosecond)
	// Sleep a touch to ensure now > RateLimitedUntil.
	time.Sleep(2 * time.Millisecond)

	d, err := r.Resolve(AgentRequest{Name: "agent-x", Tier: "low"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if d.Provider != "deepseek" || d.Model != "deepseek-v4-flash" {
		t.Errorf("expected self-recovery to deepseek-v4-flash; got %s/%s", d.Provider, d.Model)
	}
	// Snapshot the model — the RateLimited flag stays true in the
	// stored record (we don't rewrite on expiry); the check is
	// transparent based on time. Documenting the invariant.
	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if !snap.RateLimited {
		t.Error("RateLimited flag should still be set in the stored record (read-only expiry)")
	}
}

// TestMarkRateLimited_IndependentOfStalled — Stalled and RateLimited
// are independent flags. A model with both set is unavailable;
// clearing one leaves the other in effect.
func TestMarkRateLimited_IndependentOfStalled(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	r.MarkStalled("deepseek", "deepseek-v4-flash", "test 5xx")
	r.MarkRateLimited("deepseek", "deepseek-v4-flash", 1*time.Hour)

	// Both flags set → unavailable.
	d, _ := r.Resolve(AgentRequest{Name: "agent-x", Tier: "low"})
	if d.Provider == "deepseek" && d.Model == "deepseek-v4-flash" {
		t.Error("model with both Stalled+RateLimited should be unavailable")
	}

	// Clear stall only — rate-limit still in effect → still unavailable.
	r.ClearStall("deepseek", "deepseek-v4-flash")
	d, _ = r.Resolve(AgentRequest{Name: "agent-x", Tier: "low"})
	if d.Provider == "deepseek" && d.Model == "deepseek-v4-flash" {
		t.Error("ClearStall on a still-rate-limited model should not restore availability")
	}

	// Verify the matrix state directly: Stalled cleared, RateLimited
	// still set.
	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if snap.Stalled {
		t.Error("Stalled should be cleared after ClearStall")
	}
	if !snap.RateLimited {
		t.Error("RateLimited should remain set after ClearStall")
	}
}

// TestMarkRateLimited_SetReachableClearsStallButPreservesActiveCooldown —
// the periodic probe represents "we just talked to this provider's
// /v1/models endpoint successfully." Stalled clears (the model came
// back from the wire, so runtime feedback was transient) but an
// active RateLimited cooldown DOES NOT clear: the listing endpoint
// and the inference endpoint have separate quotas at most providers,
// so a list success doesn't imply inference quota recovery.
//
// This pins the v0.12.7+ behavior; pre-fix, SetReachable wiped both
// flags, which created a real production hazard — under a 429 storm
// the probe could clear the cooldown mid-window and the next run
// would immediately 429 again.
func TestMarkRateLimited_SetReachableClearsStallButPreservesActiveCooldown(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	r.MarkStalled("deepseek", "deepseek-v4-flash", "test 5xx")
	r.MarkRateLimited("deepseek", "deepseek-v4-flash", 1*time.Hour)

	// Probe-style re-set with the model listed.
	r.SetReachable("deepseek", true, []string{"deepseek-v4-flash", "deepseek-v4-pro"}, "")

	// Stalled IS cleared. RateLimited (still 1h in the future) is NOT.
	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if snap.Stalled {
		t.Error("Stalled should be cleared by SetReachable (model re-listed)")
	}
	if !snap.RateLimited {
		t.Error("RateLimited should NOT be cleared by SetReachable (cooldown still active)")
	}

	// Resolve should fall through to the next candidate, not pick the
	// still-rate-limited deepseek.
	d, _ := r.Resolve(AgentRequest{Name: "agent-x", Tier: "low"})
	if d.Provider == "deepseek" {
		t.Errorf("expected fallthrough past still-cooldown model; got %s/%s", d.Provider, d.Model)
	}
}

// TestMarkRateLimited_SetReachableClearsExpiredCooldown — companion
// to the above. When the cooldown has already expired by the time
// the probe runs, the new ModelStatus literal naturally has no
// RateLimited carry-forward (the condition `prev.RateLimitedUntil >
// now` is false). The model returns to the pool cleanly.
func TestMarkRateLimited_SetReachableClearsExpiredCooldown(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	// Cooldown that expires immediately.
	r.MarkRateLimited("deepseek", "deepseek-v4-flash", 1*time.Nanosecond)
	time.Sleep(2 * time.Millisecond)

	r.SetReachable("deepseek", true, []string{"deepseek-v4-flash"}, "")

	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if snap.RateLimited {
		t.Error("expired RateLimited cooldown should clear on re-probe")
	}
}

// TestMarkRateLimited_DefaultCooldownUsedWhenZeroPassed — passing 0
// for retryAfter uses defaultRateLimitCooldown (30s).
func TestMarkRateLimited_DefaultCooldownUsedWhenZeroPassed(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	before := time.Now()
	r.MarkRateLimited("deepseek", "deepseek-v4-flash", 0)
	after := time.Now()

	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if !snap.RateLimited {
		t.Fatal("RateLimited not set")
	}
	// RateLimitedUntil should be in [before+30s, after+30s].
	wantLower := before.Add(30 * time.Second)
	wantUpper := after.Add(30 * time.Second).Add(100 * time.Millisecond)
	if snap.RateLimitedUntil.Before(wantLower) || snap.RateLimitedUntil.After(wantUpper) {
		t.Errorf("RateLimitedUntil = %v, want approximately %v (default 30s)",
			snap.RateLimitedUntil, wantLower)
	}
}

// TestMarkRateLimited_ConcurrentWritesSafe pins the concurrency
// contract: many goroutines calling MarkRateLimited on the same
// model simultaneously do not panic and produce a consistent
// final state. The implementation holds r.mu.Lock() across the
// read-modify-write so last-writer-wins by mutex ordering.
//
// At x1000 load this is the actual access pattern — N parallel
// failing runs all hit MarkRateLimited on the same (provider, model)
// at roughly the same moment.
//
// Pinning current behavior: the LAST cooldown written wins (not the
// max). If a future call passes a 1s cooldown after a 30s call landed,
// the model becomes available 29 seconds early. Acceptable for now —
// production callers all pass 0 (use default 30s) so they're identical.
// If we ever thread real Retry-After values through, consider switching
// to max() semantics here.
func TestMarkRateLimited_ConcurrentWritesSafe(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	const goroutines = 50
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.MarkRateLimited("deepseek", "deepseek-v4-flash", 30*time.Second)
		}()
	}
	wg.Wait()

	// All N writes complete without panic; the final state has
	// RateLimited=true and a future RateLimitedUntil.
	snap := r.Snapshot()["deepseek"].Models["deepseek-v4-flash"]
	if !snap.RateLimited {
		t.Error("RateLimited should be set after concurrent writes")
	}
	if !snap.RateLimitedUntil.After(time.Now()) {
		t.Errorf("RateLimitedUntil = %v should be in the future after concurrent writes",
			snap.RateLimitedUntil)
	}
}
