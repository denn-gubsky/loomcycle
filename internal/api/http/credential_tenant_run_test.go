package http

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// keeperEnv serves the agent `keeper`, which holds CredentialDef, over a store
// where an operator already keeps the tenant credential S. Its embedded env
// authors and fires schedules as `dev`.
type keeperEnv struct {
	*aclResumeEnv
	engine *credential.Engine
	tenant string
}

// newKeeperEnv is a keeperEnv in the default mode, whose token workerBearer
// (acme/dev) has the given scopes; with none, no auth is configured and the
// tenant is the default one.
func newKeeperEnv(t *testing.T, scopes []string, scripts ...[]providers.Event) *keeperEnv {
	t.Helper()
	ctx := context.Background()
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "cred-run.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	e := &keeperEnv{engine: credential.NewEngine(st, sealer)}
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{"keeper": {Model: "stub-model", Tools: []string{"CredentialDef"}, SystemPrompt: "keeper"},
		"boss": {Model: "stub-model", Tools: []string{"Agent"}, SystemPrompt: "boss"}}
	if scopes != nil {
		e.tenant = "acme"
		cfg.Env.AuthToken = "legacy-admin-secret"
		cfg.Env.OperatorTokenPepper = testTokenPepper
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: "def_worker", Name: "u-worker", TenantID: "acme", Subject: "dev",
			TokenHash: auth.HashToken(testTokenPepper, workerBearer), AllowedScopes: scopes,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.engine.PutInline(ctx, credential.Identity{TenantID: e.tenant, Scope: "tenant", Name: "S"}, "operator-value", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	tool := &builtin.CredentialDef{Engine: e.engine}
	srv := New(cfg, &stubResolver{p: &scriptedProvider{defaultS: endTurn(), scripts: scripts}}, []tools.Tool{tool}, concurrency.New(8, 8, 5*time.Second), st)
	stopDetachedOnCleanup(t, srv)
	tool.AuthConfigured = srv.AuthConfigured // as boot wires it
	tool.AgentDefs = &builtin.AgentDef{Store: st, Cfg: cfg}
	e.engine.SetHoldsAgent(tool.AgentDefs.HoldsAgent)
	srv.SetACLResolver(aclres.New(st, authz.ModeCompat, 0))
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	e.aclResumeEnv = &aclResumeEnv{srv: srv, st: st, ts: ts}
	return e
}

const keeperRunBody = `{"agent":"keeper","agent_id":"a_keeper","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`

// start runs keeper to its end, under the env's token when it has one.
func (e *keeperEnv) start(t *testing.T) store.Run {
	t.Helper()
	if e.tenant != "" {
		if code, out := bearerCall(t, e.ts, workerBearer, "POST", "/v1/runs", keeperRunBody); code != 200 {
			t.Fatalf("run = %d: %s", code, out)
		}
	} else {
		resp, err := http.Post(e.ts.URL+"/v1/runs", "application/json", strings.NewReader(keeperRunBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("run = %d", resp.StatusCode)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
	}
	run, err := e.st.GetRunByAgentID(context.Background(), "a_keeper")
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// value is what name resolves to for a run of agent ("": the tenant's own).
func (e *keeperEnv) value(t *testing.T, agent, name string) string {
	t.Helper()
	res, _, err := e.engine.Resolve(context.Background(), e.tenant, agent, "", name)
	if err != nil {
		t.Fatal(err)
	}
	return res.Value
}

// assertTenantWrites fails unless the tenant's credentials read as they
// should after a run that tried to replace S and to add NEW, and the run was
// told why it could not.
func (e *keeperEnv) assertTenantWrites(t *testing.T, runID string, written bool) {
	t.Helper()
	want := map[string]string{"S": "operator-value", "NEW": ""}
	if written {
		want = map[string]string{"S": "run-value", "NEW": "run-value"}
	}
	for name, v := range want {
		if got := e.value(t, "", name); got != v {
			t.Errorf("tenant credential %s = %q after the run, want %q", name, got, v)
		}
	}
	evs, err := e.st.GetRunEventsSince(context.Background(), runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if got := hasEvent(evs, "tool_result", "managed by a tenant operator"); got == written {
		t.Errorf("the run was told a tenant operator manages it: %v, want %v", got, !written)
	}
}

// tenantWriteTurns are a run's calls that replace S and add NEW.
func tenantWriteTurns() [][]providers.Event {
	return [][]providers.Event{
		toolCallTurn("tu_1", "CredentialDef", `{"op":"create","scope":"tenant","name":"S","value":"run-value"}`),
		toolCallTurn("tu_2", "CredentialDef", `{"op":"create","scope":"tenant","name":"NEW","value":"run-value"}`),
	}
}

var operatorScopes = []string{auth.ScopeTenant}

// An agent holding CredentialDef writes a tenant credential for the operator
// who started its run and for nobody else: a member's and an isolated user's
// run is refused in the default mode, for a stored name and a new one. The
// agent is the operator's, so its own scope is refused to them too: everyone's
// runs of it use what is stored there. With no auth configured the caller is
// the operator.
func TestCredentialDefRun_OnlyAnOperatorsRunChangesATenantCredential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scopes   []string
		operator bool
	}{
		{"member", memberScopes, false},
		{"isolated", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead, auth.ScopeUser}, false},
		{"operator", operatorScopes, true},
		{"open mode", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scripts := append(tenantWriteTurns(), toolCallTurn("tu_3", "CredentialDef", `{"op":"create","scope":"agent","name":"OWN","value":"run-value"}`))
			e := newKeeperEnv(t, tc.scopes, scripts...)
			run := e.start(t)
			e.assertTenantWrites(t, run.ID, tc.operator)
			if got := e.value(t, "keeper", "OWN"); (got == "run-value") != tc.operator {
				t.Errorf("the agent's credential = %q after the run, want it written: %v", got, tc.operator)
			}
		})
	}
}

// A resumed run has no principal on its ctx: its record says who started it.
// An operator's still writes and a member's still does not, and a run whose
// record names nobody is not taken for an operator's.
func TestCredentialDefRun_AResumedRunNeedsARecordOfItsOperator(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scopes  []string
		strip   bool
		written bool
	}{
		{"a member's", memberScopes, false, false},
		{"a member's with no record", memberScopes, true, false},
		{"an operator's", operatorScopes, false, true},
		{"an operator's with no record", operatorScopes, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newKeeperEnv(t, tc.scopes, append([][]providers.Event{endTurn()}, tenantWriteTurns()...)...)
			run := e.start(t)
			parkForResume(t, e.srv, run.ID)
			if tc.strip {
				if _, err := e.srv.updateRunConfig(context.Background(), run.ID, func(rec *runConfigRecord, _ bool) error {
					if rec.ACLOrigin == nil {
						t.Fatal("fixture: the run recorded no acl_origin to strip")
					}
					rec.ACLOrigin = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			resumeOne(t, e.srv)
			waitFor(t, "the resumed run to end", func() bool {
				r, err := e.st.GetRun(context.Background(), run.ID)
				return err == nil && r.Status == store.RunCompleted
			})
			e.assertTenantWrites(t, run.ID, tc.written)
		})
	}
}

// A sub-agent's run is held to whoever started the tree, not to its parent
// agent: a member's writes no tenant credential through a child it starts.
func TestCredentialDefRun_ASubAgentActsAsWhoeverStartedTheTree(t *testing.T) {
	for name, tc := range map[string]struct {
		scopes  []string
		written bool
	}{"a member's": {memberScopes, false}, "an operator's": {operatorScopes, true}} {
		t.Run(name, func(t *testing.T) {
			spawn := toolCallTurn("tu_0", "Agent", `{"name":"keeper","prompt":"go"}`)
			e := newKeeperEnv(t, tc.scopes, append([][]providers.Event{spawn}, tenantWriteTurns()...)...)
			boss := e.startAs(t, "boss", "a_boss")
			children, err := e.st.ListRunsByParentRunID(context.Background(), boss.ID)
			if err != nil || len(children) != 1 {
				t.Fatalf("the run started %d sub-agents (%v), want 1", len(children), err)
			}
			e.assertTenantWrites(t, children[0].ID, tc.written)
		})
	}
}

// A schedule's run is its author's: an operator's stored schedule still writes
// a tenant credential, a member's does not, and neither does one that records
// no owner.
func TestCredentialDefRun_AScheduleActsAsItsAuthor(t *testing.T) {
	t.Run("a member's", func(t *testing.T) {
		e := newKeeperEnv(t, memberScopes, tenantWriteTurns()...)
		defID := e.createScheduleAsDev(t, "nightly", "keeper")
		e.startScheduler(t)
		e.assertTenantWrites(t, e.waitScheduleStatus(t, defID, "completed").LastRunID, false)
	})
	t.Run("an operator's", func(t *testing.T) {
		e := newKeeperEnv(t, operatorScopes, tenantWriteTurns()...)
		op, err := e.srv.ACLResolver().Resolve(context.Background(), auth.Principal{TenantID: "acme", Subject: "dev", TokenDefID: "def_worker", Scopes: operatorScopes})
		if err != nil || op.Effective == nil {
			t.Fatalf("resolve the operator: %v", err)
		}
		author := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{TenantID: "acme", UserID: "dev"})
		defID := e.createSchedule(t, auth.WithPrincipal(author, op), "nightly", "keeper")
		e.startScheduler(t)
		e.assertTenantWrites(t, e.waitScheduleStatus(t, defID, "completed").LastRunID, true)
	})
	t.Run("one with no owner", func(t *testing.T) {
		e := newKeeperEnv(t, memberScopes, tenantWriteTurns()...)
		cfg := e.srv.cfg()
		cfg.ScheduledRuns = map[string]config.ScheduledRun{"yaml-nightly": {
			Agent: "keeper", Schedule: "0 9 * * 1", Enabled: true,
			Prompt: []config.ScheduledRunSegment{{Role: "user", Content: []config.ScheduledRunSegmentContent{{Type: "trusted-text", Text: "tick"}}}},
		}}
		// The yaml's schedules run in the shared tenant.
		e.tenant = ""
		if _, err := e.engine.PutInline(context.Background(), credential.Identity{Scope: "tenant", Name: "S"}, "operator-value", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := (&builtin.ScheduleDef{Store: e.st, Cfg: cfg}).BootstrapStaticSchedules(context.Background()); err != nil {
			t.Fatal(err)
		}
		row, err := e.st.ScheduleDefGetActive(context.Background(), "", "yaml-nightly")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(row.Definition), "acl_owner") {
			t.Fatalf("fixture: the schedule recorded an owner: %s", row.Definition)
		}
		if err := e.st.ScheduleRunStateSeed(context.Background(), row.DefID, time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		e.startScheduler(t)
		e.assertTenantWrites(t, e.waitScheduleStatus(t, row.DefID, "completed").LastRunID, false)
	})
}

// A member's run writes the credentials of an agent that member holds, and of
// no colleague's agent.
func TestCredentialDefRun_AMembersRunWritesOnlyTheAgentsItHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		holder  string
		written bool
	}{"its own agent": {"dev", true}, "a colleague's agent": {"carol", false}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newKeeperEnv(t, memberScopes, toolCallTurn("tu_1", "CredentialDef", `{"op":"create","scope":"agent","name":"OWN","value":"run-value"}`))
			if _, err := e.st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_helper", Name: "helper", TenantID: "acme",
				Definition: []byte(workerDef("helper", "CredentialDef"))}); err != nil {
				t.Fatal(err)
			}
			if err := e.st.AgentDefSetActive(ctx, "acme", "helper", "def_helper", "", store.DefPromoter{Class: store.DefPromoterMember,
				Subject: &authz.SubjectRef{TenantID: "acme", Subject: tc.holder, Class: "member"}}); err != nil {
				t.Fatal(err)
			}
			run := e.startAs(t, "helper", "a_helper")
			if got := e.value(t, "helper", "OWN"); (got == "run-value") != tc.written {
				t.Errorf("the agent's credential = %q after the run, want it written: %v", got, tc.written)
			}
			evs, err := e.st.GetRunEventsSince(ctx, run.ID, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			if got := hasEvent(evs, "tool_result", "is held by another member"); got == tc.written {
				t.Errorf("the run was told another member holds the agent: %v, want %v", got, !tc.written)
			}
		})
	}
}
