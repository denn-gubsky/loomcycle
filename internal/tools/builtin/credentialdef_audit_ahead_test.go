package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/credential/oauthtest"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// aheadSink keeps what it is given with the credentials as they were stored at
// that moment, and refuses to write while down.
type aheadSink struct {
	placedAudit
	down   bool
	stored func() string
	at     []string
}

func (s *aheadSink) Record(e audit.Event) error {
	if s.down {
		return errors.New("audit store down")
	}
	s.at = append(s.at, s.stored())
	return s.placedAudit.Record(e)
}

func storedCredentials(t *testing.T, st store.Store) string {
	t.Helper()
	rows, err := st.CredentialDefListAll(context.Background())
	must(t, err)
	b, err := json.Marshal(rows)
	must(t, err)
	return string(b)
}

// changeStatus is an event's change_status and outcome, as a consumer reads
// them.
func changeStatus(t *testing.T, e audit.Event) string {
	t.Helper()
	b, err := json.Marshal(e)
	must(t, err)
	var m map[string]any
	must(t, json.Unmarshal(b, &m))
	out := e.Action + " " + e.ChangeStatus
	for _, k := range []string{"crypto_outcome", "oauth_outcome"} {
		if v, ok := m[k].(string); ok {
			out += " " + v
		}
	}
	return out
}

// Every op that changes a credential, for whoever makes it, is recorded before
// the change, and not made when the record cannot be written.
func TestCredentialDefAudit_AChangeThatCannotBeRecordedIsNotMade(t *testing.T) {
	var logs bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	f := newPlacedFixture(t)
	srv := oauthtest.New(t)
	f.tool.OAuth = credential.NewOAuthManager(f.tool.Engine, srv.Client(), "replica-test", nil)
	bg, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.tool.OAuth.SetBackground(bg)
	stored := func() string { return storedCredentials(t, f.st) }
	sink := &aheadSink{stored: stored}
	f.tool.Audit = sink

	op, run, ana := f.tenantOp(), f.orchestratorRun(), f.user(false)
	const secret = "sk-never-in-a-record"
	own := `{"op":"create","scope":"agent","name":"forge","value":"` + secret + `","lend_to":["x/reviewer"]}`
	onAgent := func(op, rest string) string {
		return `{"op":"` + op + `","scope":"agent","scope_id":"orchestrator","name":"forge"` + rest + `}`
	}
	key := func(op, rest string) string { return `{"op":"` + op + `","scope":"tenant","name":"K"` + rest + `}` }
	for _, step := range []struct {
		name string
		ctx  context.Context
		body string
		want string
	}{
		{"a holder's run stores", run, own, "credential_set"},
		{"it replaces", run, own, "credential_set"},
		{"it lends", run, `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["x/other"]}`, "credential_lend_set"},
		{"it deletes", run, `{"op":"delete","scope":"agent","name":"forge"}`, "credential_deleted"},
		{"an operator places for an agent", op, agentPlace, "credential_placed"},
		{"rotates the placement", op, agentPlace, "credential_placed"},
		{"lends the placement", op, onAgent("set_lend_to", `,"lend_to":["x/reviewer"]`), "credential_lend_set"},
		{"removes the placement", op, onAgent("delete", ""), "credential_place_deleted"},
		{"an operator places for ana", op, placedCreate, "credential_placed"},
		{"ana takes it over", ana, `{"op":"create","scope":"user","name":"forge","value":"` + secret + `"}`, "credential_place_deleted"},
		{"ana deletes hers", ana, `{"op":"delete","scope":"user","name":"forge"}`, "credential_deleted"},
		{"a key is generated", op, key("generate", `,"key_type":"hmac-sha256"`), "crypto_key_generate"},
		{"rotated", op, key("rotate", ""), "crypto_key_rotate"},
		{"a version retired", op, key("set_min_version", `,"min_version":2`), "crypto_key_min_version"},
		{"that version deleted", op, key("delete_version", `,"version":1`), "crypto_key_delete_version"},
		{"every version retired", op, key("set_min_version", `,"min_version":3`), "crypto_key_min_version"},
		{"the key deleted", op, key("delete", ""), "crypto_key_delete"},
		{"an OAuth credential is made", op, oauthCreateBody(srv, "tenant", "docs"), "oauth_create"},
		{"disconnected", op, `{"op":"oauth_disconnect","scope":"tenant","name":"docs"}`, "oauth_disconnect"},
		{"deleted", op, `{"op":"delete","scope":"tenant","name":"docs"}`, "oauth_delete"},
		{"made again", op, oauthCreateBody(srv, "tenant", "docs"), "oauth_create"},
		// Last: its poller writes the row on its own.
		{"connected", op, `{"op":"oauth_connect_start","scope":"tenant","name":"docs"}`, "oauth_connect_start"},
	} {
		// The one table that says what an unrecordable change does agrees.
		if kind, known := audit.ChangeKindOf(step.want); !known || kind != audit.ChangeGrants {
			t.Errorf("%s: %s is not classified as refused when it cannot be recorded (audit.ChangeKindOf)", step.name, step.want)
		}
		before := stored()
		sink.down = true
		_, res := credExec(t, f.tool, step.ctx, step.body)
		sink.down = false
		if !res.IsError || !strings.HasPrefix(res.Text, tools.AuditUnavailablePrefix) || res.Error == nil || !res.Error.Retryable {
			t.Errorf("%s with the audit store down = %s, want it refused for its record", step.name, res.Text)
		}
		if got := stored(); got != before {
			t.Fatalf("%s: made with no record of it", step.name)
		}
		if step.want == "oauth_connect_start" && srv.Count("device") != 0 {
			t.Errorf("%s: the authorization server was asked with no record of it", step.name)
		}

		seen := len(sink.actions())
		if _, res := credExec(t, f.tool, step.ctx, step.body); res.IsError {
			t.Fatalf("%s: %s", step.name, res.Text)
		}
		evs := sink.actions()[seen:]
		if len(evs) != 1 || changeStatus(t, evs[0]) != step.want+" intent" {
			t.Errorf("%s: recorded %+v, want one intent of %s", step.name, evs, step.want)
			continue
		}
		if sink.at[seen] != before {
			t.Errorf("%s: recorded after the change", step.name)
		}
		if b, _ := json.Marshal(evs[0]); strings.Contains(string(b), secret) || strings.Contains(string(b), "forge.example") {
			t.Errorf("%s: the record carries the value or its destination: %s", step.name, b)
		}
	}
	if out := logs.String(); !strings.Contains(out, "credential_set") || strings.Contains(out, secret) {
		t.Errorf("log = %q, want the refused change named and no value", out)
	}
}

