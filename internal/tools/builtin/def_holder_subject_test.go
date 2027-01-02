package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memberScopes and operatorScopes are a member's and a tenant operator's token.
var (
	memberScopes   = []string{auth.ScopeRunsCreate}
	operatorScopes = []string{auth.ScopeTenant}
)

// TestRunPromoteGuard_AMembersRunPromotesOnlyOverItsOwnSubjectsRunVersions (RFC
// HP amendment 2026-12-29, rule 1): for every family, over a version a run
// promoted. A member's run may take its own subject's, with whatever token and
// from its record alone (a resumed run carries no principal). Runs that record
// nobody may take one another's. An operator's run may take any, as before.
func TestRunPromoteGuard_AMembersRunPromotesOnlyOverItsOwnSubjectsRunVersions(t *testing.T) {
	for _, tenant := range []string{"tnt", ""} {
		by := func(subject string) store.DefPromoter {
			return store.DefPromoter{Class: store.DefPromoterRun, Subject: &authz.SubjectRef{TenantID: tenant, Subject: subject, TokenDefID: "an-older-token", Class: "member"}}
		}
		promoted := map[string]store.DefPromoter{
			"devs-name": by("dev"), "carols-name": by("carol"), "nobodys-name": {Class: store.DefPromoterRun},
		}
		signedIn := func(subject string, scopes []string) context.Context {
			return runCtx(tenant, &auth.Principal{TenantID: tenant, Subject: subject, Scopes: scopes}, tools.TierRun)
		}
		callers := map[string]struct {
			ctx context.Context
			may string
		}{
			"dev's run":          {signedIn("dev", memberScopes), "devs-name"},
			"isolated dev's run": {signedIn("dev", []string{auth.ScopeUser}), "devs-name"},
			"eve's run":          {signedIn("eve", memberScopes), ""},
			"a run of nobody":    {runCtx(tenant, nil, tools.TierRun), "nobodys-name"},
			"an operator's run":  {signedIn("ops", operatorScopes), "devs-name carols-name nobodys-name"},
			"the legacy token's run": {
				runCtx(tenant, &auth.Principal{Subject: "default", Legacy: true}, tools.TierRun), "devs-name carols-name nobodys-name"},
		}
		if tenant == "tnt" {
			dev, ops := credCaller(t, "dev", "member"), credCaller(t, "ops", "tenant")
			resumed := func(eff *authz.Effective) context.Context {
				return tools.WithRunPolicy(runCtx(tenant, nil, tools.TierRun), tools.RunPolicy{ACL: eff})
			}
			callers["dev's resumed run"] = struct {
				ctx context.Context
				may string
			}{resumed(dev), "devs-name"}
			callers["an operator's webhook acting as dev"] = struct {
				ctx context.Context
				may string
			}{resumed(dev.Within(ops)), "devs-name"}
			callers["an operator's resumed run"] = struct {
				ctx context.Context
				may string
			}{resumed(ops), "devs-name carols-name nobodys-name"}
		}
		for _, f := range holderFixtureFamilies() {
			st, err := teststore.Open(t, ":memory:")
			must(t, err)
			t.Cleanup(func() { _ = st.Close() })
			for name, p := range promoted {
				f.seed(t, st, tenant, name, p)
				for who, c := range callers {
					may := strings.Contains(" "+c.may+" ", " "+name+" ")
					err := memberPromoteGuard(c.ctx, st, f.fam, f.static, "promote", tenant, name)
					switch {
					case may && err != nil:
						t.Errorf("%s, tenant %q, %s over %s: refused: %v", f.fam, tenant, who, name, err)
					case !may && err == nil:
						t.Errorf("%s, tenant %q: %s promoted over %s", f.fam, tenant, who, name)
					case !may && (!strings.Contains(err.Error(), "held by a run") || strings.Contains(strings.ReplaceAll(err.Error(), name, ""), "carol")):
						t.Errorf("%s, tenant %q, %s over %s: refusal %q, want it held by a run and no subject named", f.fam, tenant, who, name, err)
					}
				}
			}
		}
	}
}

