package resolve

import (
	"errors"
	"testing"
	"time"
)

func keyFeedbackResolver() *Resolver {
	r := NewResolver([]string{"p"}, map[string][]Candidate{
		"middle":  {{Provider: "p", Model: "m-1"}},
		"pattern": {{Provider: "p", ModelPattern: "m-*"}},
	})
	r.SetReachable("p", true, []string{"m-1"}, "")
	return r
}

func resolveAs(r *Resolver, owner, tier string) error {
	req := AgentRequest{Name: "a", Tier: tier}
	if owner != "" {
		req.KeyOwners = map[string]string{"p": owner}
	}
	_, err := r.Resolve(req)
	return err
}

// Each key's failures hold back that key's runs only, whichever key met them,
// for a concrete candidate and a pattern alike.
func TestKeyFeedback_HoldsBackOnlyTheKeyThatMetIt(t *testing.T) {
	marks := map[string]func(r *Resolver, owner string){
		"rate limit": func(r *Resolver, o string) { r.MarkRateLimitedFor(o, "p", "m-1", time.Minute) },
		"stall":      func(r *Resolver, o string) { r.MarkStalledFor(o, "p", "m-1", "boom") },
	}
	owners := []string{"", "tenant-a", "tenant-b"}
	for name, mark := range marks {
		for _, tier := range []string{"middle", "pattern"} {
			for _, failed := range owners {
				r := keyFeedbackResolver()
				mark(r, failed)
				for _, caller := range owners {
					err := resolveAs(r, caller, tier)
					if caller == failed && !errors.Is(err, ErrTierUnavailable) {
						t.Errorf("%s/%s on key %q: its own runs resolve (err=%v), want unavailable", name, tier, failed, err)
					}
					if caller != failed && err != nil {
						t.Errorf("%s/%s on key %q held back key %q: %v", name, tier, failed, caller, err)
					}
				}
			}
		}
	}
}

func TestKeyFeedback_PinnedPatternUsesTheCallersKey(t *testing.T) {
	r := keyFeedbackResolver()
	r.MarkRateLimited("p", "m-1", time.Minute)
	req := AgentRequest{Name: "a", PinProvider: "p", PinModelPattern: "m-*"}
	if _, err := r.Resolve(req); !errors.Is(err, ErrPinUnavailable) {
		t.Fatalf("operator key: err = %v, want ErrPinUnavailable", err)
	}
	req.KeyOwners = map[string]string{"p": "tenant-a"}
	if _, err := r.Resolve(req); err != nil {
		t.Fatalf("own key: %v", err)
	}
}

// An own key does not reach a provider that is down, or a model it does not
// list: those are true for every key.
func TestKeyFeedback_OwnKeyDoesNotOverrideTheProbe(t *testing.T) {
	r := keyFeedbackResolver()
	r.SetReachable("p", false, nil, "down")
	if err := resolveAs(r, "tenant-a", "middle"); !errors.Is(err, ErrTierUnavailable) {
		t.Fatalf("unreachable provider: err = %v", err)
	}
	r.SetReachable("p", true, []string{"other"}, "")
	if err := resolveAs(r, "tenant-a", "middle"); !errors.Is(err, ErrTierUnavailable) {
		t.Fatalf("unlisted model: err = %v", err)
	}
}

func TestKeyFeedback_ClearedBySuccessProbeAndTime(t *testing.T) {
	r := keyFeedbackResolver()
	r.MarkStalledFor("a", "p", "m-1", "boom")
	r.ClearStallFor("b", "p", "m-1")
	if resolveAs(r, "a", "middle") == nil {
		t.Fatal("another key's success cleared this key's stall")
	}
	r.ClearStallFor("a", "p", "m-1")
	if err := resolveAs(r, "a", "middle"); err != nil {
		t.Fatalf("own success did not clear the stall: %v", err)
	}

	r.MarkStalledFor("a", "p", "m-1", "boom")
	r.SetReachable("p", true, []string{"m-1"}, "")
	if err := resolveAs(r, "a", "middle"); err != nil {
		t.Fatalf("a probe listing the model did not clear the stall: %v", err)
	}
	// As for the operator's key, a probe says nothing about inference quota.
	r.MarkRateLimitedFor("a", "p", "m-1", time.Minute)
	r.SetReachable("p", true, []string{"m-1"}, "")
	if resolveAs(r, "a", "middle") == nil {
		t.Fatal("a probe cleared a live rate-limit cooldown")
	}

	r.MarkRateLimitedFor("a", "p", "m-1", time.Nanosecond)
	time.Sleep(time.Millisecond)
	if err := resolveAs(r, "a", "middle"); err != nil {
		t.Fatalf("the cooldown did not run out: %v", err)
	}
	if r.HasFeedback("p") {
		t.Error("HasFeedback still true after the cooldown ran out")
	}
	r.MarkStalledFor("b", "p", "m-1", "boom")
	if n := len(r.keyFeedback); n != 1 {
		t.Errorf("%d entries kept, want 1: entries that ran out must be dropped", n)
	}
}

