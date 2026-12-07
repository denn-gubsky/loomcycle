package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// signalsRouteFixture is a confirmed ontology declaring Memo, with documents typed
// Gadget (no class declares it) in the tenant scope and in alice's user scope.
func signalsRouteFixture(t *testing.T) (*Server, memInject, func(scope, typ string)) {
	t.Helper()
	s, mi := ontologyFixture(t)
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Classes", body: "@section classes", kids: []ontologyTestChunk{{title: "Memo"}}},
	})
	s.confirmOntology(t, mi)
	doc := &builtin.Document{Store: s.store, SqlMem: s.sqlMem}
	ctx := tools.UpdateRunPolicy(s.ontologyDocCtx(context.Background(), mi), func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant", "user"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant", "user"}}
	})
	create := func(scope, typ string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"op": "create_document", "scope": scope, "title": "a " + typ, "type": typ})
		res, err := doc.Execute(ctx, b)
		if err != nil || res.IsError {
			t.Fatalf("create_document %s %s: %v %s", scope, typ, err, res.Text)
		}
	}
	create("tenant", "Gadget")
	create("tenant", "Gadget")
	create("user", "Gadget")
	return s, mi, create
}

// opSignals is what Document op=ontology_signals answers the operator for the tenant.
func (s *Server) opSignals(t *testing.T, mi memInject) builtin.OntologySignals {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"op": "ontology_signals", "scope": "tenant"})
	res, err := s.ontologyDocument().Execute(s.ontologyDocCtx(context.Background(), mi), b)
	if err != nil || res.IsError {
		t.Fatalf("ontology_signals: %v %s", err, res.Text)
	}
	var out builtin.OntologySignals
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode signals: %v", err)
	}
	return out
}

// TestOntologyRoute_SignalsMatchTheOp (RFC GQ P6.8): GET /v1/_ontology carries the
// same signals Document op=ontology_signals answers for the same tenant, so the
// console and an agent read one count.
func TestOntologyRoute_SignalsMatchTheOp(t *testing.T) {
	s, mi, _ := signalsRouteFixture(t)

	got := s.getOntology(t, mi.Tenant)
	want := s.opSignals(t, mi)

	if got.Signals == nil {
		t.Fatal("GET /v1/_ontology carries no signals")
	}
	var gadget *builtin.UndeclaredTypeSignal
	for i := range want.UndeclaredTypes {
		if want.UndeclaredTypes[i].Type == "Gadget" {
			gadget = &want.UndeclaredTypes[i]
		}
	}
	if gadget == nil || gadget.TenantScope != 2 || gadget.OtherScopes != 1 {
		t.Fatalf("the op should count Gadget 2 in the tenant scope and 1 elsewhere: %+v", want.UndeclaredTypes)
	}
	if !reflect.DeepEqual(got.Signals.OntologySignals, want) {
		t.Errorf("route signals differ from the op's:\nroute %+v\nop    %+v", got.Signals.OntologySignals, want)
	}
	if got.Signals.Private != (ontologySignalsPrivate{}) {
		t.Errorf("nothing is private here, got %+v", got.Signals.Private)
	}
}

