package resolve

import (
	"errors"
	"fmt"
	"testing"
)

func libraryResolver(priority []string, tiers map[string][]Candidate) *Resolver {
	r := NewResolver(priority, tiers)
	for _, p := range []string{"a", "b", "c"} {
		r.SetReachable(p, true, []string{"m1", "m2"}, "")
	}
	return r
}

// A tenant with no configuration of its own must resolve exactly as before:
// the same tables give the same decision, cascade and error whether they are
// the resolver's own or carried by the request.
func TestLibrary_ResolvesAsTheResolversOwnTables(t *testing.T) {
	tiers := map[string][]Candidate{
		"low":    {{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}},
		"middle": {{Provider: "b", Model: "m2"}, {Provider: "a", Model: "m2"}, {Provider: "c", ModelPattern: "m*"}},
		"high":   {{Provider: "x", Model: "none"}},
	}
	priorities := [][]string{nil, {"a", "b"}, {"c", "b", "a"}, {"x"}}
	overlays := []*UserTierOverlay{nil, {Name: "free", ProviderPriority: []string{"b"}},
		{Name: "own", ProviderPriority: []string{"a", "c"}, Tiers: map[string][]Candidate{"low": {{Provider: "c", Model: "m1"}}}}, {Name: "bare"}}
	n := 0
	for _, prio := range priorities {
		own, bare := libraryResolver(prio, tiers), libraryResolver([]string{"zzz"}, nil)
		for _, ut := range overlays {
			for _, provs := range [][]string{nil, {"b", "a"}, {"c"}} {
				for _, tier := range []string{"low", "middle", "high", "absent"} {
					req := AgentRequest{Name: "ag", Tier: tier, UserTier: ut, Providers: provs}
					with := req
					with.Library = &Library{ProviderPriority: prio, Tiers: tiers}
					d1, e1 := own.Resolve(req)
					d2, e2 := bare.Resolve(with)
					if fmt.Sprint(d1, e1) != fmt.Sprint(d2, e2) {
						t.Errorf("prio %v ut %+v provs %v tier %s:\n own %v %v\n req %v %v", prio, ut, provs, tier, d1, e1, d2, e2)
					}
					if c1, c2 := own.Cascade(req), bare.Cascade(with); fmt.Sprint(c1) != fmt.Sprint(c2) {
						t.Errorf("cascade prio %v ut %+v provs %v tier %s: %v vs %v", prio, ut, provs, tier, c1, c2)
					}
					n++
				}
			}
		}
	}
	if n != 4*4*3*4 {
		t.Fatalf("compared %d cases", n)
	}
}

func TestListOrder_RunsTheListAsWritten(t *testing.T) {
	r := libraryResolver(nil, nil)
	list := []Candidate{{Provider: "c", Model: "m1"}, {Provider: "a", Model: "m1"}}
	lib := &Library{ProviderPriority: []string{"a"}, Tiers: map[string][]Candidate{"low": list}}

	// By priority: c is not in it, so it is never tried.
	d, err := r.Resolve(AgentRequest{Name: "ag", Tier: "low", Library: lib})
	if err != nil || d.Provider != "a" {
		t.Fatalf("priority walk = %v, %v; want a", d, err)
	}
	lib.ListOrder = map[string]bool{"low": true}
	d, err = r.Resolve(AgentRequest{Name: "ag", Tier: "low", Library: lib})
	if err != nil || d.Provider != "c" {
		t.Fatalf("list order = %v, %v; want c", d, err)
	}
	if got := r.Cascade(AgentRequest{Name: "ag", Tier: "low", Library: lib}); fmt.Sprint(got) != fmt.Sprint(list) {
		t.Errorf("cascade = %v, want the list as written", got)
	}
}

func TestListOrder_StillHeldToWhatRestrictsTheRun(t *testing.T) {
	r := libraryResolver(nil, nil)
	lib := &Library{Tiers: map[string][]Candidate{"low": {{Provider: "c", Model: "m1"}, {Provider: "a", Model: "m1"}}},
		ListOrder: map[string]bool{"low": true}}
	// The agent's own providers.
	if d, err := r.Resolve(AgentRequest{Name: "ag", Tier: "low", Library: lib, Providers: []string{"a"}}); err != nil || d.Provider != "a" {
		t.Errorf("agent providers: %v, %v; want a", d, err)
	}
	// A plan's providers, when the plan uses the library's list.
	free := &UserTierOverlay{Name: "free", ProviderPriority: []string{"a"}}
	if d, err := r.Resolve(AgentRequest{Name: "ag", Tier: "low", Library: lib, UserTier: free}); err != nil || d.Provider != "a" {
		t.Errorf("plan providers: %v, %v; want a", d, err)
	}
	none := &UserTierOverlay{Name: "free", ProviderPriority: []string{"b"}}
	if _, err := r.Resolve(AgentRequest{Name: "ag", Tier: "low", Library: lib, UserTier: none}); !errors.Is(err, ErrTierAgentNotAvailable) {
		t.Errorf("a plan with none of the list's providers: %v; want ErrTierAgentNotAvailable", err)
	}
	// The plan's own ordered list is the plan's choice, priority or not.
	own := &UserTierOverlay{Name: "free", ProviderPriority: []string{"b"}, Tiers: lib.Tiers, ListOrder: lib.ListOrder}
	if d, err := r.Resolve(AgentRequest{Name: "ag", Tier: "low", UserTier: own}); err != nil || d.Provider != "c" {
		t.Errorf("the plan's own list: %v, %v; want c", d, err)
	}
}

func TestAnyProvider_AnEmptyPriorityLimitsNoAgent(t *testing.T) {
	r := libraryResolver([]string{"a", "b"}, map[string][]Candidate{"low": {{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}})
	req := AgentRequest{Name: "ag", Tier: "low", Providers: []string{"b"}, UserTier: &UserTierOverlay{Name: "trial"}}
	if _, err := r.Resolve(req); !errors.Is(err, ErrTierAgentNotAvailable) {
		t.Errorf("a YAML user tier with no priority: %v, want the refusal it has always given", err)
	}
	req.UserTier = &UserTierOverlay{Name: "trial", AnyProvider: true}
	if d, err := r.Resolve(req); err != nil || d.Provider != "b" {
		t.Errorf("any provider: %+v, %v", d, err)
	}
	req.UserTier.ProviderPriority = []string{"a"}
	if _, err := r.Resolve(req); !errors.Is(err, ErrTierAgentNotAvailable) {
		t.Errorf("a priority it does name still limits: %v", err)
	}
}
