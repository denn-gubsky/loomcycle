package builtin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// agentCredFixture is credFixture with sign-in configured and one agent per
// kind of holder in tenant tnt.
func agentCredFixture(t *testing.T) (*CredentialDef, context.Context) {
	t.Helper()
	c, base := credFixture(t, "alice", testKEK())
	c.AuthConfigured = func(context.Context) bool { return true }
	st, err := sqlite.Open(":memory:")
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	by := func(subject, class, promoter string) store.DefPromoter {
		return store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "tnt", Subject: subject, Class: class}, Class: promoter}
	}
	f := holderFixtureFamilies()[0]
	f.seed(t, st, "tnt", "alices", by("alice", "member", store.DefPromoterMember))
	f.seed(t, st, "tnt", "alices-run", by("alice", "member", store.DefPromoterRun))
	f.seed(t, st, "tnt", "bobs", by("bob", "member", store.DefPromoterMember))
	f.seed(t, st, "tnt", "operators", by("ops", "tenant", store.DefPromoterOperator))
	f.seed(t, st, "tnt", "unrecorded", store.DefPromoter{})
	f.seed(t, st, "", "shared", by("alice", "member", store.DefPromoterMember))
	// A version alice holds of a name the operator's yaml also declares.
	f.seed(t, st, "tnt", staticName, by("alice", "member", store.DefPromoterMember))
	c.AgentDefs = &AgentDef{Store: st, Cfg: &config.Config{Agents: map[string]config.AgentDef{staticName: {}}}}
	c.Engine.SetHoldsAgent(c.AgentDefs.HoldsAgent)
	return c, base
}

// credCaller is the set of a tnt subject of the given class, with rules beside
// its baseline.
func credCaller(t *testing.T, subject, class string, rules ...authz.Rule) *authz.Effective {
	t.Helper()
	baseline := authz.BaselineMember
	if class == "tenant" {
		baseline = authz.BaselineTenantOperator
	}
	in := authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: subject, Class: class}, Now: time.Now(),
		Bindings: []authz.Binding{{ACL: baseline, SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{baseline: {ACL: authz.Baselines()[baseline]}}}
	if len(rules) > 0 {
		in.Bindings = append(in.Bindings, authz.Binding{ACL: "extra", SubjectKind: authz.SubjectTenant})
		in.ACLs["extra"] = authz.ACLVersion{ACL: authz.ACL{Name: "extra", Rules: rules}}
	}
	eff, err := authz.Compile(in)
	must(t, err)
	return eff
}

// credRun is a run of agent started by eff's subject.
func credRun(base context.Context, eff *authz.Effective, agent string) context.Context {
	return tools.WithRunID(tools.WithAgentName(tools.WithRunPolicy(base, tools.RunPolicy{ACL: eff}), agent), "r_run")
}