// writeFaults stands in front of the store's conditional credential writes.
// Each write asks fault first: an error is the store's, false a write that
// found the row changed.
type writeFaults struct {
	store.Store
	fault func() (bool, error)
}

func (s *writeFaults) CredentialDefInsert(ctx context.Context, row credentialdef.Row) (credentialdef.Row, bool, error) {
	if ok, err := s.fault(); err != nil || !ok {
		return credentialdef.Row{}, false, err
	}
	return s.Store.CredentialDefInsert(ctx, row)
}

func (s *writeFaults) CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error) {
	if ok, err := s.fault(); err != nil || !ok {
		return credentialdef.Row{}, false, err
	}
	return s.Store.CredentialDefReplace(ctx, row, prev)
}

func (s *writeFaults) CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error) {
	if ok, err := s.fault(); err != nil || !ok {
		return credentialdef.Row{}, false, err
	}
	return s.Store.CredentialDefPutIf(ctx, row, prev)
}

func (s *writeFaults) CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error) {
	if ok, err := s.fault(); err != nil || !ok {
		return false, err
	}
	return s.Store.CredentialDefDeleteIf(ctx, prev)
}

func faultyCredentials(t *testing.T) (placedFixture, *writeFaults) {
	t.Helper()
	f := newPlacedFixture(t)
	st := &writeFaults{Store: f.st, fault: func() (bool, error) { return true, nil }}
	sealer, err := credential.NewSealer(testKEK(), "")
	must(t, err)
	f.tool.Engine = credential.NewEngine(st, sealer)
	f.tool.Engine.SetHoldsAgent(f.tool.AgentDefs.HoldsAgent)
	return f, st
}