// TestRunPromoteGuard_AMemberCannotBecomeTheHolderOfAColleaguesNameThroughARun:
// the way round the holder rule that rule 1 closes, through each family's own
// tool. Every promote path of dev's run is refused over a name carol's run
// made, and writes no version, so dev cannot promote it outside a run either.
// Carol can, and holds it from then on.
func TestRunPromoteGuard_AMemberCannotBecomeTheHolderOfAColleaguesNameThroughARun(t *testing.T) {
	for _, f := range guardPathFamilies(t) {
		if f.name == "hook" {
			continue // no op of HookDef is open to a run
		}
		t.Run(f.name, func(t *testing.T) {
			carolRun := tools.WithRunID(signIn(f.base, tools.TierRun, "carol", memberScopes), "r_carol")
			devRun := tools.WithRunID(signIn(f.base, tools.TierRun, "dev", memberScopes), "r_dev")
			carol := signIn(f.base, tools.TierMember, "carol", memberScopes)
			dev := signIn(f.base, tools.TierMember, "dev", memberScopes)
			name := "carols-" + strings.ReplaceAll(f.name, "_", "-")
			fork := func(promote string) string {
				return `{"op":"fork","name":"` + name + `","promote":` + promote + `,"overlay":{}}`
			}
			promote := func(def map[string]any) string {
				return `{"op":"promote","def_id":"` + def["def_id"].(string) + `"}`
			}

			made, text, refused := f.exec(carolRun, `{"op":"create","name":"`+name+`","promote":true,"overlay":`+f.overlay+`}`)
			if refused {
				t.Fatalf("carol's run's create of a free name: %s", text)
			}
			proposal, text, refused := f.exec(devRun, fork("false"))
			if refused {
				t.Fatalf("dev's run's fork without promote: %s", text)
			}
			inputs := []string{`{"op":"create","name":"` + name + `","promote":true,"overlay":` + f.other + `}`, fork("true"), promote(proposal)}
			for _, extra := range f.extra {
				inputs = append(inputs, extra(made["def_id"].(string), name))
			}
			for who, ctx := range map[string]context.Context{"dev's run": devRun, "dev": dev} {
				for _, input := range inputs {
					before := f.versions(name)
					if _, text, refused := f.exec(ctx, input); !refused || !strings.Contains(text, "held by a run") {
						t.Errorf("%s, %s: refused=%v %s, want refused as held by a run", who, input, refused, text)
					}
					if after := f.versions(name); after != before {
						t.Errorf("%s, %s: the number of versions went from %d to %d", who, input, before, after)
					}
				}
			}
			if _, text, refused := f.exec(carolRun, fork("true")); refused {
				t.Errorf("carol's next run over her run's version: %s", text)
			}
			if _, text, refused := f.exec(carol, promote(made)); refused {
				t.Errorf("carol's own promote over her run's version: %s", text)
			}
			if _, text, refused := f.exec(dev, promote(proposal)); !refused || !strings.Contains(text, "held by another member") {
				t.Errorf("dev's promote once carol holds the name: refused=%v %s", refused, text)
			}
		})
	}
}

// TestMemberPromoteGuard_AMemberDoesNotPromoteUnderARegisteredAgentsName (RFC
// HP amendment 2026-12-29, rule 2): while register_agent holds a name in the
// tenant, no member and no member's run makes a version of it active, the
// member's own name included. An operator is not narrowed, nor its runs, nor,
// only where no sign-in is configured, a run that records nobody. A name
// registered in the shared tier, while the tenant has no version of its own, is
// refused to every run, a tenant operator's too. The other families have no
// registration.
func TestMemberPromoteGuard_AMemberDoesNotPromoteUnderARegisteredAgentsName(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	agent := holderFixtureFamilies()[0]
	own := store.DefPromoter{Class: store.DefPromoterMember, Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}}
	ownRun := store.DefPromoter{Class: store.DefPromoterRun, Subject: own.Subject}
	for name, p := range map[string]store.DefPromoter{"own": own, "own-shared": own, "own-run": ownRun} {
		agent.seed(t, st, "acme", name, p)
	}
	register := func(tenant, name string) {
		t.Helper()
		storetest.PutRegistration(t, st, store.DynamicAgent{TenantID: tenant, Name: name, Definition: []byte(`{}`), CreatedAt: time.Now()})
	}
	for _, name := range []string{"free", "own", "own-run"} {
		register("acme", name)
	}
	register("", "shared")
	register("", "own-shared")
	register("other", "elsewhere")

	dev := guardCtx(tools.TierMember, "dev", memberScopes)
	const unknown, operator = `an agent is registered under the name "`, "held by an operator"
	callers := map[string]struct {
		ctx  context.Context
		want map[string]string // name → what the refusal says
	}{
		"dev":          {dev, map[string]string{"free": unknown, "own": unknown, "own-run": unknown, "shared": operator}},
		"isolated dev": {guardCtx(tools.TierIsolated, "dev", []string{auth.ScopeUser}), map[string]string{"free": unknown, "own": unknown, "own-run": unknown, "shared": operator}},
		// A run never promotes over what a member promoted by hand.
		"dev's run": {tools.WithRunID(tools.WithCallerTier(dev, tools.TierRun), "r"),
			map[string]string{"free": unknown, "own": "held by a member", "own-shared": "held by a member", "own-run": unknown, "shared": operator}},
		"an operator":       {guardCtx(tools.TierOperatorPlane, "ops", operatorScopes), nil},
		"an operator's run": {tools.WithRunID(guardCtx(tools.TierRun, "ops", operatorScopes), "r"), map[string]string{"own": "held by a member", "own-shared": "held by a member", "shared": operator}},
		"a run of nobody":   {runCtx("acme", nil, tools.TierRun), map[string]string{"free": unknown, "own": "held by a member", "own-shared": "held by a member", "own-run": "held by a run", "shared": operator}},
		"an open-mode run":  {runCtx("acme", nil, tools.TierRun), map[string]string{"own": "held by a member", "own-shared": "held by a member", "own-run": "held by a run", "shared": operator}},
	}
	for who, c := range callers {
		defs := &AgentDef{Store: st, AuthConfigured: func(context.Context) bool { return who != "an open-mode run" }}
		for _, name := range []string{"free", "own", "own-run", "own-shared", "shared", "elsewhere"} {
			err := defs.memberPromoteGuard(c.ctx, "promote", "acme", name)
			want := c.want[name]
			switch {
			case want == "" && err != nil:
				t.Errorf("%s over %s: refused: %v", who, name, err)
			case want != "" && (err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "dev")):
				t.Errorf("%s over %s: %v, want refused with %q", who, name, err, want)
			}
		}
	}

	if err := memberPromoteGuard(dev, st, defFamilyAgent, nil, "retire", "acme", "own"); err != nil {
		t.Errorf("retiring her own version, which makes nothing active: %v", err)
	}
	if err := memberPromoteGuard(dev, st, defFamilySkill, nil, "promote", "acme", "free"); err != nil {
		t.Errorf("a skill of a registered agent's name: %v", err)
	}
	if err := (&AgentDef{Store: st}).memberPromoteGuard(runCtx("acme", nil, tools.TierRun), "promote", "acme", "free"); err == nil {
		t.Error("a run of nobody took a registered name where nothing says whether sign-in is configured")
	}
	if err := (&AgentDef{Store: registeredFault{st}}).memberPromoteGuard(dev, "promote", "acme", "own"); err == nil || !strings.Contains(err.Error(), "store down") {
		t.Errorf("with the registration unreadable: %v, want the fault", err)
	}
}