// In every access-control mode, a member's run writes the credentials of an
// agent that member holds and of no other: what is stored there is sent by
// everyone's runs of the agent, before their own and the tenant's.
func TestCredentialDefAgent_AMembersRunWritesOnlyForAnAgentItHolds(t *testing.T) {
	const name = "ANTHROPIC_API_KEY"
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		c, base := agentCredFixture(t)
		base = authz.WithMode(base, mode)
		member, operator := credCaller(t, "alice", "member"), credCaller(t, "ops", "tenant")
		// What every user's run falls back to while no agent holds the name.
		if _, res := credExec(t, c, credRun(base, operator, "bobs"), `{"op":"create","scope":"tenant","name":"`+name+`","value":"tenant-value"}`); res.IsError {
			t.Fatalf("%s: seed: %s", mode, res.Text)
		}
		for agent, holder := range map[string]string{
			"alices": "", "alices-run": "a run",
			"bobs": "another member", "operators": "an operator", staticName: "an operator", "shared": "an operator",
			"unrecorded": "an unknown holder", "no-such-agent": "an unknown holder",
		} {
			ctx := credRun(base, member, agent)
			for _, body := range []string{
				`{"op":"create","scope":"agent","name":"` + name + `","value":"alice-value"}`,
				`{"op":"set_lend_to","scope":"agent","name":"` + name + `","lend_to":["child"]}`,
				`{"op":"delete","scope":"agent","name":"` + name + `"}`,
				`{"op":"generate","scope":"agent","name":"K","key_type":"hmac-sha256"}`,
				`{"op":"rotate","scope":"agent","name":"K"}`,
				`{"op":"set_min_version","scope":"agent","name":"K","min_version":2}`,
				`{"op":"delete_version","scope":"agent","name":"K","version":1}`,
				`{"op":"create","scope":"agent","name":"` + name + `","value":"alice-value"}`,
			} {
				_, res := credExec(t, c, ctx, body)
				if holder == "" {
					if res.IsError {
						t.Errorf("%s: her own agent %s, %s: %s", mode, agent, body, res.Text)
					}
					continue
				}
				if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryPermission || !strings.Contains(res.Text, "held by "+holder) {
					t.Errorf("%s: agent %s, %s = %s, want refused as held by %s", mode, agent, body, res.Text, holder)
				}
			}
			// What bob's run of that agent sends.
			want := "tenant-value"
			if holder == "" {
				want = "alice-value"
			}
			if got, _, err := c.Engine.Resolve(context.Background(), "tnt", agent, "bob", name); err != nil || got.Value != want {
				t.Errorf("%s: bob's run of %s sends %q (%v), want %q", mode, agent, got.Value, err, want)
			}
			// Metadata stays readable, and an operator's run writes any agent's.
			if _, res := credExec(t, c, ctx, `{"op":"list","scope":"agent"}`); res.IsError {
				t.Errorf("%s: list of %s: %s", mode, agent, res.Text)
			}
			if _, res := credExec(t, c, credRun(base, operator, agent), `{"op":"create","scope":"agent","name":"op","value":"v"}`); res.IsError {
				t.Errorf("%s: an operator's run of %s: %s", mode, agent, res.Text)
			}
		}
	}
}

// Who else counts, on an agent bob holds: a sub-agent's run is held to whoever
// started the tree, a run that names nobody is nobody's, and a run held to two
// subjects is as free as the less free of them.
func TestCredentialDefAgent_WhoseRunItIsDecides(t *testing.T) {
	alice, bob, ops := credCaller(t, "alice", "member"), credCaller(t, "bob", "member"), credCaller(t, "ops", "tenant")
	token := func(subject string, scopes ...string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, auth.Principal{TenantID: "tnt", Subject: subject, Scopes: scopes})
		}
	}
	set := func(eff *authz.Effective) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context { return tools.WithRunPolicy(ctx, tools.RunPolicy{ACL: eff}) }
	}
	configured := func(context.Context) bool { return true }
	for name, tc := range map[string]struct {
		as   func(context.Context) context.Context
		auth func(context.Context) bool
		want bool
	}{
		"the holder":                           {set(bob), configured, true},
		"another member":                       {set(alice), configured, false},
		"alice's trigger acting as the holder": {set(bob.Within(alice)), configured, false},
		"an operator's trigger acting as bob":  {set(bob.Within(ops)), configured, true},
		"an operator held to a member":         {set(ops.Within(alice)), configured, false},
		"no set, the holder's token":           {token("bob", auth.ScopeRunsCreate), configured, true},
		"no set, another member's token":       {token("alice", auth.ScopeRunsCreate), configured, false},
		"no set, a tenant operator's token":    {token("ops", auth.ScopeTenant), configured, true},
		"the legacy token": {func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, auth.Principal{Legacy: true})
		}, configured, true},
		"nobody, open mode":                     {func(ctx context.Context) context.Context { return ctx }, noAuthConfigured, true},
		"nobody, sign-in configured":            {func(ctx context.Context) context.Context { return ctx }, configured, false},
		"nobody, nothing says whether it is on": {func(ctx context.Context) context.Context { return ctx }, nil, false},
	} {
		c, base := agentCredFixture(t)
		c.AuthConfigured = tc.auth
		// As a spawn leaves it: the child's name over the starter's policy.
		ctx := tools.WithRunID(tools.WithAgentName(tc.as(base), "bobs"), "r_child")
		_, res := credExec(t, c, ctx, `{"op":"create","scope":"agent","name":"S","value":"v"}`)
		if !res.IsError != tc.want {
			t.Errorf("%s: written=%v (%s), want %v", name, !res.IsError, res.Text, tc.want)
		}
		if nobody := strings.HasPrefix(name, "nobody"); !tc.want && (res.Error == nil || nobody != strings.Contains(res.Error.Description, "Nothing records who started this run")) {
			t.Errorf("%s: the hint does not fit the caller: %+v", name, res.Error)
		}
	}
}