// A change recorded and then not made leaves a second record that says so.
func TestCredentialDefAudit_ARecordedChangeThatFailsIsRecordedAsFailed(t *testing.T) {
	f, st := faultyCredentials(t)
	for _, step := range []struct {
		body, action, failed string
	}{
		{`{"op":"create","scope":"tenant","name":"S","value":"v"}`, "credential_set", ""},
		{`{"op":"create","scope":"tenant","name":"S","value":"v2"}`, "credential_set", ""},
		{`{"op":"delete","scope":"tenant","name":"S"}`, "credential_deleted", ""},
		{agentPlace, "credential_placed", ""},
		{`{"op":"set_lend_to","scope":"agent","scope_id":"orchestrator","name":"forge","lend_to":["x/reviewer"]}`, "credential_lend_set", ""},
		{`{"op":"generate","scope":"tenant","name":"K","key_type":"hmac-sha256"}`, "crypto_key_generate", " failed"},
		{`{"op":"rotate","scope":"tenant","name":"K"}`, "crypto_key_rotate", " failed"},
	} {
		st.fault = func() (bool, error) { return false, errors.New("disk full") }
		before := len(f.audit.actions())
		if _, res := credExec(t, f.tool, f.tenantOp(), step.body); !res.IsError {
			t.Fatalf("%s: %s, want the store's fault", step.body, res.Text)
		}
		evs := f.audit.actions()[before:]
		if len(evs) != 2 || changeStatus(t, evs[0]) != step.action+" intent" || changeStatus(t, evs[1]) != step.action+" failed"+step.failed {
			t.Errorf("%s: recorded %+v, want an intent of %s and that it failed", step.body, evs, step.action)
		}
		st.fault = func() (bool, error) { return true, nil }
		if _, res := credExec(t, f.tool, f.tenantOp(), step.body); res.IsError {
			t.Fatalf("%s: %s", step.body, res.Text)
		}
	}
}

// A write that loses a race is tried again under the record it already has,
// unless what it now does is another change: then the first is settled.
func TestCredentialDefAudit_ARetriedWriteIsRecordedOnceForWhatItDid(t *testing.T) {
	f, st := faultyCredentials(t)
	const body = `{"op":"create","scope":"tenant","name":"S","value":"v"}`
	reasons := func(from int) string {
		var out []string
		for _, e := range f.audit.actions()[from:] {
			out = append(out, e.ChangeStatus+" "+e.CredentialReason)
		}
		return strings.Join(out, ", ")
	}
	var tries atomic.Int32
	st.fault = func() (bool, error) {
		if tries.Add(1) > 1 {
			return true, nil
		}
		// Another replica creates the name in between.
		_, err := f.st.CredentialDefPut(f.admin, credentialdef.Row{TenantID: "tnt", Scope: "tenant", Name: "S", Backend: "inline", Definition: json.RawMessage(`{"value":{}}`)})
		return false, err
	}
	if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
		t.Fatal(res.Text)
	}
	if got, want := reasons(0), "intent created, failed created, intent replaced"; got != want {
		t.Errorf("a create that became a replacement recorded %q, want %q", got, want)
	}
	from := len(f.audit.actions())
	tries.Store(0)
	st.fault = func() (bool, error) { return tries.Add(1) > 3, nil }
	if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
		t.Fatal(res.Text)
	}
	if got := reasons(from); got != "intent replaced" {
		t.Errorf("a replacement tried four times recorded %q, want it once", got)
	}
}

