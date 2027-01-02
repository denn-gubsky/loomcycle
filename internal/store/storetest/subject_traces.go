package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunSubjectTraces runs the subject erasure's part of the contract
// (store.SubjectTraceStore). It is its own runner, as RunDefPromoter is.
func RunSubjectTraces(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"EraseDeletesTheSubjectsRowsAndOnlyThose": testSubjectTracesDelete,
		"EraseClearsNamesWithoutFreeingAnything":  testSubjectTracesClear,
		"EraseClearsAgentRegistrants":             testSubjectTracesAgentRegistrants,
		"EraseClearsVolumeCreators":               testSubjectTracesVolumeCreators,
		"EraseClearsCredentialWriters":            testSubjectTracesCredentialWriters,
		"CountSaysWhatIsKept":                     testSubjectTracesKept,
		"ASubjectWithEscapedCharactersIsFound":    testSubjectTracesEscapedSubject,
		"ASubjectIsRequired":                      testSubjectTracesNeedASubject,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func traceRun(t *testing.T, s store.Store, tenant, user string) (store.Session, store.Run) {
	t.Helper()
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, tenant, "chat", user)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_" + tenant + user, UserID: user, TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	return sess, run
}

func tracePublish(t *testing.T, s store.Store, m store.ChannelMessage) {
	t.Helper()
	m.Payload = json.RawMessage(`{"text":"hello"}`)
	if _, _, err := s.ChannelPublish(context.Background(), m, 0); err != nil {
		t.Fatal(err)
	}
}

func traceMessages(t *testing.T, s store.Store, tenant string, scope store.MemoryScope, id string) []store.ChannelMessage {
	t.Helper()
	msgs, err := s.ChannelPeek(context.Background(), tenant, "news", scope, id, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// traceErase counts, erases and holds the two to the same numbers.
func traceErase(t *testing.T, s store.Store, tenant, subject string) map[string]int {
	t.Helper()
	ctx := context.Background()
	before, err := s.SubjectTraceCount(ctx, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.SubjectTraceErase(ctx, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.SubjectTraceCount(ctx, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range store.SubjectTraceErasedFamilies() {
		n, ok := done[f]
		if !ok || n != before[f] || after[f] != 0 {
			t.Errorf("%s: counted %d, erased %d (present %v), left %d", f, before[f], n, ok, after[f])
		}
	}
	return done
}

func testSubjectTracesDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	runs := map[string]store.Run{}
	for _, who := range [][2]string{{"acme", "alice"}, {"acme", "bob"}, {"globex", "alice"}} {
		tenant, user := who[0], who[1]
		sess, run := traceRun(t, s, tenant, user)
		runs[tenant+user] = run
		tracePublish(t, s, store.ChannelMessage{Channel: "news", TenantID: tenant, Scope: store.MemoryScopeUser, ScopeID: user})
		if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: "ev-" + tenant + user, RunID: run.ID, Score: 1,
			Rationale: "about " + user, EmitterRole: "operator"}); err != nil {
			t.Fatal(err)
		}
		if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: "mp-" + tenant + user, TenantID: tenant, Scope: store.MemoryScopeAgent,
			ScopeID: "chat", Payload: json.RawMessage(`{"said":"by ` + user + `"}`), SourceSessionID: sess.ID, SourceRunID: run.ID}); err != nil {
			t.Fatal(err)
		}
	}
	done := traceErase(t, s, "acme", "alice")
	for _, f := range []string{store.SubjectTraceChannelMessages, store.SubjectTraceEvaluations, store.SubjectTraceMemoryQueue} {
		if done[f] != 1 {
			t.Errorf("%s = %d, want 1", f, done[f])
		}
	}
	for who, want := range map[string]int{"acmealice": 0, "acmebob": 1, "globexalice": 1} {
		evs, err := s.EvaluationListForRun(ctx, runs[who].ID, 10)
		if err != nil || len(evs) != want {
			t.Errorf("%s: %d evaluations (%v), want %d", who, len(evs), err, want)
		}
	}
	if n := len(traceMessages(t, s, "acme", store.MemoryScopeUser, "alice")); n != 0 {
		t.Errorf("%d of the subject's channel messages survived", n)
	}
	if len(traceMessages(t, s, "acme", store.MemoryScopeUser, "bob")) != 1 || len(traceMessages(t, s, "globex", store.MemoryScopeUser, "alice")) != 1 {
		t.Error("another person's channel messages were deleted")
	}
}

