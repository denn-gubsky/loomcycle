package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// codeAuthorTests are the contract rows of who stored a definition's code
// (RFC JF).
func codeAuthorTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"OperatorTokenDefCountPrincipals", testOperatorTokenDefCountPrincipals},
		{"CodeAuthoringCloseIsKept", testCodeAuthoringCloseIsKept},
		{"OperatorTokenDefCreateClosesCodeAuthoring", testMintClosesCodeAuthoring},
		{"OperatorTokenDefCreateClosesCodeAuthoringConcurrently", testConcurrentMintsCloseCodeAuthoring},
		{"EachActiveCodeDef", testEachActiveCodeDef},
		{"CodeAuthorClassRoundTrip", testCodeAuthorClassRoundTrip},
	}
}

// testOperatorTokenDefCountPrincipals: each live token's (tenant, name) counts
// once, and a machine token not at all (RFC JF 4.4).
func testOperatorTokenDefCountPrincipals(t *testing.T, s store.Store) {
	ctx := context.Background()
	want := func(when string, n int) {
		t.Helper()
		if got, err := s.OperatorTokenDefCountPrincipals(ctx); err != nil || got != n {
			t.Errorf("%s: count = (%d, %v), want %d", when, got, err, n)
		}
	}
	add := func(id, name, tenant string, expires time.Time, scopes ...string) {
		t.Helper()
		row := mkOperatorTokenDef(id, name, tenant, name, "hash-"+id, scopes)
		row.ExpiresAt = expires
		if _, err := s.OperatorTokenDefCreate(ctx, row); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	want("an empty store", 0)
	add("cp-worker", "box", "acme", time.Time{}, auth.ScopeWorkersAttach)
	add("cp-metrics", "prom", "acme", time.Time{}, auth.ScopeMetricsRead)
	want("only machine tokens", 0)
	add("cp-ann", "ann", "acme", time.Time{}, auth.ScopeRunsCreate)
	want("one person", 1)
	add("cp-ann-laptop", "ann-laptop", "acme", time.Time{}, auth.ScopeRunsCreate)
	want("two credentials of one person", 2)
	add("cp-gone", "gone", "acme", time.Now().Add(-time.Hour), auth.ScopeRunsCreate)
	want("an expired token", 2)
	// A rotation: the old row lives on for its grace period under the name.
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "cp-ann", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	add("cp-ann-2", "ann", "acme", time.Time{}, auth.ScopeRunsCreate)
	want("a rotated token inside its grace", 2)
	for _, id := range []string{"cp-ann", "cp-ann-2", "cp-ann-laptop"} {
		if err := s.OperatorTokenDefSetRetiredAt(ctx, id, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	want("everything retired", 0)
}

// testCodeAuthoringCloseIsKept: not closed until somebody closes it, and then
// for good, however often it is closed.
func testCodeAuthoringCloseIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, want := range []bool{false, true, true} {
		if got, err := s.CodeAuthoringClosed(ctx); err != nil || got != want {
			t.Fatalf("after closing %d times: closed = %v (%v), want %v", i, got, err, want)
		}
		if err := s.CodeAuthoringClose(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// testMintClosesCodeAuthoring: the token that makes a second principal closes
// the default by being created, with nobody counting afterwards.
func testMintClosesCodeAuthoring(t *testing.T, s store.Store) {
	ctx := context.Background()
	closed := func(when string, want bool) {
		t.Helper()
		if got, err := s.CodeAuthoringClosed(ctx); err != nil || got != want {
			t.Fatalf("%s: closed = %v (%v), want %v", when, got, err, want)
		}
	}
	mint := func(id string, scopes ...string) {
		t.Helper()
		if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef(id, id, "acme", id, "hash-"+id, scopes)); err != nil {
			t.Fatal(err)
		}
	}
	mint("mc-0", auth.ScopeAdmin)
	mint("mc-00", auth.ScopeAdmin)
	closed("no rule set", false)
	for _, id := range []string{"mc-0", "mc-00"} {
		if err := s.OperatorTokenDefSetRetiredAt(ctx, id, time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var sawAdmins int
	s.SetCodeAuthoringRule(func(principals, admins int) bool { sawAdmins = admins; return principals > 1 })
	mint("mc-1", auth.ScopeAdmin)
	closed("one principal", false)
	mint("mc-worker", auth.ScopeWorkersAttach)
	closed("a machine beside it", false)
	mint("mc-2", auth.ScopeRunsCreate)
	closed("a second principal", true)
	if sawAdmins != 1 {
		t.Errorf("the rule was given %d live admin tokens, want 1", sawAdmins)
	}
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "mc-2", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	closed("the second one retired", true)
}

// testConcurrentMintsCloseCodeAuthoring: two first tokens minted at once each
// count the other.
func testConcurrentMintsCloseCodeAuthoring(t *testing.T, s store.Store) {
	ctx := context.Background()
	s.SetCodeAuthoringRule(func(principals, _ int) bool { return principals > 1 })
	errs := make(chan error, 2)
	for _, id := range []string{"cm-1", "cm-2"} {
		safego.Go(ctx, "test: mint", func() {
			err := errors.New("the mint panicked")
			defer func() { errs <- err }()
			_, err = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef(id, id, "acme", id, "hash-"+id, []string{auth.ScopeAdmin}))
		})
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.CodeAuthoringClosed(ctx); err != nil || !got {
		t.Errorf("closed = %v (%v) after two principals were minted at once", got, err)
	}
}

// testEachActiveCodeDef: the version in force of each definition holding code,
// in every tenant, with who stored it; nothing for a version that is not in
// force, is retired, or holds none.
func testEachActiveCodeDef(t *testing.T, s store.Store) {
	ctx := context.Background()
	agent := func(id, tenant, name, class, def string, operator, promote bool) {
		t.Helper()
		if _, err := s.AgentDefCreate(ctx, store.AgentDefRow{DefID: id, TenantID: tenant, Name: name,
			Definition: json.RawMessage(def), CodeAuthorClass: class, OperatorAuthored: operator}); err != nil {
			t.Fatal(err)
		}
		if promote {
			if err := s.AgentDefSetActive(ctx, tenant, name, id, "", store.DefPromoter{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	const code = `{"code_body":"output('x')"}`
	agent("ca-1", "acme", "a-member", store.CodeAuthorMember, code, false, true)
	agent("ca-2", "zeta", "a-legacy-operator", "", code, true, true)
	agent("ca-3", "acme", "b-unknown", "", code, false, true)
	agent("ca-4", "acme", "c-plain", "", `{"model":"m"}`, false, true)
	agent("ca-5", "acme", "d-not-active", store.CodeAuthorRun, code, false, false)
	agent("ca-6", "acme", "e-retired", store.CodeAuthorRun, code, false, true)
	if err := s.AgentDefSetRetired(ctx, "ca-6", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamDefCreate(ctx, store.TeamDefRow{DefID: "ct-1", TenantID: "acme", Name: "t",
		Definition: json.RawMessage(`{"agents":{"w":{"code_body":"x"}}}`), CodeAuthorClass: store.CodeAuthorTenantOperator}); err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "acme", "t", "ct-1", "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []struct{ id, name, class, promoter string }{
		{"ch-1", "h-legacy", "", store.DefPromoterOperator},
		{"ch-2", "h-member", store.CodeAuthorMember, store.DefPromoterOperator},
	} {
		if _, err := s.HookDefCreate(ctx, store.HookDefRow{DefID: h.id, TenantID: "acme", Name: h.name,
			Definition: json.RawMessage(`{"body":{"kind":"code-js"}}`), CodeAuthorClass: h.class}); err != nil {
			t.Fatal(err)
		}
		p := store.DefPromoter{Class: h.promoter, Subject: &authz.SubjectRef{}}
		if err := s.HookDefSetActive(ctx, "acme", h.name, h.id, "", p); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	if err := s.EachActiveCodeDef(ctx, func(d store.ActiveCodeDef) error {
		if d.Version != 1 || len(d.Definition) == 0 {
			t.Errorf("%s/%s: version %d, definition %q", d.TenantID, d.Name, d.Version, d.Definition)
		}
		got = append(got, d.Family+" "+d.TenantID+"/"+d.Name+" "+d.DefID+" by "+d.Author)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"agent acme/a-member ca-1 by member",
		"agent acme/b-unknown ca-3 by ",
		"agent zeta/a-legacy-operator ca-2 by ",
		"hook acme/h-legacy ch-1 by ",
		"hook acme/h-member ch-2 by member",
		"team acme/t ct-1 by tenant_operator",
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	stop := errors.New("stop")
	if err := s.EachActiveCodeDef(ctx, func(store.ActiveCodeDef) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("the callback's error came back as %v", err)
	}
}

// testCodeAuthorClassRoundTrip: the class survives every write and read path
// of the three planes, the snapshot's included.
func testCodeAuthorClassRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	check := func(where, got string, err error) {
		t.Helper()
		if err != nil || got != store.CodeAuthorMember {
			t.Errorf("%s: code_author_class = %q (%v), want member", where, got, err)
		}
	}
	const m = store.CodeAuthorMember
	def := json.RawMessage(`{}`)
	a := store.AgentDefRow{DefID: "cr-a", TenantID: "acme", Name: "a", Definition: def, CodeAuthorClass: m}
	tm := store.TeamDefRow{DefID: "cr-t", TenantID: "acme", Name: "t", Definition: def, CodeAuthorClass: m}
	h := store.HookDefRow{DefID: "cr-h", TenantID: "acme", Name: "h", Definition: def, CodeAuthorClass: m}
	if _, err := s.AgentDefCreate(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamDefCreate(ctx, tm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, h); err != nil {
		t.Fatal(err)
	}
	a.DefID, a.Version, tm.DefID, tm.Version, h.DefID, h.Version = "cr-a2", 2, "cr-t2", 2, "cr-h2", 2
	if ok, err := s.SnapshotRestoreAgentDef(ctx, a); err != nil || !ok {
		t.Fatalf("restore agent: %v %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreTeamDef(ctx, tm); err != nil || !ok {
		t.Fatalf("restore team: %v %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreHookDef(ctx, h); err != nil || !ok {
		t.Fatalf("restore hook: %v %v", ok, err)
	}
	for _, id := range []string{"cr-a", "cr-a2"} {
		r, err := s.AgentDefGet(ctx, id)
		check(id, r.CodeAuthorClass, err)
	}
	for _, id := range []string{"cr-t", "cr-t2"} {
		r, err := s.TeamDefGet(ctx, id)
		check(id, r.CodeAuthorClass, err)
	}
	for _, id := range []string{"cr-h", "cr-h2"} {
		r, err := s.HookDefGet(ctx, id)
		check(id, r.CodeAuthorClass, err)
	}
	agents, err := s.AgentDefListByName(ctx, "a")
	if len(agents) != 2 {
		t.Fatalf("list agents: %d (%v)", len(agents), err)
	}
	teams, err := s.TeamDefListByName(ctx, "t")
	if len(teams) != 2 {
		t.Fatalf("list teams: %d (%v)", len(teams), err)
	}
	for i := range agents {
		check("agent list", agents[i].CodeAuthorClass, nil)
		check("team list", teams[i].CodeAuthorClass, nil)
	}
	sa, err := s.SnapshotReadAgentDefs(ctx)
	for _, r := range sa {
		check("snapshot agent", r.CodeAuthorClass, err)
	}
	st, err := s.SnapshotReadTeamDefs(ctx)
	for _, r := range st {
		check("snapshot team", r.CodeAuthorClass, err)
	}
	sh, err := s.SnapshotReadHookDefs(ctx)
	for _, r := range sh {
		check("snapshot hook", r.CodeAuthorClass, err)
	}
	if len(sa) != 2 || len(st) != 2 || len(sh) != 2 {
		t.Errorf("snapshot read %d agents, %d teams, %d hooks, want 2 each", len(sa), len(st), len(sh))
	}
}