// With no way to read who holds an agent, a member's run is refused and an
// operator's is not.
func TestCredentialDefAgent_NoHolderToReadRefusesAMember(t *testing.T) {
	c, base := agentCredFixture(t)
	c.AgentDefs = nil
	const body = `{"op":"create","scope":"agent","name":"S","value":"v"}`
	if _, res := credExec(t, c, credRun(base, credCaller(t, "alice", "member"), "alices"), body); !res.IsError {
		t.Error("a member's run wrote though nothing says who holds the agent")
	}
	if _, res := credExec(t, c, credRun(base, credCaller(t, "ops", "tenant"), "alices"), body); res.IsError {
		t.Errorf("an operator's run: %s", res.Text)
	}
}

// A rule that allows manage on credential:agent:<name> lets a member's run
// write that name for an agent it does not hold, a deny takes even its own
// agent's away, and the baseline's own allow is no such rule.
func TestCredentialDefAgent_ARuleGrantsAndADenyWins(t *testing.T) {
	rule := func(effect authz.Effect, name string) authz.Rule {
		return authz.Rule{Effect: effect, Actions: []string{"manage"}, Resources: []string{"credential:agent:" + name}}
	}
	c, base := agentCredFixture(t)
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		base := authz.WithMode(base, mode)
		for name, tc := range map[string]struct {
			agent string
			rules []authz.Rule
			want  bool
		}{
			"a rule for the name":            {"bobs", []authz.Rule{rule(authz.Allow, "S")}, true},
			"a rule for another name":        {"bobs", []authz.Rule{rule(authz.Allow, "OTHER")}, false},
			"a rule and a deny":              {"bobs", []authz.Rule{rule(authz.Allow, "S"), rule(authz.Deny, "S")}, false},
			"no rule":                        {"bobs", nil, false},
			"a deny on her own agent's name": {"alices", []authz.Rule{rule(authz.Deny, "S")}, false},
		} {
			// Shadow records a deny and does not apply it, as for every verb;
			// on an agent she holds nothing else refuses.
			if mode == authz.ModeShadow && tc.agent == "alices" {
				continue
			}
			_, res := credExec(t, c, credRun(base, credCaller(t, "alice", "member", tc.rules...), tc.agent), `{"op":"create","scope":"agent","name":"S","value":"v"}`)
			if !res.IsError != tc.want {
				t.Errorf("%s, %s: written=%v (%s), want %v", mode, name, !res.IsError, res.Text, tc.want)
			}
		}
	}
}

