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

// holderFixtureFamily seeds one family's definitions straight into the store,
// so the guard is judged on every holder state without each tool's own gates.
type holderFixtureFamily struct {
	fam defFamily
	// seed writes a version of name in tenant and points the active pointer at
	// it with promoter p; unrecorded seeds through a restore, as a pointer from
	// before the record reads.
	seed func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter)
	// static is the family's static-definition test (nil: it has none).
	static func(string) bool
}

const staticName = "static-def"

func holderFixtureFamilies() []holderFixtureFamily {
	staticOnly := func(name string) bool { return name == staticName }
	n := 0
	id := func(prefix string) string { n++; return prefix + "_" + strings.Repeat("x", n) }
	return append([]holderFixtureFamily{
		{fam: defFamilyAgent, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.AgentDefCreate(context.Background(), store.AgentDefRow{DefID: id("adf"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"system_prompt":"x"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.AgentDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreAgentDefActive(context.Background(), store.AgentDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilySkill, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.SkillDefCreate(context.Background(), store.SkillDefRow{DefID: id("sdf"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"body":"b"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.SkillDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreSkillDefActive(context.Background(), store.SkillDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyHook, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.HookDefCreate(context.Background(), store.HookDefRow{DefID: id("hdf"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"event":"pre"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.HookDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreHookDefActive(context.Background(), store.HookDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyMCPServer, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.MCPServerDefCreate(context.Background(), store.MCPServerDefRow{DefID: id("mdf"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"transport":"http","url":"https://x"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.MCPServerDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreMCPServerDefActive(context.Background(), store.MCPServerDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyTeam, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.TeamDefCreate(context.Background(), store.TeamDefRow{DefID: id("tdf"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"entry":"a"}`)})
			must(t, err)
			must(t, st.TeamDefSetActive(context.Background(), tenant, name, r.DefID, "", store.TeamDefPromoter{ACLOwner: p.Subject, Class: p.Class}))
		}},
	}, triggerHolderFixtureFamilies(id, staticOnly)...)
}

// triggerHolderFixtureFamilies are the schedule, webhook, A2A, memory backend
// and document source families, all of which have static yaml definitions.
func triggerHolderFixtureFamilies(id func(string) string, staticOnly func(string) bool) []holderFixtureFamily {
	return []holderFixtureFamily{
		{fam: defFamilySchedule, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.ScheduleDefCreate(context.Background(), store.ScheduleDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"agent":"a","schedule":"0 6 * * *"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.ScheduleDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreScheduleDefActive(context.Background(), store.ScheduleDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyWebhook, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.WebhookDefCreate(context.Background(), store.WebhookDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"agent":"a"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.WebhookDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreWebhookDefActive(context.Background(), store.WebhookDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyA2AAgent, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.A2AAgentDefCreate(context.Background(), store.A2AAgentDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"endpoint":"https://x"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.A2AAgentDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreA2AAgentDefActive(context.Background(), store.A2AAgentDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyA2AServerCard, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.A2AServerCardDefCreate(context.Background(), store.A2AServerCardDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"name":"c"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.A2AServerCardDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreA2AServerCardDefActive(context.Background(), store.A2AServerCardDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyMemoryBackend, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.MemoryBackendDefCreate(context.Background(), store.MemoryBackendDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"kind":"inprocess"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.MemoryBackendDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreMemoryBackendDefActive(context.Background(), store.MemoryBackendDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
		{fam: defFamilyDocumentSource, static: staticOnly, seed: func(t *testing.T, st store.Store, tenant, name string, p store.DefPromoter) {
			r, err := st.DocumentSourceDefCreate(context.Background(), store.DocumentSourceDefRow{DefID: id("trg"), Name: name, TenantID: tenant, Definition: json.RawMessage(`{"kind":"remote"}`)})
			must(t, err)
			if p.Recorded() {
				must(t, st.DocumentSourceDefSetActive(context.Background(), tenant, name, r.DefID, "", p))
				return
			}
			_, err = st.SnapshotRestoreDocumentSourceDefActive(context.Background(), store.DocumentSourceDefActiveEntry{Name: name, TenantID: tenant, DefID: r.DefID})
			must(t, err)
		}},
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// guardCtx is an off-run caller on the given tier, signed in as subject in
// tenant acme.
func guardCtx(tier tools.Tier, subject string, scopes []string) context.Context {
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http", TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: subject, TokenDefID: "def_" + subject + "_2", Scopes: scopes})
	return tools.WithCallerTier(ctx, tier)
}

// TestMemberPromoteGuard_AMemberPromotesOnlyOverItsOwnNameOrNobodys (RFC HP
// §1, rulings D1, D3, D4): for every family, a member may make a version
// active over nothing and over a name it promoted itself (with another token),
// and is refused over a colleague's, an operator's, a static, a shared-tier,
// an unrecorded and a nobody-class name. The refusal names the holder's class
// and never the colleague. The operator plane is not narrowed; a run is held
// to its own rule (def_holder_run_test.go).
func TestMemberPromoteGuard_AMemberPromotesOnlyOverItsOwnNameOrNobodys(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	dev := guardCtx(tools.TierMember, "dev", member)
	ref := func(subject string) *authz.SubjectRef {
		return &authz.SubjectRef{TenantID: "acme", Subject: subject, TokenDefID: "def_" + subject + "_1", Class: "member"}
	}
	own := store.DefPromoter{Subject: ref("dev"), Class: store.DefPromoterMember}
	colleague := store.DefPromoter{Subject: ref("carol"), Class: store.DefPromoterMember}
	operator := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "ops", Class: "tenant"}, Class: store.DefPromoterOperator}
	nobody := store.DefPromoter{Class: store.DefPromoterNobody}

	for _, f := range holderFixtureFamilies() {
		t.Run(string(f.fam), func(t *testing.T) {
			st, err := teststore.Open(t, ":memory:")
			must(t, err)
			t.Cleanup(func() { _ = st.Close() })
			cases := []struct {
				name      string
				seed      func()
				allowed   bool
				wantClass string
			}{
				{name: "free-name", seed: func() {}, allowed: true},
				{name: "own-name", seed: func() { f.seed(t, st, "acme", "own-name", own) }, allowed: true},
				{name: "colleague-name", seed: func() { f.seed(t, st, "acme", "colleague-name", colleague) }, wantClass: "another member"},
				{name: "operator-name", seed: func() { f.seed(t, st, "acme", "operator-name", operator) }, wantClass: "an operator"},
				// Held in the shared tier only — by a member-class promote there,
				// which is still the operator's tier (D4).
				{name: "shared-name", seed: func() { f.seed(t, st, "", "shared-name", colleague) }, wantClass: "an operator"},
				{name: "unrecorded-name", seed: func() { f.seed(t, st, "acme", "unrecorded-name", store.DefPromoter{}) }, wantClass: "an unknown holder"},
				{name: "nobody-name", seed: func() { f.seed(t, st, "acme", "nobody-name", nobody) }, wantClass: "an unknown holder"},
			}
			if f.static != nil {
				cases = append(cases,
					struct {
						name      string
						seed      func()
						allowed   bool
						wantClass string
					}{name: staticName, seed: func() {}, wantClass: "an operator"})
			}
			for _, c := range cases {
				c.seed()
				err := memberPromoteGuard(dev, st, f.fam, f.static, "promote", "acme", c.name)
				switch {
				case c.allowed && err != nil:
					t.Errorf("%s: refused: %v", c.name, err)
				case !c.allowed && err == nil:
					t.Errorf("%s: a member promoted over it", c.name)
				case !c.allowed:
					msg := err.Error()
					if !strings.Contains(msg, "held by "+c.wantClass) || !strings.Contains(msg, "fork it without promote") {
						t.Errorf("%s: refusal %q, want it held by %q and a fork without promote offered", c.name, msg, c.wantClass)
					}
					if strings.Contains(msg, "carol") || strings.Contains(msg, "ops") {
						t.Errorf("%s: refusal %q names the holder's subject", c.name, msg)
					}
				}
				// The operator plane always may.
				opCtx := guardCtx(tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
				if err := memberPromoteGuard(opCtx, st, f.fam, f.static, "promote", "acme", c.name); err != nil {
					t.Errorf("%s: the operator was refused: %v", c.name, err)
				}
				// A run is narrowed too (RFC HP addendum 2026-12-10): only a
				// free name is open to it among these.
				inRun := tools.WithRunID(dev, "r_run")
				if err := memberPromoteGuard(inRun, st, f.fam, f.static, "promote", "acme", c.name); (err == nil) != (c.name == "free-name") {
					t.Errorf("%s: a run's promote: %v", c.name, err)
				}
			}
			// An isolated member is a member to the guard.
			iso := guardCtx(tools.TierIsolated, "dev", []string{auth.ScopeUser})
			if err := memberPromoteGuard(iso, st, f.fam, f.static, "promote", "acme", "colleague-name"); err == nil {
				t.Error("an isolated member promoted over a colleague's name")
			}
		})
	}
}

// A tenant's own active version decides before a static definition of the
// name: a member who promoted its own version over a name an operator later
// shadowed statically still holds the tenant's pointer.
func TestMemberPromoteGuard_TheTenantPointerDecidesBeforeAStaticDefinition(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	f := holderFixtureFamilies()[0]
	own := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	f.seed(t, st, "acme", staticName, own)
	if err := memberPromoteGuard(guardCtx(tools.TierMember, "dev", []string{auth.ScopeRunsCreate}), st, f.fam, f.static, "promote", "acme", staticName); err != nil {
		t.Errorf("the member's own tenant version was refused for the static name: %v", err)
	}
}
