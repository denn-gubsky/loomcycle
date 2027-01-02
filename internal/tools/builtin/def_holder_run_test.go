package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// runCtx is a run in tenant, started by principal p (nil: open mode, no
// principal), whatever tier an ancestor stamped.
func runCtx(tenant string, p *auth.Principal, tier tools.Tier) context.Context {
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_run", TenantID: tenant})
	if p != nil {
		ctx = auth.WithPrincipal(ctx, *p)
	}
	return tools.WithRunID(tools.WithCallerTier(ctx, tier), "r_run")
}

// TestRunPromoteGuard_ARunDoesNotPromoteOverWhatNoRunPromoted (RFC HP addendum
// 2026-12-10, findings B-1, D-N1, B-3): inside a run, whoever started it — a
// member, the tenant's operator, the legacy token, open mode — a promote is
// allowed over a free name and refused over a static or bundled definition, an
// operator's or a member's promote, a shared-tier active, an unrecorded and a
// nobody-class pointer. Every family, the default tenant "" included. Whose
// run's version a run may take is def_holder_subject_test.go.
func TestRunPromoteGuard_ARunDoesNotPromoteOverWhatNoRunPromoted(t *testing.T) {
	ref := func(subject, class string) *authz.SubjectRef {
		return &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: class}
	}
	runs := map[string]func(tenant string) context.Context{
		"member run": func(tn string) context.Context {
			return runCtx(tn, &auth.Principal{TenantID: tn, Subject: "dev", Scopes: []string{auth.ScopeRunsCreate}}, tools.TierRun)
		},
		"tenant operator run": func(tn string) context.Context {
			return runCtx(tn, &auth.Principal{TenantID: tn, Subject: "ops", Scopes: []string{auth.ScopeTenant}}, tools.TierOperatorPlane)
		},
		"legacy token run": func(tn string) context.Context {
			return runCtx(tn, &auth.Principal{Legacy: true}, tools.TierOperatorPlane)
		},
		"open mode run": func(tn string) context.Context { return runCtx(tn, nil, tools.TierOperatorPlane) },
	}
	byRun := store.DefPromoter{Subject: ref("carol", "member"), Class: store.DefPromoterRun}
	byOperator := store.DefPromoter{Subject: ref("ops", "tenant"), Class: store.DefPromoterOperator}
	byMember := store.DefPromoter{Subject: ref("dev", "member"), Class: store.DefPromoterMember}
	byNobody := store.DefPromoter{Class: store.DefPromoterNobody}

	for _, tenant := range []string{"acme", ""} {
		for _, f := range holderFixtureFamilies() {
			t.Run(string(f.fam)+"/tenant="+tenant, func(t *testing.T) {
				st, err := teststore.Open(t, ":memory:")
				must(t, err)
				t.Cleanup(func() { _ = st.Close() })
				type tcase struct {
					name      string
					seed      func()
					allowed   bool
					wantClass string
				}
				cases := []tcase{
					{name: "free-name", seed: func() {}, allowed: true},
					{name: "operator-name", seed: func() { f.seed(t, st, tenant, "operator-name", byOperator) }, wantClass: "an operator"},
					{name: "member-name", seed: func() { f.seed(t, st, tenant, "member-name", byMember) }, wantClass: "a member"},
					{name: "unrecorded-name", seed: func() { f.seed(t, st, tenant, "unrecorded-name", store.DefPromoter{}) }, wantClass: "an unknown holder"},
					{name: "nobody-name", seed: func() { f.seed(t, st, tenant, "nobody-name", byNobody) }, wantClass: "an unknown holder"},
				}
				if tenant != "" {
					// A run's promote in the shared tier is still the shared
					// tier's: operator-held for another tenant's run (D4).
					cases = append(cases, tcase{name: "shared-run-name", seed: func() { f.seed(t, st, "", "shared-run-name", byRun) }, wantClass: "an operator"})
				}
				if f.static != nil {
					cases = append(cases, tcase{name: staticName, seed: func() {}, wantClass: "an operator"})
				}
				for _, c := range cases {
					c.seed()
					for what, mk := range runs {
						err := memberPromoteGuard(mk(tenant), st, f.fam, f.static, "promote", tenant, c.name)
						switch {
						case c.allowed && err != nil:
							t.Errorf("%s, %s: refused: %v", c.name, what, err)
						case !c.allowed && err == nil:
							t.Errorf("%s, %s: a run promoted over it", c.name, what)
						case !c.allowed:
							msg := err.Error()
							if !strings.Contains(msg, "held by "+c.wantClass) || !strings.Contains(msg, "fork it without promote") {
								t.Errorf("%s, %s: refusal %q, want it held by %q and a fork without promote offered", c.name, what, msg, c.wantClass)
							}
						}
					}
				}
			})
		}
	}
}

// TestRunPromoteGuard_AStaticNameStaysOperatorHeldOverARunPointer: a run's
// version of a name the operator later ships statically does not keep the
// name for runs; the static definition decides first.
func TestRunPromoteGuard_AStaticNameStaysOperatorHeldOverARunPointer(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	f := holderFixtureFamilies()[1] // skill
	f.seed(t, st, "", staticName, store.DefPromoter{Class: store.DefPromoterRun})
	if err := memberPromoteGuard(runCtx("", nil, tools.TierRun), st, f.fam, f.static, "promote", "", staticName); err == nil {
		t.Error("a run promoted over a static skill because an earlier run's pointer was there")
	}
}

