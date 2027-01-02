package resolve

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestResolve is the decision table of Resolve: matrix state + request in,
// one (provider, model) or one sentinel error out. A new routing rule gets a
// row here; a test of its own only when it observes something else (the
// snapshot, a log line, a race).
func TestResolve(t *testing.T) {
	const (
		flash = "deepseek/deepseek-v4-flash" // the fixture's first "low" candidate
		gemma = "ollama-local/gemma4:9b"     // its second
		opus  = "anthropic/claude-opus-4-7"
	)
	low := AgentRequest{Name: "a", Tier: "low"}
	with := func(r AgentRequest, f func(*AgentRequest)) AgentRequest { f(&r); return r }
	tier := func(name string, f func(*AgentRequest)) AgentRequest {
		return with(AgentRequest{Name: "a", Tier: name}, f)
	}
	pinOpus := AgentRequest{Name: "a", PinProvider: "anthropic", PinModel: "claude-opus-4-7", Effort: "medium"}
	keyable := func(ids ...string) func(*AgentRequest) {
		return func(r *AgentRequest) {
			r.KeyableProviders = map[string]bool{}
			for _, id := range ids {
				r.KeyableProviders[id] = true
			}
		}
	}
	busy := func(w map[string]time.Duration, eligible func(p, m string) bool) AgentRequest {
		return tier("middle", func(r *AgentRequest) {
			r.QueueWait, r.SwitchAfter, r.Eligible = waits(w), 20*time.Second, eligible
		})
	}
	stalled := func(p, m string) func(*Resolver) { return func(r *Resolver) { r.MarkStalled(p, m, "5xx") } }
	down := func(ids ...string) func(*Resolver) {
		return func(r *Resolver) {
			for _, id := range ids {
				r.SetProviderReachable(id, false)
			}
		}
	}
	listed := func(p string, models ...string) func(*Resolver) {
		return func(r *Resolver) { r.SetReachable(p, true, models, "") }
	}
	// Reachable before any model is known: the matrix has no entry for it yet.
	gemini := func(r *Resolver) {
		r.SetProviderReachable("gemini", true)
		r.SeedModel("gemini", "gemini-2.0-flash")
	}

	tests := []struct {
		name       string
		setup      func(*Resolver) // applied to the fully seeded library
		req        AgentRequest
		want       string // provider/model
		wantEffort string
		wantErr    error
		passedOver []string // prefixes, in order
	}{
		// Library order and availability.
		{name: "first in library priority", req: low, want: flash},
		{name: "stalled model is skipped", setup: stalled("deepseek", "deepseek-v4-flash"), req: low, want: gemma},
		{name: "unreachable provider is skipped", setup: down("deepseek"), req: low, want: gemma},
		{name: "excluded provider is skipped", setup: func(r *Resolver) { r.SetExcluded("deepseek", "no key") }, req: low, want: gemma},
		{name: "rate-limited model is skipped", setup: func(r *Resolver) { r.MarkRateLimited("deepseek", "deepseek-v4-flash", time.Hour) }, req: low, want: gemma},
		{name: "rate limit on an unknown provider changes nothing", setup: func(r *Resolver) { r.MarkRateLimited("ghost", "m", time.Hour) }, req: low, want: flash},
		{name: "a probe that relists the model clears its stall", setup: func(r *Resolver) {
			r.MarkStalled("deepseek", "deepseek-v4-flash", "5xx")
			r.SetReachable("deepseek", true, []string{"deepseek-v4-flash"}, "")
		}, req: low, want: flash},
		{name: "every candidate stalled", setup: func(r *Resolver) {
			_, tiers := fixtureLibrary()
			for _, c := range tiers["low"] {
				r.MarkStalled(c.Provider, c.Model, "5xx")
			}
		}, req: low, wantErr: ErrTierUnavailable},
		{name: "every provider unreachable", setup: down("anthropic", "openai", "deepseek", "ollama-local"), req: low, wantErr: ErrTierUnavailable},
		{name: "tier the library does not define", req: AgentRequest{Name: "a", Tier: "nope"}, wantErr: ErrTierUnavailable},

		// Pins.
		{name: "pin returned as requested", req: pinOpus, want: opus, wantEffort: "medium"},
		{name: "pin stalled", setup: stalled("anthropic", "claude-opus-4-7"), req: pinOpus, wantErr: ErrPinUnavailable},
		{name: "pin unreachable", setup: down("anthropic"), req: pinOpus, wantErr: ErrPinUnavailable},
		{name: "pin rate-limited", setup: func(r *Resolver) { r.MarkRateLimited("anthropic", "claude-opus-4-7", time.Hour) }, req: pinOpus, wantErr: ErrPinUnavailable},

		// Malformed requests.
		{name: "no agent name", req: AgentRequest{Tier: "low"}, wantErr: ErrInvalidArgument},
		{name: "neither pin nor tier", req: AgentRequest{Name: "a"}, wantErr: ErrInvalidArgument},
		{name: "half a pin", req: AgentRequest{Name: "a", PinProvider: "anthropic"}, wantErr: ErrInvalidArgument},

		// The agent's own lists replace the library's.
		{name: "agent providers", req: tier("middle", func(r *AgentRequest) { r.Providers, r.Effort = []string{"anthropic", "openai"}, "high" }),
			want: "anthropic/claude-sonnet-4-6", wantEffort: "high"},
		{name: "agent models", req: tier("high", func(r *AgentRequest) {
			r.Models = map[string][]Candidate{"high": {{Provider: "anthropic", Model: "claude-opus-4-7"}}}
		}), want: opus},

		// User tier: its order, met with the agent's own lists; no overlap is a
		// policy refusal (ErrTierAgentNotAvailable), never an outage.
		{name: "user tier order", setup: gemini, req: tier("low", func(r *AgentRequest) { r.UserTier = freeTierOverlay() }), want: "gemini/gemini-2.0-flash"},
		{name: "user tier met with agent providers", req: tier("middle", func(r *AgentRequest) {
			r.UserTier, r.Providers = highTierOverlay(), []string{"anthropic"}
			r.UserTier.ProviderPriority = []string{"deepseek", "anthropic"}
		}), want: "anthropic/claude-sonnet-4-6"},
		{name: "user tier without the agent's providers", setup: gemini, req: tier("middle", func(r *AgentRequest) {
			r.UserTier, r.Providers = freeTierOverlay(), []string{"anthropic"}
		}), wantErr: ErrTierAgentNotAvailable},
		{name: "user tier without the agent's models", req: tier("middle", func(r *AgentRequest) {
			r.UserTier = freeTierOverlay()
			r.Models = map[string][]Candidate{"middle": {{Provider: "anthropic", Model: "claude-sonnet-4-6"}}}
		}), wantErr: ErrTierAgentNotAvailable},
		{name: "user tier with no candidates uses the library's", req: tier("high", func(r *AgentRequest) { r.UserTier = highTierOverlay() }), want: opus},

		// "ollama" and "ollama-local" are separate providers.
		{name: "hosted ollama first", setup: listed("ollama", "kimi-k2.6"), req: ollamaBoth(), want: "ollama/kimi-k2.6"},
		{name: "hosted ollama stalled leaves the local one", setup: func(r *Resolver) {
			listed("ollama", "kimi-k2.6")(r)
			r.MarkStalled("ollama", "kimi-k2.6", "503")
		}, req: ollamaBoth(), want: gemma},

		// Operator-key restriction. Each row's answer differs from the
		// unrestricted one, so a filter that does nothing fails.
		{name: "only the keyable provider", req: with(low, keyable("openai")), want: "openai/gpt-5.4-mini"},
		{name: "no candidate is keyable", req: with(low, keyable("ghost")), wantErr: ErrOperatorKeyRestricted},
		{name: "nothing is keyable", req: with(low, keyable()), wantErr: ErrOperatorKeyRestricted},
		{name: "a pin is not filtered", req: with(pinOpus, keyable("deepseek")), want: opus, wantEffort: "medium"},

		// Model permission.
		{name: "refused model is skipped", req: tier("low", func(r *AgentRequest) {
			r.Permitted = func(_, m string) bool { return m != "deepseek-v4-flash" }
		}), want: gemma},
		{name: "every model refused", req: tier("low", func(r *AgentRequest) {
			r.Permitted = func(string, string) bool { return false }
		}), wantErr: ErrModelNotPermitted},

		// Model patterns.
		{name: "pattern takes the listed snapshot", setup: listed("anthropic", "claude-haiku-4-5-20251001"),
			req: patternReq("a", "anthropic", "claude-haiku-*"), want: "anthropic/claude-haiku-4-5-20251001"},
		{name: "pattern takes the newest generation", setup: listed("anthropic", "claude-sonnet-5", "claude-sonnet-4-6", "claude-sonnet-4-5-20250929"),
			req: patternReq("a", "anthropic", "claude-sonnet-*"), want: "anthropic/claude-sonnet-5"},
		{name: "anthropic: bare major beats its snapshot", setup: listed("anthropic", "claude-sonnet-5", "claude-sonnet-5-20260101"),
			req: patternReq("a", "anthropic", "claude-sonnet-*"), want: "anthropic/claude-sonnet-5"},
		{name: "others: snapshot beats the bare name", setup: listed("openai", "gpt-5.4", "gpt-5.4-20260101"),
			req: patternReq("a", "openai", "gpt-5.4*"), want: "openai/gpt-5.4-20260101"},
		{name: "pattern without a match moves on", req: tier("low", func(r *AgentRequest) {
			r.Providers = []string{"anthropic", "deepseek"}
			r.Models = map[string][]Candidate{"low": {{Provider: "anthropic", ModelPattern: "nope-*"}, {Provider: "deepseek", Model: "deepseek-v4-flash"}}}
		}), want: flash},
		{name: "pattern without a match, alone", req: patternReq("a", "anthropic", "nope-*"), wantErr: ErrTierUnavailable},
		{name: "pinned pattern", setup: listed("anthropic", "claude-haiku-4-5-20251001", "claude-haiku-5-20260101"),
			req:  AgentRequest{Name: "a", PinProvider: "anthropic", PinModelPattern: "claude-haiku-*", Effort: "high"},
			want: "anthropic/claude-haiku-5-20260101", wantEffort: "high"},
		{name: "pinned pattern without a match", req: AgentRequest{Name: "a", PinProvider: "anthropic", PinModelPattern: "nope-*"}, wantErr: ErrPinUnavailable},

		// Queue-aware choice ("middle": deepseek, ollama-local, openai, anthropic).
		{name: "busy candidate passed over", req: busy(map[string]time.Duration{"deepseek": 45 * time.Second}, nil),
			want: "ollama-local/qwen3.6:27b", passedOver: []string{"deepseek/deepseek-v4-pro ~45s"}},
		{name: "a wait of exactly SwitchAfter stays", req: busy(map[string]time.Duration{"deepseek": 20 * time.Second}, nil), want: "deepseek/deepseek-v4-pro"},
		{name: "all busy: shortest wait, earliest on a tie", req: busy(map[string]time.Duration{
			"deepseek": 90 * time.Second, "ollama-local": 60 * time.Second, "openai": 30 * time.Second, "anthropic": 30 * time.Second}, nil),
			want: "openai/gpt-5.4", passedOver: []string{"deepseek/", "ollama-local/", "anthropic/"}},
		{name: "free but stalled is not chosen", setup: stalled("ollama-local", "qwen3.6:27b"),
			req: busy(map[string]time.Duration{"deepseek": time.Minute}, nil), want: "openai/gpt-5.4", passedOver: []string{"deepseek/"}},
		{name: "free but ineligible is not chosen", req: busy(map[string]time.Duration{"deepseek": 45 * time.Second},
			func(p, _ string) bool { return p != "ollama-local" }), want: "openai/gpt-5.4", passedOver: []string{"deepseek/"}},
		{name: "busy but the only eligible one", req: busy(map[string]time.Duration{"deepseek": 45 * time.Second},
			func(p, _ string) bool { return p == "deepseek" }), want: "deepseek/deepseek-v4-pro"},
		{name: "none eligible: the first available", req: busy(map[string]time.Duration{"deepseek": 45 * time.Second},
			func(string, string) bool { return false }), want: "deepseek/deepseek-v4-pro"},
	}
	sentinels := []error{ErrInvalidArgument, ErrPinUnavailable, ErrTierUnavailable, ErrTierAgentNotAvailable, ErrOperatorKeyRestricted, ErrModelNotPermitted}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			priority, tiers := fixtureLibrary()
			r := NewResolver(priority, tiers)
			seedAll(t, r, tiers)
			if tc.setup != nil {
				tc.setup(r)
			}
			dec, err := r.Resolve(tc.req)
			if tc.wantErr != nil {
				// Callers map each sentinel to its own status, so exactly one matches.
				for _, s := range sentinels {
					if errors.Is(err, s) != (s == tc.wantErr) {
						t.Errorf("err = %v; errors.Is(%v) = %v", err, s, errors.Is(err, s))
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := dec.Provider + "/" + dec.Model; got != tc.want || dec.Effort != tc.wantEffort {
				t.Errorf("decision = %s effort %q, want %s effort %q", got, dec.Effort, tc.want, tc.wantEffort)
			}
			if !slices.EqualFunc(dec.PassedOver, tc.passedOver, strings.HasPrefix) {
				t.Errorf("passed over = %v, want %v", dec.PassedOver, tc.passedOver)
			}
		})
	}
}

// ollamaBoth offers the hosted provider first, then the local one.
func ollamaBoth() AgentRequest {
	return AgentRequest{Name: "a", Tier: "low", Providers: []string{"ollama", "ollama-local"}, Models: map[string][]Candidate{
		"low": {{Provider: "ollama", Model: "kimi-k2.6"}, {Provider: "ollama-local", Model: "gemma4:9b"}}}}
}