// A credential an operator placed for the agent is not a member's run's to
// replace or delete: not for an agent it holds, and not with a rule. An
// operator's run still may, as before.
func TestCredentialDefAgent_AMembersRunNeverTakesOverAPlacedCredential(t *testing.T) {
	c, base := agentCredFixture(t)
	id := credential.Identity{TenantID: "tnt", Scope: "agent", ScopeID: "alices", Name: "forge"}
	nowhere := []string{}
	if _, err := c.Engine.PlaceInline(base, id, "placed", nil, &nowhere, nil, "ops"); err != nil {
		t.Fatal(err)
	}
	ruled := credCaller(t, "alice", "member", authz.Rule{Effect: authz.Allow, Actions: []string{"manage"}, Resources: []string{"credential:agent:forge"}})
	for name, eff := range map[string]*authz.Effective{"the holder": credCaller(t, "alice", "member"), "the holder with a rule": ruled} {
		for _, body := range []string{
			`{"op":"create","scope":"agent","name":"forge","value":"mine"}`,
			`{"op":"delete","scope":"agent","name":"forge"}`,
			`{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["child"]}`,
		} {
			_, res := credExec(t, c, credRun(base, eff, "alices"), body)
			if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryPermission || !strings.Contains(res.Text, "placed for this agent by an operator") {
				t.Errorf("%s, %s = %s, want refused as placed", name, body, res.Text)
			}
		}
	}
	if m, err := c.Engine.Get(base, id); err != nil || m.PlacedBy != "ops" {
		t.Fatalf("after the refusals: placed_by=%q err=%v, want ops", m.PlacedBy, err)
	}
	if out, res := credExec(t, c, credRun(base, credCaller(t, "ops", "tenant"), "alices"), `{"op":"create","scope":"agent","name":"forge","value":"op"}`); res.IsError || out["placed_by"] != nil {
		t.Errorf("an operator's run over it = %s, want replaced", res.Text)
	}
}

// A run may promote over a version any run promoted, so a run's promote is no
// hold on the agent's credentials: bob's run takes alice's run-made agent and
// is still refused, and so is alice's.
func TestCredentialDefAgent_ARunsPromoteOverAColleaguesDoesNotGiveItTheCredentials(t *testing.T) {
	c, base := agentCredFixture(t)
	st := c.AgentDefs.Store
	const agent = "alices-run"
	bob := credRun(base, credCaller(t, "bob", "member"), agent)
	if err := memberPromoteGuard(bob, st, defFamilyAgent, nil, "promote", "tnt", agent); err != nil {
		t.Fatalf("bob's run could not promote over a run's version, so this scenario is gone: %v", err)
	}
	row, err := st.AgentDefGetActive(base, "tnt", agent)
	must(t, err)
	must(t, st.AgentDefSetActive(base, "tnt", agent, row.DefID, "", store.DefPromoter{
		Subject: &authz.SubjectRef{TenantID: "tnt", Subject: "bob", Class: "member"}, Class: store.DefPromoterRun}))
	for who, ctx := range map[string]context.Context{"bob": bob, "alice": credRun(base, credCaller(t, "alice", "member"), agent)} {
		_, res := credExec(t, c, ctx, `{"op":"create","scope":"agent","name":"S","value":"v"}`)
		if !res.IsError || !strings.Contains(res.Text, "held by a run") {
			t.Errorf("%s's run after bob's run promoted over alice's = %s, want refused", who, res.Text)
		}
	}
}

// A member's value stops being used when someone else takes the agent, and
// nothing stands in for it; a list says so, and an operator replaces it.
func TestCredentialDefAgent_AFormerHoldersCredentialIsNoLongerUsed(t *testing.T) {
	c, base := agentCredFixture(t)
	operator := credRun(base, credCaller(t, "ops", "tenant"), "alices")
	if _, res := credExec(t, c, operator, `{"op":"create","scope":"tenant","name":"S","value":"tenant-value"}`); res.IsError {
		t.Fatal(res.Text)
	}
	const create = `{"op":"create","scope":"agent","name":"S","value":"%"}`
	if _, res := credExec(t, c, credRun(base, credCaller(t, "alice", "member"), "alices"), strings.Replace(create, "%", "alice-value", 1)); res.IsError {
		t.Fatal(res.Text)
	}
	uses := func() (string, error) {
		r, _, err := c.Engine.Resolve(context.Background(), "tnt", "alices", "bob", "S")
		return r.Value, err
	}
	if v, err := uses(); err != nil || v != "alice-value" {
		t.Fatalf("while alice holds the agent bob's run sends %q (%v)", v, err)
	}

	st := c.AgentDefs.Store
	row, err := st.AgentDefGetActive(base, "tnt", "alices")
	must(t, err)
	must(t, st.AgentDefSetActive(base, "tnt", "alices", row.DefID, "", store.DefPromoter{
		Subject: &authz.SubjectRef{TenantID: "tnt", Subject: "ops", Class: "tenant"}, Class: store.DefPromoterOperator}))
	if v, err := uses(); !errors.Is(err, credential.ErrFormerHolder) || v != "" {
		t.Errorf("after an operator took the agent bob's run sends %q (%v), want a refusal", v, err)
	}
	if _, res := credExec(t, c, operator, `{"op":"list","scope":"agent"}`); res.IsError || !strings.Contains(res.Text, `"former_holder":true`) {
		t.Errorf("list = %s, want former_holder", res.Text)
	}
	if _, res := credExec(t, c, operator, strings.Replace(create, "%", "op-value", 1)); res.IsError {
		t.Fatal(res.Text)
	}
	if v, err := uses(); err != nil || v != "op-value" {
		t.Errorf("after the operator stored it bob's run sends %q (%v)", v, err)
	}
}