// Each record says what the caller was: a member and an operator may both be
// recorded by name only, and a run is neither.
func TestCredentialDefAudit_ARecordSaysTheCallersClass(t *testing.T) {
	f := newPlacedFixture(t)
	srv := oauthtest.New(t)
	as := func(ctx context.Context, tier tools.Tier, subject string, scopes ...string) context.Context {
		return auth.WithPrincipal(tools.WithCallerTier(ctx, tier), auth.Principal{TenantID: "tnt", Subject: subject, Scopes: scopes})
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"a member":            {as(f.user(false), tools.TierMember, "ana", auth.ScopeRunsCreate), "member"},
		"a tenant operator":   {as(f.admin, tools.TierOperatorPlane, "top", auth.ScopeTenant), "operator"},
		"an admin":            {as(f.admin, tools.TierOperatorPlane, "root", auth.ScopeAdmin), "admin"},
		"a member's run":      {f.orchestratorRun(), "run"},
		"an admin's run":      {tools.WithRunID(as(f.admin, tools.TierOperatorPlane, "root", auth.ScopeAdmin), "run-1"), "run"},
		"no sign-in, no name": {tools.WithCallerTier(f.admin, tools.TierOperatorPlane), "nobody"},
	} {
		scope := "user"
		if tc.want == "run" {
			scope = "agent"
		}
		for _, body := range []string{
			`{"op":"create","scope":"` + scope + `","name":"S","value":"v"}`,
			`{"op":"generate","scope":"` + scope + `","name":"K` + strings.ReplaceAll(strings.ReplaceAll(name, " ", "_"), ",", "") + `","key_type":"hmac-sha256"}`,
			oauthCreateBody(srv, scope, "O"+strings.ReplaceAll(strings.ReplaceAll(name, " ", "_"), ",", "")),
		} {
			if tc.want == "run" && strings.Contains(body, "oauth") {
				continue // refused in a run
			}
			if _, res := credExec(t, f.tool, tc.ctx, strings.ReplaceAll(body, "'", "")); res.IsError {
				t.Fatalf("%s, %s: %s", name, body, res.Text)
			}
			b, err := json.Marshal(f.audit.last(t))
			must(t, err)
			var e struct {
				Action string `json:"action"`
				Class  string `json:"actor_class"`
			}
			must(t, json.Unmarshal(b, &e))
			if e.Class != tc.want {
				t.Errorf("%s: %s is recorded with class %q, want %q", name, e.Action, e.Class, tc.want)
			}
		}
	}
}

// A lend the agent's holder set over a value nobody is recorded for ends with
// the hold, and the child it named is refused, not given the tenant's
// credential. The next holder's own lend works again.
func TestCredentialLend_AFormerHoldersLendOfAnOperatorsValueIsRefused(t *testing.T) {
	f := newPlacedFixture(t)
	operator := tools.WithRunID(tools.WithAgentName(f.tenantOp(), "orchestrator"), "run-op")
	exec := func(ctx context.Context, body string) string {
		t.Helper()
		_, res := credExec(t, f.tool, ctx, body)
		if res.IsError {
			t.Fatalf("%s: %s", body, res.Text)
		}
		return res.Text
	}
	promote := func(subject, class, promoter string) {
		t.Helper()
		row, err := f.st.AgentDefGetActive(f.admin, "tnt", "orchestrator")
		must(t, err)
		must(t, f.st.AgentDefSetActive(f.admin, "tnt", "orchestrator", row.DefID, "", store.DefPromoter{
			Subject: &authz.SubjectRef{TenantID: "tnt", Subject: subject, Class: class}, Class: promoter}))
	}
	child := netguard.WithPinnable(runident.With(context.Background(), runident.Identity{TenantID: "tnt",
		LendEligible: true, CredentialsNoUserScope: true,
		CredentialLend: &runident.CredentialLend{Parent: "orchestrator", Child: "x/reviewer", Names: []string{"forge"}}}))
	use := func() (string, error) {
		res, _, err := f.tool.Engine.Resolve(child, "tnt", "x/reviewer", "", "forge")
		return res.Value, err
	}
	const lend = `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["x/reviewer"]}`
	const list = `{"op":"list","scope":"agent"}`

	exec(f.tenantOp(), `{"op":"create","scope":"tenant","name":"forge","value":"tenant-value"}`)
	exec(operator, `{"op":"create","scope":"agent","name":"forge","value":"op-value"}`)
	exec(f.orchestratorRun(), lend)
	if v, err := use(); err != nil || v != "op-value" {
		t.Fatalf("while ana holds the agent the child sends %q (%v)", v, err)
	}
	promote("top", "tenant", store.DefPromoterOperator)
	if v, err := use(); err == nil || !credential.HeldButUnusable(err) {
		t.Errorf("after the agent changed hands the child sends %q (%v), want a refusal", v, err)
	}
	// The value is the operator's and stays in use for the agent itself.
	if res, _, err := f.tool.Engine.Resolve(context.Background(), "tnt", "orchestrator", "", "forge"); err != nil || res.Value != "op-value" {
		t.Errorf("the agent's own run sends %q (%v), want the operator's value", res.Value, err)
	}
	if got := exec(operator, list); !strings.Contains(got, `"lend_former_holder":true`) || strings.Contains(got, `"former_holder":true`) {
		t.Errorf("list = %s, want the lend marked and not the value", got)
	}
	exec(operator, lend)
	if v, err := use(); err != nil || v != "op-value" {
		t.Errorf("after an operator set the lend the child sends %q (%v)", v, err)
	}
	if got := exec(operator, list); strings.Contains(got, "lend_former_holder") {
		t.Errorf("list = %s, want the lend no longer marked", got)
	}
}