// TestOntologyRoute_SignalsHideNamesOnlyOtherScopesUse: a type used only in a user's
// own scope is that scope's (owner ruling, RFC GQ P6.6). The op counts it; the route
// leaves its name out and counts it under private.
func TestOntologyRoute_SignalsHideNamesOnlyOtherScopesUse(t *testing.T) {
	s, mi, create := signalsRouteFixture(t)
	create("user", "Diagnosis")

	found := false
	for _, ty := range s.opSignals(t, mi).UndeclaredTypes {
		found = found || ty.Type == "Diagnosis"
	}
	if !found {
		t.Fatal("premise: the op should list Diagnosis")
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/_ontology?tenant="+mi.Tenant, nil)
	rec := httptest.NewRecorder()
	s.handleOntology(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "diagnosis") {
		t.Errorf("the response names a type only a user scope uses: %s", rec.Body.String())
	}
	var got ontologyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Signals == nil || got.Signals.Private.Types != 1 || got.Signals.Private.TypeRows != 1 {
		t.Errorf("private = %+v, want one type on one row", got.Signals)
	}
}

// TestOntologyRoute_MemberGetsNoSignals: the signals count every scope of the tenant,
// so the op refuses a member, and the route a member may read carries none.
func TestOntologyRoute_MemberGetsNoSignals(t *testing.T) {
	s, mi, _ := signalsRouteFixture(t)
	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	req := httptest.NewRequest(http.MethodGet, "/v1/_ontology", nil).WithContext(member)
	rec := httptest.NewRecorder()
	s.handleOntology(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"signals"`) {
		t.Errorf("a member's read carries the signals: %s", rec.Body.String())
	}

	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	rec = httptest.NewRecorder()
	s.handleOntology(rec, httptest.NewRequest(http.MethodGet, "/v1/_ontology", nil).WithContext(op))
	if !strings.Contains(rec.Body.String(), `"signals"`) {
		t.Errorf("a tenant operator's read carries no signals: %s", rec.Body.String())
	}
}

// TestOntologySignalsView_HidesPrivateTypesInEnds: an end type is shown when the
// tenant scope uses it, a class declares it, or it is untyped; another is a name only
// other scopes use, so its pair is left out and counted.
func TestOntologySignalsView_HidesPrivateTypesInEnds(t *testing.T) {
	in := builtin.OntologySignals{
		UndeclaredTypes: []builtin.UndeclaredTypeSignal{
			{Type: "Gadget", Population: "chunk", N: 3, TenantScope: 1, OtherScopes: 2},
			{Type: "gadget", Population: "fact", N: 2, TenantScope: 0, OtherScopes: 2},
			{Type: "Secret", Population: "chunk", N: 4, TenantScope: 0, OtherScopes: 4},
		},
		UndeclaredKinds: []builtin.UndeclaredKindSignal{
			{Kind: "uses", N: 5, TenantScope: 2, OtherScopes: 3, Ends: []builtin.SignalEnds{
				{From: "Gadget", To: "Memo", N: 2}, {From: "Secret", To: "", N: 3},
			}},
			{Kind: "hides", N: 7, TenantScope: 0, OtherScopes: 7},
		},
		InvalidEnds: []builtin.InvalidEndsSignal{
			{Kind: "about", From: "memo", To: "Gadget", N: 1},
			{Kind: "about", From: "Secret", To: "Memo", N: 6},
		},
	}
	declared := func(t string) bool { return strings.EqualFold(t, "Memo") }

	got := ontologySignalsViewOf(in, declared)

	var types []string
	for _, ty := range got.UndeclaredTypes {
		types = append(types, ty.Type+"/"+ty.Population)
	}
	if !reflect.DeepEqual(types, []string{"Gadget/chunk", "gadget/fact"}) {
		t.Errorf("types = %v: a name the tenant scope uses is shown in every population, Secret in none", types)
	}
	if len(got.UndeclaredKinds) != 1 || got.UndeclaredKinds[0].Kind != "uses" ||
		!reflect.DeepEqual(got.UndeclaredKinds[0].Ends, []builtin.SignalEnds{{From: "Gadget", To: "Memo", N: 2}}) {
		t.Errorf("kinds = %+v", got.UndeclaredKinds)
	}
	if len(got.InvalidEnds) != 1 || got.InvalidEnds[0].From != "memo" {
		t.Errorf("invalid ends = %+v", got.InvalidEnds)
	}
	want := ontologySignalsPrivate{Types: 1, TypeRows: 4, Kinds: 1, KindStatements: 7, Ends: 2}
	if got.Private != want {
		t.Errorf("private = %+v, want %+v", got.Private, want)
	}
	if len(in.UndeclaredKinds[0].Ends) != 2 {
		t.Error("the view changed the op's answer it was given")
	}
}

// opSignalsWith is opSignals asking for the opt-in lists too.
func (s *Server) opSignalsWith(t *testing.T, mi memInject, want []string) builtin.OntologySignals {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"op": "ontology_signals", "scope": "tenant", "signals": want})
	res, err := s.ontologyDocument().Execute(s.ontologyDocCtx(context.Background(), mi), b)
	if err != nil || res.IsError {
		t.Fatalf("ontology_signals: %v %s", err, res.Text)
	}
	var out builtin.OntologySignals
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode signals: %v", err)
	}
	return out
}

// getOntologyRaw serves GET /v1/_ontology with the query given, as ctx's caller.
func (s *Server) getOntologyRaw(ctx context.Context, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handleOntology(rec, httptest.NewRequest(http.MethodGet, "/v1/_ontology"+query, nil).WithContext(ctx))
	return rec
}

// TestOntologyRoute_SignalsAllCarriesTheNewLists (RFC GQ P7.13): `?signals=all` asks the
// op for the four maintain signals, and the route carries them as the op answers them.
func TestOntologyRoute_SignalsAllCarriesTheNewLists(t *testing.T) {
	s, mi, _ := signalsRouteFixture(t)

	rec := s.getOntologyRaw(context.Background(), "?signals=all&tenant="+mi.Tenant)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rec.Code, rec.Body.String())
	}
	var got ontologyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Signals == nil {
		t.Fatal("GET ?signals=all carries no signals")
	}
	sig := got.Signals.OntologySignals
	if sig.RecurringSubjects == nil || sig.UndeclaredFields == nil || sig.NearDuplicates == nil || sig.UnusedEntries == nil {
		t.Fatalf("a maintain list is missing: recurring %v fields %v near %v unused %v",
			sig.RecurringSubjects, sig.UndeclaredFields, sig.NearDuplicates, sig.UnusedEntries)
	}
	want := s.opSignalsWith(t, mi, []string{"recurring_subjects", "undeclared_fields", "near_duplicates", "unused_entries"})
	if !reflect.DeepEqual(sig, want) {
		t.Errorf("route signals differ from the op's:\nroute %+v\nop    %+v", sig, want)
	}
}

// TestOntologyRoute_PlainGetSignalsAreUnchanged: without the parameter the route asks the
// op exactly what it asked before P7.13, so no maintain list is carried, and any value
// but `all` is refused 400 invalid_signals rather than read as the default.
func TestOntologyRoute_PlainGetSignalsAreUnchanged(t *testing.T) {
	s, mi, _ := signalsRouteFixture(t)

	got := s.getOntology(t, mi.Tenant)
	if got.Signals == nil {
		t.Fatal("GET carries no signals")
	}
	if !reflect.DeepEqual(got.Signals.OntologySignals, s.opSignals(t, mi)) {
		t.Errorf("plain GET signals differ from the op's default answer")
	}
	rec := s.getOntologyRaw(context.Background(), "?tenant="+mi.Tenant)
	for _, key := range []string{"recurring_subjects", "undeclared_fields", "near_duplicates", "unused_entries"} {
		if strings.Contains(rec.Body.String(), `"`+key+`"`) {
			t.Errorf("a plain GET carries %s: %s", key, rec.Body.String())
		}
	}

	for _, q := range []string{"?signals=", "?signals=recurring_subjects", "?signals=ALL", "?signals=all&signals=all"} {
		rec := s.getOntologyRaw(context.Background(), q+"&tenant="+mi.Tenant)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_signals") {
			t.Errorf("GET %s = %d %s, want 400 invalid_signals", q, rec.Code, rec.Body.String())
		}
	}
}

// TestOntologyRoute_MemberGetsNoMaintainSignals: `?signals=all` reads every scope of the
// tenant as the default lists do, so a member asking for it gets no signals at all.
func TestOntologyRoute_MemberGetsNoMaintainSignals(t *testing.T) {
	s, mi, _ := signalsRouteFixture(t)
	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	rec := s.getOntologyRaw(member, "?signals=all")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rec.Code, rec.Body.String())
	}
	for _, key := range []string{`"signals"`, "recurring_subjects", "unused_entries"} {
		if strings.Contains(rec.Body.String(), key) {
			t.Errorf("a member's read carries %s: %s", key, rec.Body.String())
		}
	}

	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	if body := s.getOntologyRaw(op, "?signals=all").Body.String(); !strings.Contains(body, `"unused_entries"`) {
		t.Errorf("a tenant operator's read carries no maintain signals: %s", body)
	}
}