// An operator outside a run sees and clears what a former holder stored, and
// nothing a current holder did: until it is gone every run that needs the name
// fails, and a placement, always restricted to URLs, cannot be a provider key.
func TestCredentialPlace_AnOperatorSeesAndClearsAFormerHoldersCredential(t *testing.T) {
	f := newPlacedFixture(t)
	const list = `{"op":"list","scope":"agent","scope_id":"orchestrator"}`
	const del = `{"op":"delete","scope":"agent","scope_id":"orchestrator","name":"forge"}`
	id := credential.Identity{TenantID: "tnt", Scope: "agent", ScopeID: "orchestrator", Name: "forge"}
	promote := func(subject, class, promoter string) {
		t.Helper()
		row, err := f.st.AgentDefGetActive(f.admin, "tnt", "orchestrator")
		must(t, err)
		must(t, f.st.AgentDefSetActive(f.admin, "tnt", "orchestrator", row.DefID, "", store.DefPromoter{
			Subject: &authz.SubjectRef{TenantID: "tnt", Subject: subject, Class: class}, Class: promoter}))
	}
	anaStores := func() {
		t.Helper()
		promote("ana", "member", store.DefPromoterMember)
		_, err := f.tool.Engine.PutInlineUnplaced(f.admin, id, "ana-value", nil, nil, nil, nil, &credential.Writer{TenantID: "tnt", Subject: "ana"})
		must(t, err)
	}

	anaStores()
	if _, res := credExec(t, f.tool, f.tenantOp(), list); res.IsError || strings.Contains(res.Text, "forge") {
		t.Errorf("list while ana holds the agent = %s, want her credential left out", res.Text)
	}
	if _, res := credExec(t, f.tool, f.tenantOp(), del); !res.IsError || !strings.Contains(res.Text, "conflict") {
		t.Errorf("delete while ana holds the agent = %s, want a conflict", res.Text)
	}

	promote("top", "tenant", store.DefPromoterOperator)
	if _, res := credExec(t, f.tool, f.tenantOp(), list); res.IsError || !strings.Contains(res.Text, `"former_holder":true`) {
		t.Errorf("list after the agent changed hands = %s, want it marked former_holder", res.Text)
	}
	if out, res := credExec(t, f.tool, f.tenantOp(), del); res.IsError || out["deleted"] != true {
		t.Fatalf("delete after the agent changed hands = %s", res.Text)
	}
	if e := f.audit.last(t); e.Action != "credential_deleted" || e.CredentialReason != "deleted_former_holder" || e.ActorSubject != "top" || e.CredentialAgent != "orchestrator" || e.CredentialPlacedBy != "" {
		t.Errorf("the delete's record = %+v", e)
	}
	if _, found, err := f.tool.Engine.Resolve(f.admin, "tnt", "orchestrator", "", "forge"); found || err != nil {
		t.Errorf("after the delete found=%v err=%v, want the name free", found, err)
	}

	// A placement over one says in its record that it replaced a member's value.
	anaStores()
	promote("top", "tenant", store.DefPromoterOperator)
	if _, res := credExec(t, f.tool, f.tenantOp(), agentPlace); res.IsError {
		t.Fatalf("placing over it = %s", res.Text)
	}
	if e := f.audit.last(t); e.Action != "credential_placed" || e.CredentialReason != "replaced_former_holder" {
		t.Errorf("the placement's record = %+v", e)
	}
}