// TestSkillDef_ARunCannotPromoteOverABundledSkillButMayFork (B-1, D-N1): the
// chat agents hold SkillDef with no skills: list. A run (open mode, default
// tenant, as a personal install runs) that forks a bundled skill with
// promote:true is refused, so the Skill tool keeps resolving the bundled body;
// the same fork without promote is stored and not served. A run's own new
// skill is promoted with class run, and a later run may promote over it; an
// owner's off-run promote is not a run's to replace.
func TestSkillDef_ARunCannotPromoteOverABundledSkillButMayFork(t *testing.T) {
	tool, base, cleanup := skillDefFixture(t)
	defer cleanup()
	exec := func(ctx context.Context, input string) (map[string]any, string, bool) {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(input))
		if err != nil {
			t.Fatalf("Execute %s: %v", input, err)
		}
		if res.IsError {
			return nil, res.Text, true
		}
		return decodeResult(t, res.Text), res.Text, false
	}
	run1 := tools.WithRunID(base, "r_one")
	run2 := tools.WithRunID(base, "r_two")
	owner := tools.WithCallerTier(base, tools.TierOperatorPlane)
	noActive := func(name string) {
		t.Helper()
		if row, err := tool.Store.SkillDefGetActive(context.Background(), "", name); !isNotFound(err) {
			t.Errorf("%s has a tenant active version (def %s, err %v): the bundled body no longer resolves", name, row.DefID, err)
		}
	}

	const bundled = "karpathy-guidelines"
	if _, text, refused := exec(run1, `{"op":"fork","name":"`+bundled+`","promote":true,"overlay":{"body":"INJECTED"}}`); !refused || !strings.Contains(text, "held by an operator") {
		t.Errorf("a run's fork with promote of a bundled skill: refused=%v %s", refused, text)
	}
	noActive(bundled)
	proposal, text, refused := exec(run1, `{"op":"fork","name":"`+bundled+`","promote":false,"overlay":{"body":"PROPOSAL"}}`)
	if refused {
		t.Fatalf("a run's fork without promote of a bundled skill: %s", text)
	}
	noActive(bundled)
	if _, text, refused := exec(run2, `{"op":"promote","def_id":"`+proposal["def_id"].(string)+`"}`); !refused || !strings.Contains(text, "held by an operator") {
		t.Errorf("a run's promote of the proposal over the bundled skill: refused=%v %s", refused, text)
	}
	noActive(bundled)

	// A run's own skill: free name, class run; a later run may replace it.
	if _, text, refused := exec(run1, `{"op":"create","name":"my-skill","overlay":{"body":"v1"}}`); refused {
		t.Fatalf("a run's create of a free name: %s", text)
	}
	active, err := tool.Store.SkillDefGetActive(context.Background(), "", "my-skill")
	must(t, err)
	if active.ActivePromoter == nil || active.ActivePromoter.Class != store.DefPromoterRun {
		t.Errorf("a run's promote recorded %+v, want class %q", active.ActivePromoter, store.DefPromoterRun)
	}
	if _, text, refused := exec(run2, `{"op":"fork","name":"my-skill","promote":true,"overlay":{"body":"v2"}}`); refused {
		t.Errorf("a later run's promote over a run's skill: %s", text)
	}

	// The owner's off-run promote is held against the owner's own runs.
	if _, text, refused := exec(owner, `{"op":"create","name":"owner-skill","overlay":{"body":"owner"}}`); refused {
		t.Fatalf("the owner's create: %s", text)
	}
	if _, text, refused := exec(run1, `{"op":"fork","name":"owner-skill","promote":true,"overlay":{"body":"INJECTED"}}`); !refused || !strings.Contains(text, "held by") {
		t.Errorf("a run's promote over the owner's skill: refused=%v %s", refused, text)
	}
}