// An operator's rotation that says nothing about lend_to ends the lend a
// member set: the answer and the audit record both name it.
func TestCredentialLend_ARotationThatDropsAMembersLendSaysSo(t *testing.T) {
	f := newPlacedFixture(t)
	operator := tools.WithRunID(tools.WithAgentName(f.tenantOp(), "orchestrator"), "run-op")
	const rotate = `{"op":"create","scope":"agent","name":"forge","value":"op-value"}`
	for _, step := range []struct {
		ctx  context.Context
		body string
	}{{operator, rotate}, {f.orchestratorRun(), `{"op":"set_lend_to","scope":"agent","name":"forge","lend_to":["x/reviewer"]}`}} {
		if _, res := credExec(t, f.tool, step.ctx, step.body); res.IsError {
			t.Fatalf("%s: %s", step.body, res.Text)
		}
	}
	if _, res := credExec(t, f.tool, operator, rotate); res.IsError || !strings.Contains(res.Text, `"lend_to_dropped":["x/reviewer"]`) {
		t.Errorf("the rotation answers %s, want the dropped lend", res.Text)
	}
	if e := f.audit.last(t); e.Action != "credential_set" || e.CredentialReason != "replaced" || strings.Join(e.CredentialLendDropped, ",") != "x/reviewer" || e.CredentialLendDroppedBy != "ana" {
		t.Errorf("recorded %+v, want ana's lend to x/reviewer dropped", e)
	}
	if _, res := credExec(t, f.tool, operator, rotate); res.IsError || strings.Contains(res.Text, "lend_to_dropped") {
		t.Errorf("a second rotation answers %s, want no dropped lend", res.Text)
	}
}

// oauthOnFaults is an OAuth credential connected through a tool whose store
// writes st can fail.
func oauthOnFaults(t *testing.T) (placedFixture, *writeFaults, *oauthtest.Server) {
	t.Helper()
	f, st := faultyCredentials(t)
	srv := oauthtest.New(t)
	srv.Set(func(s *oauthtest.Server) { s.Interval = 1 })
	f.tool.OAuth = credential.NewOAuthManager(f.tool.Engine, srv.Client(), "replica-test", nil)
	bg, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.tool.OAuth.SetBackground(bg)
	for _, body := range []string{oauthCreateBody(srv, "tenant", "docs"), `{"op":"oauth_connect_start","scope":"tenant","name":"docs"}`} {
		if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
			t.Fatalf("%s: %s", body, res.Text)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		m, err := f.tool.Engine.Get(context.Background(), credential.Identity{TenantID: "tnt", Scope: "tenant", Name: "docs"})
		if err == nil && m.OAuth.Status.State == credential.OAuthConnected {
			return f, st, srv
		}
		if time.Now().After(deadline) {
			t.Fatalf("not connected: %+v (%v)", m.OAuth, err)
		}
	}
}