// While who holds the agent cannot be read, an operator's list says so instead
// of leaving the credential out, without naming it, and a placement over it is
// told to try again, not that somebody else placed it.
func TestCredentialPlace_AnUnreadHolderIsReportedAsAFaultToRetry(t *testing.T) {
	f := newPlacedFixture(t)
	id := credential.Identity{TenantID: "tnt", Scope: "agent", ScopeID: "orchestrator", Name: "forge"}
	_, err := f.tool.Engine.PutInlineUnplaced(f.admin, id, "ana-value", nil, nil, nil, nil, &credential.Writer{TenantID: "tnt", Subject: "ana"})
	must(t, err)
	f.tool.Engine.SetHoldsAgent(func(context.Context, string, string, credential.Writer) (bool, error) {
		return false, errors.New("store down")
	})
	for _, body := range []string{
		`{"op":"list","scope":"agent","scope_id":"orchestrator"}`,
		agentPlace,
		`{"op":"delete","scope":"agent","scope_id":"orchestrator","name":"forge"}`,
	} {
		_, res := credExec(t, f.tool, f.tenantOp(), body)
		if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryTransient || strings.Contains(res.Text, "conflict") {
			t.Errorf("%s = %s (%+v), want a transient fault", body, res.Text, res.Error)
		}
		if strings.Contains(body, `"list"`) && strings.Contains(res.Text, "forge") {
			t.Errorf("the list names the holder's credential: %s", res.Text)
		}
	}
}

// registeredFault is a store that cannot say whether an agent is registered.
type registeredFault struct{ store.Store }

func (registeredFault) DynamicAgentGet(context.Context, string, string) (store.DynamicAgent, error) {
	return store.DynamicAgent{}, errors.New("store down")
}

// A registered agent runs before the tenant's active version, so a member who
// made a version of that name active holds nothing while the registration is
// live: what she stored would be sent by everyone's runs of the registered one.
func TestCredentialDefAgent_ARegisteredAgentIsNotHeldByItsVersionsPromoter(t *testing.T) {
	c, base := agentCredFixture(t)
	st := c.AgentDefs.Store
	const body = `{"op":"create","scope":"agent","name":"S","value":"v"}`
	alice := credRun(base, credCaller(t, "alice", "member"), "alices")
	id := credential.Identity{TenantID: "tnt", Scope: "agent", ScopeID: "alices", Name: "S"}
	refused := func(when, want string) {
		t.Helper()
		if _, res := credExec(t, c, alice, body); !res.IsError || !strings.Contains(res.Text, want) {
			t.Errorf("%s = %s, want refused with %q", when, res.Text, want)
		}
		if _, err := c.Engine.Get(base, id); err == nil {
			t.Errorf("%s: the credential was stored", when)
		}
	}

	must(t, st.DynamicAgentUpsert(base, store.DynamicAgent{TenantID: "tnt", Name: "alices", Definition: []byte(`{}`), CreatedAt: time.Now()}))
	if def, ok := lookup.Agent(base, st, c.AgentDefs.Cfg, "tnt", "alices"); !ok || def.RegisteredSHA256 == "" {
		t.Fatalf("a run no longer resolves the registered agent first, so this scenario is gone: %+v", def)
	}
	refused("registered over her name", "held by an unknown holder")

	if _, err := st.DynamicAgentDelete(base, "tnt", "alices"); err != nil {
		t.Fatal(err)
	}
	c.AgentDefs.Store = registeredFault{st}
	refused("the registration unreadable", "store down")

	// Another tenant's registration of the name is not hers.
	c.AgentDefs.Store = st
	must(t, st.DynamicAgentUpsert(base, store.DynamicAgent{TenantID: "other", Name: "alices", Definition: []byte(`{}`), CreatedAt: time.Now()}))
	if _, res := credExec(t, c, alice, body); res.IsError {
		t.Errorf("with the registration gone: %s", res.Text)
	}
}