func removeRegistration(t *testing.T, st store.Store, tenant, name string) {
	t.Helper()
	a, err := st.DynamicAgentGet(context.Background(), tenant, name)
	must(t, err)
	if ok, err := st.DynamicAgentDelete(context.Background(), tenant, name, a.CreatedAt); err != nil || !ok {
		t.Fatalf("unregister %s/%s: %v, %v", tenant, name, ok, err)
	}
}

// TestAgentDef_AMemberCannotTakeARegisteredName: rule 2 through the tool. The
// refused calls write no version, a fork or create without promote stays open,
// and the name is free again once the registration is gone.
func TestAgentDef_AMemberCannotTakeARegisteredName(t *testing.T) {
	tool, _, done := agentDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	dev := signIn(localAuthorCtx("acme", []string{"any"}, []string{"*"}), tools.TierMember, "dev", memberScopes)
	devRun := tools.WithRunID(tools.WithCallerTier(dev, tools.TierRun), "r_dev")
	storetest.PutRegistration(t, tool.Store, store.DynamicAgent{TenantID: "acme", Name: "desk", Definition: json.RawMessage(`{}`), CreatedAt: time.Now()})
	const registered = `an agent is registered under the name "desk"; unregister it, or create or fork without promote`
	create := func(promote string) string {
		return `{"op":"create","name":"desk","promote":` + promote + `,"overlay":{"system_prompt":"p","tools":["Read"]}}`
	}
	for who, ctx := range map[string]context.Context{"dev": dev, "dev's run": devRun} {
		if _, text, refused := exec(ctx, create("true")); !refused || !strings.Contains(text, registered) {
			t.Errorf("%s's create with promote: refused=%v %s", who, refused, text)
		}
	}
	if rows, err := tool.Store.AgentDefListByName(context.Background(), "desk"); err != nil || len(rows) != 0 {
		t.Errorf("the refused creates left %d versions (%v)", len(rows), err)
	}
	proposal, text, refused := exec(dev, create("false"))
	if refused {
		t.Fatalf("a create without promote: %s", text)
	}
	proposalID := proposal["def_id"].(string)
	promote := `{"op":"promote","def_id":"` + proposalID + `"}`
	for _, body := range []string{promote, `{"op":"fork","name":"desk","parent_def_id":"` + proposalID + `","promote":true,"overlay":{}}`} {
		if _, text, refused := exec(dev, body); !refused || !strings.Contains(text, registered) {
			t.Errorf("%s: refused=%v %s", body, refused, text)
		}
	}
	removeRegistration(t, tool.Store, "acme", "desk")
	if _, text, refused := exec(dev, promote); refused {
		t.Errorf("promoting it once the registration is gone: %s", text)
	}
}