// A disconnect or a delete that revoked the grant and then could not change
// the credential here did half of its work: the trail says so, and does not
// say that nothing happened. One that revoked nothing failed.
func TestCredentialDefAudit_AStopAfterTheRevocationIsRecordedAsPartial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op, action string
		serverDown bool
		want       string
	}{
		{"oauth_disconnect", "oauth_disconnect", false, "partial"},
		{"delete", "oauth_delete", false, "partial"},
		{"oauth_disconnect", "oauth_disconnect", true, "failed"},
		{"delete", "oauth_delete", true, "failed"},
	} {
		t.Run(fmt.Sprintf("%s, server down %v", tc.op, tc.serverDown), func(t *testing.T) {
			t.Parallel() // the connect polls for a second
			f, st, srv := oauthOnFaults(t)
			srv.Set(func(s *oauthtest.Server) { s.Revoke500 = tc.serverDown })
			st.fault = func() (bool, error) { return false, errors.New("disk full") }
			from := len(f.audit.actions())
			if _, res := credExec(t, f.tool, f.tenantOp(), `{"op":"`+tc.op+`","scope":"tenant","name":"docs"}`); !res.IsError {
				t.Fatalf("%s: %s, want the store's fault", tc.op, res.Text)
			}
			evs := f.audit.actions()[from:]
			if len(evs) != 2 || changeStatus(t, evs[0]) != tc.action+" intent" || changeStatus(t, evs[1]) != tc.action+" "+tc.want+" failed" ||
				(evs[1].ChangeCounts["grants_revoked"] == 1) != (tc.want == "partial") {
				t.Errorf("%s with the server down %v: recorded %+v, want an intent, then %s", tc.op, tc.serverDown, evs, tc.want)
			}
		})
	}
}

// leavingAudit ends the caller's request as soon as the intent is written.
type leavingAudit struct {
	placedAudit
	leave context.CancelFunc
}

func (s *leavingAudit) Record(e audit.Event) error {
	defer s.leave()
	return s.placedAudit.Record(e)
}

// A caller that leaves after its intent is written, while the grant is being
// revoked, leaves a change that was made and is recorded as made.
func TestCredentialDefAudit_ADisconnectOrDeleteOutlivesItsCaller(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"oauth_disconnect", "delete"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel() // the connect polls for a second
			f, _, _ := oauthOnFaults(t)
			ctx, cancel := context.WithCancel(f.tenantOp())
			defer cancel()
			sink := &leavingAudit{leave: cancel}
			f.tool.Audit = sink
			if _, res := credExec(t, f.tool, ctx, `{"op":"`+op+`","scope":"tenant","name":"docs"}`); res.IsError {
				t.Errorf("%s: %s, want it done", op, res.Text)
			}
			if evs := sink.actions(); len(evs) != 1 || evs[0].ChangeStatus != audit.ChangeIntent {
				t.Errorf("%s: recorded %+v, want its intent alone", op, evs)
			}
		})
	}
}

// Two operators retire one version at once: the trail credits the one who did.
// One that finds nothing to change records nothing.
func TestCredentialDefAudit_AMinVersionAnotherSetIsNotRecordedAsMade(t *testing.T) {
	f, st := faultyCredentials(t)
	if _, res := credExec(t, f.tool, f.tenantOp(), `{"op":"generate","scope":"tenant","name":"K","key_type":"hmac-sha256"}`); res.IsError {
		t.Fatal(res.Text)
	}
	other := credential.NewEngine(f.st, mustSealer(t))
	st.fault = func() (bool, error) {
		_, err := other.SetCryptoMinVersion(context.Background(), credential.Identity{TenantID: "tnt", Scope: "tenant", Name: "K"}, 2)
		return false, err
	}
	from := len(f.audit.actions())
	const body = `{"op":"set_min_version","scope":"tenant","name":"K","min_version":2}`
	if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError {
		t.Fatal(res.Text)
	}
	evs := f.audit.actions()[from:]
	if len(evs) != 2 || changeStatus(t, evs[0]) != "crypto_key_min_version intent" || changeStatus(t, evs[1]) != "crypto_key_min_version failed failed" {
		t.Errorf("recorded %+v, want an intent settled as failed", evs)
	}
	from = len(f.audit.actions())
	if _, res := credExec(t, f.tool, f.tenantOp(), body); res.IsError || len(f.audit.actions()) != from {
		t.Errorf("set again: %s, %d more records, want none", res.Text, len(f.audit.actions())-from)
	}
}