func testSubjectTracesClear(t *testing.T, s store.Store) {
	ctx := context.Background()
	tracePublish(t, s, store.ChannelMessage{Channel: "news", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "bob", PublishedByUserID: "alice"})
	tracePublish(t, s, store.ChannelMessage{Channel: "news", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "bob", PublishedByUserID: "principal:alice"})
	tracePublish(t, s, store.ChannelMessage{Channel: "news", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "bob", PublishedByUserID: "helper", Origin: "surface_agent:alice"})
	tracePublish(t, s, store.ChannelMessage{Channel: "news", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "bob", PublishedByUserID: "principal:alice2", Origin: "surface_agent:alice2"})
	ref := func(subject string) *authz.SubjectRef {
		return &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: "member"}
	}
	held := ref("bob")
	held.HeldTo = []authz.SubjectRef{*ref("alice"), *ref("carol")}
	promoters := map[string]store.DefPromoter{
		"by-member":   {Subject: ref("alice"), Class: store.DefPromoterMember},
		"by-operator": {Subject: ref("alice"), Class: store.DefPromoterOperator},
		"by-run":      {Subject: ref("alice"), Class: store.DefPromoterRun},
		"by-bob":      {Subject: ref("bob"), Class: store.DefPromoterMember},
		"held":        {Subject: held, Class: store.DefPromoterMember},
	}
	for name, p := range promoters {
		row, err := s.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: "sd-" + name, TenantID: "acme", Name: name, Definition: json.RawMessage(`{"agent":"a"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ScheduleDefSetActive(ctx, "acme", name, row.DefID, "", p); err != nil {
			t.Fatal(err)
		}
	}
	// A verdict on someone else's run keeps what was ruled, without who.
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, bobs := traceRun(t, s, "acme", "bob")
	for i, who := range [][2]string{{"acme", "alice"}, {"acme", "bob"}, {"globex", "alice"}} {
		if err := s.RunVerdictPut(ctx, store.RunVerdict{RunID: bobs.ID, Round: i + 1, Verdict: "approved", At: now, RuledByTenant: who[0], RuledBy: who[1]}); err != nil {
			t.Fatal(err)
		}
	}
	// A run nobody is the user of, and one of another tenant: an erasure in one
	// tenant writes no row of another.
	_, nobodys := traceRun(t, s, "acme", "")
	_, abroad := traceRun(t, s, "globex", "bob")
	for _, r := range []store.Run{nobodys, abroad} {
		if err := s.RunVerdictPut(ctx, store.RunVerdict{RunID: r.ID, Round: 1, Verdict: "approved", At: now, RuledByTenant: "acme", RuledBy: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	// One on alice's own run is deleted with that run, so it is not counted.
	_, own := traceRun(t, s, "acme", "alice")
	if err := s.RunVerdictPut(ctx, store.RunVerdict{RunID: own.ID, Round: 1, Verdict: "approved", At: now, RuledByTenant: "acme", RuledBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	done := traceErase(t, s, "acme", "alice")
	verdicts, err := s.RunVerdictsOf(ctx, []string{bobs.ID, nobodys.ID, abroad.ID})
	if n, a := verdicts[nobodys.ID], verdicts[abroad.ID]; len(n) != 1 || n[0].RuledBy != "" || len(a) != 1 || a[0].RuledBy != "alice" {
		t.Errorf("verdicts on nobody's run and on another tenant's = %+v, %+v, want the first cleared and the second kept", n, a)
	}
	if v := verdicts[bobs.ID]; err != nil || done[store.SubjectTraceReviewVerdicts] != 2 || len(v) != 3 ||
		v[0].RuledBy != "" || v[0].Verdict != "approved" || v[1].RuledBy != "bob" || v[2].RuledBy != "alice" {
		t.Errorf("verdicts after the erasure = %+v, %v (cleared %d), want only acme's alice gone", v, err, done[store.SubjectTraceReviewVerdicts])
	}
	if done[store.SubjectTraceDefinitionHolders] != 4 || done[store.SubjectTraceChannelPublisher] != 3 {
		t.Errorf("cleared %v, want 4 holders and 3 publishers", done)
	}
	msgs := traceMessages(t, s, "acme", store.MemoryScopeUser, "bob")
	var names []string
	for _, m := range msgs {
		names = append(names, m.PublishedByUserID+"|"+m.Origin)
	}
	if want := []string{"|", "|", "helper|surface_role:agent", "principal:alice2|surface_agent:alice2"}; !slices.Equal(names, want) {
		t.Errorf("publisher and origin of the messages = %q, want %q", names, want)
	}
	// A name the subject held is held by nobody on record, which only an
	// operator may replace; one a run promoted stays a run's.
	entries, err := s.SnapshotReadScheduleDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]store.DefPromoter{}
	for _, e := range entries {
		got[e.Name] = e.Promoter
	}
	for name, wantClass := range map[string]string{"by-member": "", "by-operator": "", "by-run": store.DefPromoterRun} {
		if p := got[name]; p.Class != wantClass || p.Subject != nil {
			t.Errorf("%s: promoter = %+v, want class %q and no subject", name, p, wantClass)
		}
	}
	for _, name := range []string{"by-bob", "held"} {
		if p := got[name]; p.Class != store.DefPromoterMember || p.Subject == nil || p.Subject.Subject != "bob" {
			t.Errorf("%s: promoter = %+v, want bob's kept", name, p)
		}
	}
	if p := got["held"]; p.Subject != nil && (len(p.Subject.HeldTo) != 1 || p.Subject.HeldTo[0].Subject != "carol") {
		t.Errorf("held to %+v, want carol only", p.Subject.HeldTo)
	}
}

// A volume and the files a deleted one left lose their creator. Both become
// "not recorded", a run's too: only an operator may then remove the volume or
// take the name.
func testSubjectTracesVolumeCreators(t *testing.T, s store.Store) {
	ctx := context.Background()
	by := func(tenant, subject, class string) store.DefPromoter {
		return store.DefPromoter{Subject: &authz.SubjectRef{TenantID: tenant, Subject: subject, Class: "member"}, Class: class}
	}
	volumes := map[string]struct {
		tenant  string
		creator store.DefPromoter
	}{
		"by-member": {"acme", by("acme", "alice", store.DefPromoterMember)},
		"by-run":    {"acme", by("acme", "alice", store.DefPromoterRun)},
		"by-bob":    {"acme", by("acme", "bob", store.DefPromoterMember)},
		"elsewhere": {"globex", by("globex", "alice", store.DefPromoterMember)},
	}
	creators := func(name, tenant string) (live, left store.DefPromoter) {
		t.Helper()
		row, err := s.VolumeDefGetByName(ctx, tenant, name)
		if err != nil {
			t.Fatal(err)
		}
		if left, err = s.VolumeDefLeftoverCreator(ctx, tenant, "gone-"+name); err != nil {
			t.Fatal(err)
		}
		return row.Creator, left
	}
	for name, v := range volumes {
		for _, n := range []string{name, "gone-" + name} {
			row, err := s.VolumeDefCreate(ctx, store.VolumeDefRow{TenantID: v.tenant, Name: n, Definition: json.RawMessage(`{"mode":"rw"}`), Creator: v.creator}, store.DefPromoter{})
			if err != nil {
				t.Fatal(err)
			}
			if n == name {
				continue
			}
			if ok, err := s.VolumeDefDelete(ctx, row, true); err != nil || !ok {
				t.Fatalf("delete %s = %v %v", n, ok, err)
			}
		}
	}
	if done := traceErase(t, s, "acme", "alice"); done[store.SubjectTraceDefinitionHolders] != 4 {
		t.Errorf("cleared %v, want 2 volumes and the files 2 left", done)
	}
	for name, v := range volumes {
		live, left := creators(name, v.tenant)
		for what, p := range map[string]store.DefPromoter{"volume": live, "files left": left} {
			if name == "by-bob" || name == "elsewhere" {
				if p.Class != v.creator.Class || p.Subject == nil || p.Subject.Subject != v.creator.Subject.Subject {
					t.Errorf("%s %s: creator = %+v, want it kept", name, what, p)
				}
			} else if p.Class != "" || p.Subject != nil {
				t.Errorf("%s %s: creator = %+v, want none recorded", name, what, p)
			}
		}
	}
}

// A registered agent stays until it expires, with nobody on record.
func testSubjectTracesAgentRegistrants(t *testing.T, s store.Store) {
	ctx := context.Background()
	by := func(tenant, subject string) store.DefPromoter {
		return store.DefPromoter{Subject: &authz.SubjectRef{TenantID: tenant, Subject: subject, Class: "member"}, Class: store.DefPromoterMember}
	}
	rows := map[string]store.DefPromoter{"acme": by("acme", "alice"), "globex": by("globex", "alice")}
	put := func(tenant, name string, by store.DefPromoter) {
		t.Helper()
		PutRegistration(t, s, store.DynamicAgent{TenantID: tenant, Name: name, Definition: []byte(`{}`), CreatedAt: time.Now(), Creator: by})
	}
	for tenant, by := range rows {
		put(tenant, "alices", by)
	}
	put("acme", "bobs", by("acme", "bob"))
	// Bob's too, made by a run also held to alice: he stays its registrant.
	held := by("acme", "bob")
	held.Subject.HeldTo = []authz.SubjectRef{*by("acme", "alice").Subject}
	put("acme", "held", held)
	if done := traceErase(t, s, "acme", "alice"); done[store.SubjectTraceDefinitionHolders] != 2 {
		t.Errorf("cleared %v, want 2 registrations", done)
	}
	for _, c := range []struct {
		tenant, name string
		want         store.DefPromoter
	}{{"acme", "alices", store.DefPromoter{}}, {"acme", "bobs", by("acme", "bob")}, {"acme", "held", by("acme", "bob")}, {"globex", "alices", by("globex", "alice")}} {
		got, err := s.DynamicAgentGet(ctx, c.tenant, c.name)
		if err != nil || !reflect.DeepEqual(got.Creator, c.want) {
			t.Errorf("%s/%s: registered by %+v (%v), want %+v", c.tenant, c.name, got.Creator, err, c.want)
		}
	}
}

// A credential the subject stored for an agent, or lent as its holder, loses
// the subject and keeps that a member wrote it: with no writer at all it would
// read as one nobody checks, and a former holder's value would be used again.
func testSubjectTracesCredentialWriters(t *testing.T, s store.Store) {
	ctx := context.Background()
	const alice, bob = `{"tenant_id":"acme","subject":"alice"}`, `{"tenant_id":"acme","subject":"bob"}`
	const erased = `{"tenant_id":"acme","subject":""}`
	const sealed = `"value":{"key_id":"k","nonce":"bg==","ciphertext":"Yw=="},"a_later_field":[1,2]`
	rows := []struct{ tenant, name, extra, want string }{
		{"acme", "wrote", `,"written_by":` + alice, `,"written_by":` + erased},
		{"acme", "lent", `,"lent_by":` + alice, `,"lent_by":` + erased},
		{"acme", "both", `,"written_by":` + alice + `,"lent_by":` + alice, `,"written_by":` + erased + `,"lent_by":` + erased},
		{"acme", "one-each", `,"written_by":` + bob + `,"lent_by":` + alice, `,"written_by":` + bob + `,"lent_by":` + erased},
		{"acme", "bobs", `,"written_by":` + bob, `,"written_by":` + bob},
		{"acme", "nobodys", ``, ``},
		{"acme", "username", `,"username":"alice"`, `,"username":"alice"`},
		{"globex", "elsewhere", `,"written_by":{"tenant_id":"globex","subject":"alice"}`, `,"written_by":{"tenant_id":"globex","subject":"alice"}`},
	}
	for _, r := range rows {
		if _, err := s.CredentialDefPut(ctx, credentialdef.Row{TenantID: r.tenant, Scope: "agent", ScopeID: "helper", Name: r.name,
			Backend: "inline", Definition: json.RawMessage("{" + sealed + r.extra + "}"), LendTo: []string{"child"}}); err != nil {
			t.Fatal(err)
		}
	}
	traceErase(t, s, "acme", "alice")
	for _, r := range rows {
		got, err := s.CredentialDefGet(ctx, r.tenant, "agent", "helper", r.name)
		if err != nil {
			t.Fatal(err)
		}
		var have, want any
		if err := errors.Join(json.Unmarshal(got.Definition, &have), json.Unmarshal([]byte("{"+sealed+r.want+"}"), &want)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(have, want) || !slices.Equal(got.LendTo, []string{"child"}) {
			t.Errorf("%s: definition = %s, lend_to = %v, want %s and the lend kept", r.name, got.Definition, got.LendTo, r.want)
		}
	}
}

func testSubjectTracesKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.SnapshotCreate(ctx, store.SnapshotRow{ID: "snap-1", CreatedAt: time.Now().UTC(), SchemaVersion: 1, ByteSize: 2, JSONContent: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	for name, def := range map[string]string{
		"owned":  `{"agent":"a","acl_owner":{"tenant_id":"acme","subject":"alice","class":"member"}}`,
		"as":     `{"agent":"a","user_id":"alice"}`,
		"bobs":   `{"agent":"a","user_id":"bob"}`,
		"longer": `{"agent":"alice","user_id":"alice2"}`,
	} {
		if _, err := s.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: "sd-" + name, TenantID: "acme", Name: name, Definition: json.RawMessage(def)}); err != nil {
			t.Fatal(err)
		}
	}
	// A run of alice's in bob's chat stays with bob's chat.
	sess, err := s.CreateSession(ctx, "acme", "chat", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_guest", UserID: "alice", TenantID: "acme"}); err != nil {
		t.Fatal(err)
	}
	traceErase(t, s, "acme", "alice")
	n, err := s.SubjectTraceCount(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]int{
		store.SubjectTraceKeptDefinitions: 2, store.SubjectTraceKeptRunsElsewhere: 1,
		store.SubjectTraceKeptTeamOwners: 0,
	} {
		if n[f] != want {
			t.Errorf("%s = %d, want %d", f, n[f], want)
		}
	}
	for _, f := range store.SubjectTraceKeptFamilies() {
		if _, ok := n[f]; !ok {
			t.Errorf("%s is not counted", f)
		}
	}
	wide, err := s.SubjectTraceCountDeployment(ctx, "alice")
	if err != nil || wide[store.SubjectTraceKeptStoredSnapshots] != 1 {
		t.Errorf("deployment-wide count = %v (%v), want one snapshot", wide, err)
	}
	for _, f := range store.SubjectTraceDeploymentFamilies() {
		if _, ok := n[f]; ok {
			t.Errorf("%s belongs to the whole deployment and is in a tenant's count", f)
		}
		if _, ok := wide[f]; !ok {
			t.Errorf("%s is not counted", f)
		}
	}
}

// A definition is written with <, > and & escaped; Postgres' JSONB prints them
// plain. Either way it names the subject.
func testSubjectTracesEscapedSubject(t *testing.T, s store.Store) {
	ctx := context.Background()
	const who = `r&d <"lead"> é`
	def, err := json.Marshal(map[string]string{"agent": "a", "user_id": who})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: "sd-1", TenantID: "acme", Name: "n", Definition: def}); err != nil {
		t.Fatal(err)
	}
	n, err := s.SubjectTraceCount(ctx, "acme", who)
	if err != nil || n[store.SubjectTraceKeptDefinitions] != 1 {
		t.Errorf("%d definitions name %q (%v), want 1", n[store.SubjectTraceKeptDefinitions], who, err)
	}
}

func testSubjectTracesNeedASubject(t *testing.T, s store.Store) {
	if _, err := s.SubjectTraceCount(context.Background(), "acme", ""); err == nil {
		t.Error("a count of no subject was answered")
	}
	if _, err := s.SubjectTraceErase(context.Background(), "acme", ""); err == nil {
		t.Error("an erase of no subject ran")
	}
}