func TestKeyFeedback_SnapshotForShowsTheCallersKey(t *testing.T) {
	r := keyFeedbackResolver()
	r.MarkRateLimited("p", "m-1", time.Minute)
	r.MarkStalledFor("a", "p", "m-1", "boom")
	own := r.SnapshotFor(map[string]string{"p": "a"})["p"].Models["m-1"]
	if !own.Stalled || own.RateLimited || !own.Listed || own.LastError != "boom" {
		t.Errorf("own view = %+v, want its stall and not the operator's rate limit", own)
	}
	op := r.Snapshot()["p"].Models["m-1"]
	if op.Stalled || !op.RateLimited {
		t.Errorf("operator view = %+v, want its rate limit and not the tenant's stall", op)
	}
}

// The server looks up whose key a run uses only for a provider that has
// feedback, so a missed one resolves the run as if nothing had failed.
func TestHasFeedback_AnyKeysLiveFailureOnThatProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		mark func(r *Resolver)
		want bool
	}{
		"nothing failed":                    {func(*Resolver) {}, false},
		"the operator's key stalled":        {func(r *Resolver) { r.MarkStalled("p", "m-1", "boom") }, true},
		"the operator's key cools down":     {func(r *Resolver) { r.MarkRateLimited("p", "m-1", time.Minute) }, true},
		"the operator's cooldown ran out":   {func(r *Resolver) { r.MarkRateLimited("p", "m-1", time.Nanosecond) }, false},
		"a tenant's key stalled":            {func(r *Resolver) { r.MarkStalledFor("a", "p", "m-1", "boom") }, true},
		"a tenant's key cools down":         {func(r *Resolver) { r.MarkRateLimitedFor("a", "p", "m-1", time.Minute) }, true},
		"a tenant's key on another":         {func(r *Resolver) { r.MarkStalledFor("a", "q", "m-1", "boom") }, false},
		"the operator's success cleared it": {func(r *Resolver) { r.MarkStalled("p", "m-1", "boom"); r.ClearStallFor("", "p", "m-1") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := keyFeedbackResolver()
			tc.mark(r)
			time.Sleep(time.Microsecond) // past the nanosecond cooldown
			if got := r.HasFeedback("p"); got != tc.want {
				t.Errorf("HasFeedback = %v, want %v", got, tc.want)
			}
		})
	}
	if keyFeedbackResolver().HasFeedback("unknown") {
		t.Error("a provider nobody registered has feedback")
	}
}

// A provider that names no wait still cools the tenant's key for the default.
func TestKeyFeedback_ACooldownWithNoWaitTakesTheDefault(t *testing.T) {
	r := keyFeedbackResolver()
	before := time.Now()
	r.MarkRateLimitedFor("a", "p", "m-1", 0)
	st := r.SnapshotFor(map[string]string{"p": "a"})["p"].Models["m-1"]
	if !st.RateLimited || st.RateLimitedUntil.Before(before.Add(defaultRateLimitCooldown)) {
		t.Errorf("own view = %+v, want a cooldown of %s", st, defaultRateLimitCooldown)
	}
}

// A tenant's own provider shares nothing with the operator's of the same id:
// neither its model list nor what other tenants met on theirs.
func TestSnapshotFor_ATenantsOwnProviderShowsOnlyItsOwnCalls(t *testing.T) {
	r := keyFeedbackResolver()
	r.MarkStalledFor(OwnProviderOwner("acme"), "p", "mine", "boom")
	r.MarkStalledFor(OwnProviderOwner("globex"), "p", "theirs", "boom")
	r.MarkStalledFor(OwnProviderOwner("acme"), "q", "elsewhere", "boom")
	p := r.SnapshotFor(map[string]string{"p": OwnProviderOwner("acme")})["p"]
	if p.Excluded || !p.Reachable || !p.OwnKeyOnly {
		t.Errorf("availability = %+v, want usable on its own key only", p)
	}
	if len(p.Models) != 1 || !p.Models["mine"].Stalled {
		t.Errorf("models = %+v, want only the model acme itself called", p.Models)
	}
	if op := r.SnapshotFor(map[string]string{"p": ""})["p"]; op.OwnKeyOnly || !op.Models["m-1"].Listed {
		t.Errorf("with the operator's key = %+v, want the operator's own view", op)
	}
}