// settleFaults cannot write the first record it is given that settles an
// intent.
type settleFaults struct {
	placedAudit
	refused bool
}

func (s *settleFaults) Record(e audit.Event) error {
	if e.ChangeStatus != audit.ChangeIntent && !s.refused {
		s.refused = true
		return errors.New("audit store down")
	}
	return s.placedAudit.Record(e)
}

// A write tried again as another change is refused when the first one's record
// cannot be settled: it would stand in the trail as made.
func TestCredentialDefAudit_AnUnsettledIntentStopsTheRetry(t *testing.T) {
	f, st := faultyCredentials(t)
	sink := &settleFaults{}
	f.tool.Audit = sink
	st.fault = func() (bool, error) {
		_, err := f.st.CredentialDefPut(f.admin, credentialdef.Row{TenantID: "tnt", Scope: "tenant", Name: "S", Backend: "inline", Definition: json.RawMessage(`{"value":{}}`)})
		return false, err
	}
	_, res := credExec(t, f.tool, f.tenantOp(), `{"op":"create","scope":"tenant","name":"S","value":"v"}`)
	if !res.IsError || !strings.HasPrefix(res.Text, tools.AuditUnavailablePrefix) {
		t.Errorf("create = %s, want it refused for its record", res.Text)
	}
	evs := sink.actions()
	if len(evs) != 2 || changeStatus(t, evs[0]) != "credential_set intent" || changeStatus(t, evs[1]) != "credential_set failed" || evs[1].CredentialReason != "created" {
		t.Errorf("recorded %+v, want the first intent, settled in the end", evs)
	}
}