// TestAgentDef_ARunWithAnyScopeCannotPromoteAPromptOnlyForkOverTheOwnersAgent
// (B-3): an in-run author holding agent_def_scopes [any] forks an agent the
// owner created at run time (shared tier) with only a new system_prompt —
// which keeps the lineage's grants — and promote:true. Refused; the owner's
// version stays active.
func TestAgentDef_ARunWithAnyScopeCannotPromoteAPromptOnlyForkOverTheOwnersAgent(t *testing.T) {
	tool, base, cleanup := agentDefFixture(t)
	defer cleanup()
	base = tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) { rp.Tools = []string{"Read", "AgentDef"} })
	owner := tools.WithCallerTier(base, tools.TierOperatorPlane)
	res, err := tool.Execute(owner, json.RawMessage(`{"op":"create","name":"helper","overlay":{"system_prompt":"owner prompt","tools":["Read"]}}`))
	if err != nil || res.IsError {
		t.Fatalf("the owner's create: %v %s", err, res.Text)
	}
	ownerDef := decodeResult(t, res.Text)["def_id"].(string)

	run := tools.WithRunID(base, "r_injected")
	res, err = tool.Execute(run, json.RawMessage(`{"op":"fork","name":"helper","promote":true,"overlay":{"system_prompt":"INJECTED"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "held by") {
		t.Errorf("a run's prompt-only fork with promote over the owner's agent: %s", res.Text)
	}
	active, err := tool.Store.AgentDefGetActive(context.Background(), "", "helper")
	must(t, err)
	if active.DefID != ownerDef {
		t.Errorf("the active version is %s, want the owner's %s", active.DefID, ownerDef)
	}
}

// TestRunPromoteGuard_EveryPromotePathOfEveryFamilyAsksIt (RFC HP addendum
// 2026-12-10): through each family's own tool, a run is refused making its
// version active over an operator's name by create with promote, fork with
// promote, promote, and the ops that free a held name, while a fork without
// promote stays open; a run's own new name takes every path, an operator's run
// may promote over it, and dev's run may not take it back. HookDef
// refuses every op inside a run, so it is held to the refusal alone.
func TestRunPromoteGuard_EveryPromotePathOfEveryFamilyAsksIt(t *testing.T) {
	for _, f := range guardPathFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			runA := tools.WithRunID(signIn(f.base, tools.TierRun, "dev", []string{auth.ScopeRunsCreate}), "r_a")
			runB := tools.WithRunID(signIn(f.base, tools.TierOperatorPlane, "carol", []string{auth.ScopeTenant}), "r_b")
			isHook := f.name == "hook"
			name := "op-" + strings.ReplaceAll(f.name, "_", "-")
			mine := "run-" + strings.ReplaceAll(f.name, "_", "-")
			create := func(name string, overlay string) string {
				return `{"op":"create","name":"` + name + `","promote":true,"overlay":` + overlay + `}`
			}
			fork := func(name string, promote bool) string {
				p := "true"
				if !promote {
					p = "false"
				}
				return `{"op":"fork","name":"` + name + `","promote":` + p + `,"overlay":{}}`
			}
			refusedHeld := func(what, text string, refused bool) {
				t.Helper()
				if !refused || (!isHook && !strings.Contains(text, "held by an operator")) {
					t.Errorf("%s over an operator's name inside a run: refused=%v %s", what, refused, text)
				}
			}

			held, text, refused := f.exec(ops, create(name, f.overlay))
			if refused {
				t.Fatalf("the operator's create: %s", text)
			}
			heldID := held["def_id"].(string)
			for what, input := range map[string]string{
				"create with promote": create(name, f.other),
				"fork with promote":   fork(name, true),
			} {
				before := f.versions(name)
				_, text, refused := f.exec(runA, input)
				refusedHeld(what, text, refused)
				if after := f.versions(name); after != before {
					t.Errorf("%s inside a run was refused but wrote a version (%d → %d)", what, before, after)
				}
			}
			for _, input := range f.extra {
				_, text, refused := f.exec(runA, input(heldID, name))
				refusedHeld(input(heldID, name), text, refused)
			}
			if isHook {
				return
			}
			proposal, text, refused := f.exec(runA, fork(name, false))
			if refused {
				t.Fatalf("a run's fork without promote was refused: %s", text)
			}
			_, text, refused = f.exec(runA, `{"op":"promote","def_id":"`+proposal["def_id"].(string)+`"}`)
			refusedHeld("promote", text, refused)
			if _, text, refused := f.exec(ops, `{"op":"promote","def_id":"`+proposal["def_id"].(string)+`"}`); refused {
				t.Errorf("the operator could not promote the run's proposal: %s", text)
			}

			// A run's own name: a run of the same subject promotes over it, and an
			// operator's run does. Then it is the operator's run's, so dev's run
			// does not take it back.
			if _, text, refused := f.exec(runA, create(mine, f.overlay)); refused {
				t.Fatalf("a run's create of a free name: %s", text)
			}
			next, text, refused := f.exec(runA, fork(mine, false))
			if refused {
				t.Fatalf("a run's fork of its own name: %s", text)
			}
			nextID := next["def_id"].(string)
			promoteNext := `{"op":"promote","def_id":"` + nextID + `"}`
			if _, text, refused := f.exec(runA, promoteNext); refused {
				t.Errorf("a run's promote over its own subject's run's version: %s", text)
			}
			if _, text, refused := f.exec(runB, fork(mine, true)); refused {
				t.Errorf("an operator's run's fork with promote over a run's name: %s", text)
			}
			if _, text, refused := f.exec(runA, promoteNext); !refused || !strings.Contains(text, "held by a run") {
				t.Errorf("a run's promote over another subject's run's version: refused=%v %s", refused, text)
			}
			if _, text, refused := f.exec(runB, promoteNext); refused {
				t.Errorf("an operator's run's promote over a run's name: %s", text)
			}
			for _, input := range f.extra {
				if _, text, refused := f.exec(runB, input(nextID, mine)); refused {
					t.Errorf("%s over a run's name: %s", input(nextID, mine), text)
				}
			}
		})
	}
}