// A provider the operator has no key for serves a run with its own key, and is
// excluded for every other.
func TestOwnKeyOnly_ServesOnlyARunWithItsOwnKey(t *testing.T) {
	r := NewResolver([]string{"p", "q"}, map[string][]Candidate{
		"middle":  {{Provider: "p", Model: "m-1"}, {Provider: "q", Model: "n-1"}},
		"pattern": {{Provider: "p", ModelPattern: "m-*"}, {Provider: "q", Model: "n-1"}},
	})
	r.SetOwnKeyOnly("p", "P_API_KEY not set")
	r.SetReachable("q", true, []string{"n-1"}, "")
	provider := func(owner, tier string) string {
		t.Helper()
		req := AgentRequest{Name: "a", Tier: tier}
		if owner != "" {
			req.KeyOwners = map[string]string{"p": owner}
		}
		dec, err := r.Resolve(req)
		if err != nil {
			t.Fatal(err)
		}
		return dec.Provider
	}
	if got := provider("a", "middle"); got != "p" {
		t.Errorf("with its own key: %s, want p", got)
	}
	if got := provider("", "middle"); got != "q" {
		t.Errorf("without: %s, want q", got)
	}
	if got := provider("a", "pattern"); got != "q" {
		t.Errorf("a pattern on an unprobed provider: %s, want it passed over for q", got)
	}
	r.MarkStalledFor("a", "p", "m-1", "404")
	if got := provider("a", "middle"); got != "q" {
		t.Errorf("after its own stall: %s, want q", got)
	}
	if got := provider("b", "middle"); got != "p" {
		t.Errorf("another key after that stall: %s, want p", got)
	}
	// A probe that runs (the operator set the key) ends the state.
	r.SetReachable("p", false, nil, "down")
	if r.OwnKeyOnly("p") || provider("b", "middle") != "q" {
		t.Error("a probed provider is still treated as own-key only")
	}
}

// A provider that refused the operator's key serves a run with its own key, by
// name and by a pattern over the last list, and nobody else.
func TestKeyRefused_ServesOnlyARunWithItsOwnKey(t *testing.T) {
	r := keyFeedbackResolver()
	r.MarkStalled("p", "unlisted", "404 on the operator's key")
	r.SetKeyRefused("p", "401")
	for _, tier := range []string{"middle", "pattern"} {
		if err := resolveAs(r, "a", tier); err != nil {
			t.Errorf("%s with its own key: %v", tier, err)
		}
		if err := resolveAs(r, "", tier); !errors.Is(err, ErrTierUnavailable) {
			t.Errorf("%s on the operator's key: err = %v, want ErrTierUnavailable", tier, err)
		}
	}
	r.MarkStalledFor("a", "p", "m-1", "404")
	if resolveAs(r, "a", "middle") == nil || resolveAs(r, "b", "middle") != nil {
		t.Error("a stall on one own key must hold back that key alone")
	}
	own := r.SnapshotFor(map[string]string{"p": "a"})["p"]
	if !own.Reachable || own.LastError != "" || !own.Models["m-1"].Stalled || own.Models["unlisted"] != (ModelStatus{Listed: true}) {
		t.Errorf("own view = %+v, want it reachable with its own stall", own)
	}
	if op := r.Snapshot()["p"]; op.Reachable || op.LastError != "401" {
		t.Errorf("operator view = %+v, want it unreachable with the reason", op)
	}
	// Any later probe result replaces the refusal.
	r.SetReachable("p", false, nil, "down")
	if r.OwnKeyDecides("p") || resolveAs(r, "b", "middle") == nil {
		t.Error("a provider that is down is still tried on an own key")
	}
}

// Refused at the first probe, a provider has no list: a named model is tried,
// a pattern has nothing to match.
func TestKeyRefused_BeforeAnyListTriesNamedModelsOnly(t *testing.T) {
	r := NewResolver([]string{"p"}, map[string][]Candidate{
		"middle":  {{Provider: "p", Model: "m-1"}},
		"pattern": {{Provider: "p", ModelPattern: "m-*"}},
	})
	r.SetKeyRefused("p", "401")
	if err := resolveAs(r, "a", "middle"); err != nil {
		t.Errorf("a named model: %v", err)
	}
	if err := resolveAs(r, "a", "pattern"); !errors.Is(err, ErrTierUnavailable) {
		t.Errorf("a pattern: err = %v, want ErrTierUnavailable", err)
	}
}