// An OAuth credential whose grant a delete has revoked is replaced with a
// secret before the delete lands: the delete goes on with the secret, as a
// change of its own. What the first one did is recorded, once, and a caller
// told of a refusal is not told that nothing happened.
func TestCredentialDefAudit_ARetryAfterTheRevocationRecordsItAsPartial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// second is what the store answers to the delete of the secret.
		second     error
		settleDown bool
		// again: the secret is replaced in turn, by an OAuth credential.
		again bool
		want  []string
	}{
		{"deleted", nil, false, false, []string{"oauth_delete intent", "oauth_delete partial failed", "credential_deleted intent"}},
		{"not deleted", errors.New("disk full"), false, false, []string{"oauth_delete intent", "oauth_delete partial failed", "credential_deleted intent", "credential_deleted failed"}},
		{"not settled", nil, true, false, []string{"oauth_delete intent", "oauth_delete partial failed"}},
		{"replaced twice, not deleted", errors.New("disk full"), false, true, []string{"oauth_delete intent", "oauth_delete partial failed",
			"credential_deleted intent", "credential_deleted failed", "oauth_delete intent", "oauth_delete failed failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // the connect polls for a second
			f, st, _ := oauthOnFaults(t)
			var sink interface {
				audit.Sink
				actions() []audit.Event
			} = &placedAudit{}
			if tc.settleDown {
				sink = &settleFaults{}
			}
			f.tool.Audit = sink
			writes := []credentialdef.Row{{TenantID: "tnt", Scope: "tenant", Name: "docs", Backend: "inline", Definition: json.RawMessage(`{"value":{}}`)}}
			if tc.again {
				rows, err := f.st.CredentialDefListAll(f.admin)
				must(t, err)
				if len(rows) != 1 {
					t.Fatalf("%s: %d credentials stored, want the OAuth one alone", tc.name, len(rows))
				}
				writes = append(writes, rows[0])
			}
			st.fault = func() (bool, error) {
				if len(writes) == 0 {
					return tc.second == nil, tc.second
				}
				_, err := f.st.CredentialDefPut(f.admin, writes[0])
				writes = writes[1:]
				return false, err
			}
			_, res := credExec(t, f.tool, f.tenantOp(), `{"op":"delete","scope":"tenant","name":"docs"}`)
			if res.IsError != (tc.second != nil || tc.settleDown) {
				t.Errorf("%s: %s", tc.name, res.Text)
			}
			if tc.settleDown && (!strings.HasPrefix(res.Text, tools.AuditUnavailablePrefix) || !strings.Contains(res.Text, "revoked") || strings.Contains(res.Text, "the change was not made")) {
				t.Errorf("%s: %q, want it refused for its record, and the revocation told", tc.name, res.Text)
			}
			var got []string
			for _, e := range sink.actions() {
				got = append(got, changeStatus(t, e))
				if (e.ChangeCounts["grants_revoked"] == 1) != (e.ChangeStatus == audit.ChangePartial) {
					t.Errorf("%s: %s counts %v, want the revocation on the partial record alone", tc.name, changeStatus(t, e), e.ChangeCounts)
				}
			}
			if strings.Join(got, ", ") != strings.Join(tc.want, ", ") {
				t.Errorf("%s: recorded %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// aheadOf runs body twice, with the audit store down and then up: refused with
// nothing stored, then done with one intent of action.
func aheadOf(t *testing.T, c *CredentialDef, ctx context.Context, body, action string) {
	t.Helper()
	list := func() string {
		_, res := credExec(t, c, ctx, `{"op":"list","scope":"tenant"}`)
		return res.Text
	}
	before := list()
	sink := &aheadSink{down: true, stored: list}
	c.Audit = sink
	if _, res := credExec(t, c, ctx, body); !res.IsError || !strings.HasPrefix(res.Text, tools.AuditUnavailablePrefix) || list() != before {
		t.Errorf("%s with the audit store down = %s, want it refused for its record and nothing stored", action, res.Text)
	}
	sink.down = false
	if _, res := credExec(t, c, ctx, body); res.IsError {
		t.Fatalf("%s: %s", action, res.Text)
	}
	if evs := sink.actions(); len(evs) != 1 || changeStatus(t, evs[0]) != action+" intent" {
		t.Errorf("%s: recorded %+v, want one intent", action, evs)
	}
	if kind, known := audit.ChangeKindOf(action); !known || kind != audit.ChangeGrants {
		t.Errorf("%s is not classified as refused when it cannot be recorded (audit.ChangeKindOf)", action)
	}
}

// A key held in a KMS, and one brought from another deployment, are recorded
// before they are stored; and one that leaves, before it does.
func TestCredentialDefAudit_AnExternalAnImportedAndAnExportedKeyAreRecordedAhead(t *testing.T) {
	_, cd, ctx, _, addr := kmsFixture(t, "tenant")
	aheadOf(t, cd, ctx, vaultKeyBody("orders", "aes-256-gcm", addr, "orders"), "crypto_key_create")

	from := newPlacedFixture(t)
	if _, res := credExec(t, from.tool, from.admin, `{"op":"generate","scope":"tenant","name":"K","key_type":"hmac-sha256"}`); res.IsError {
		t.Fatal(res.Text)
	}
	const export = `{"op":"export_key","scope":"tenant","name":"K","passphrase":"a long enough passphrase"}`
	aheadOf(t, from.tool, from.admin, export, "crypto_key_export")
	out, res := credExec(t, from.tool, from.admin, export)
	if res.IsError {
		t.Fatal(res.Text)
	}
	to := newPlacedFixture(t)
	aheadOf(t, to.tool, to.admin, `{"op":"import_key","scope":"tenant","name":"K","passphrase":"a long enough passphrase","blob":"`+out["blob"].(string)+`"}`, "crypto_key_import")
}
