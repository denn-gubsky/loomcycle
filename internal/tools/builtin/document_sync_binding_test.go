package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// countingPeer counts every request; it answers like stubDocPeer.
func countingPeer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	inner := newStubDocPeer().handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// userDocCtx is a run granted the user document scope and the sync grant,
// bound to eff.
func userDocCtx(base context.Context, eff *authz.Effective) context.Context {
	return tools.WithRunPolicy(base, tools.RunPolicy{
		Memory:       tools.MemoryPolicyValue{AllowedScopes: []string{"user"}},
		SqlMem:       tools.SqlMemPolicyValue{AllowedScopes: []string{"user"}},
		DocumentSync: tools.DocumentSyncPolicyValue{Pull: true, Push: true},
		ACL:          eff,
	})
}

func bindingFixture(t *testing.T) (*Document, context.Context, *atomic.Int64) {
	t.Helper()
	srv, n := countingPeer(t)
	d, ctx, _ := documentFixture(t)
	d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{"peerA": {Config: config.DocumentSourceConfig{BaseURL: srv.URL}}}}
	return d, ctx, n
}

// syncBindingBothTiers runs fn on SQLite and on Postgres, each with a peer that
// counts the requests it receives bound as source peerA.
func syncBindingBothTiers(t *testing.T, fn func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64)) {
	t.Helper()
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		srv, n := countingPeer(t)
		d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{"peerA": {Config: config.DocumentSourceConfig{BaseURL: srv.URL}}}}
		fn(t, d, ctx, n)
	})
}

func syncNewDoc(t *testing.T, d *Document, ctx context.Context, title, path string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"op": "create_document", "scope": "user", "title": title, "path": path})
	out, res := docExec(t, d, ctx, string(body))
	if res.IsError {
		t.Fatalf("create_document: %s", res.Text)
	}
	return asStr(out["document_id"])
}

func syncDo(t *testing.T, d *Document, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, res := docExec(t, d, ctx, body)
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return out
}

// RFC IC 3.2: set_remote records the binding as a row — direction, conflict
// rule, auto and who made it — and answers exactly as before.
func TestDocumentSyncBinding_SetRemoteRecordsTheBindingWithItsIdentity(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
		out := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r","direction":"push","conflict_rule":"hold","auto":true}`, docID))
		if len(out) != 4 || out["bound"] != true || out["remote_ref"] != "/docs/r" {
			t.Errorf("set_remote answer = %v, want the four keys it always had", out)
		}
		b := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
		want := map[string]any{"bound": true, "source": "peerA", "remote_ref": "/docs/r", "kind": "loomcycle", "direction": "push",
			"conflict_rule": "hold", "auto": true, "tenant_id": "tnt", "subject": "u1", "agent": tools.AgentName(ctx), "state": "never_synced", "legacy": false}
		for k, v := range want {
			if b[k] != v {
				t.Errorf("get_binding %s = %v, want %v (all: %v)", k, b[k], v, b)
			}
		}
		if peerCalls.Load() != 0 {
			t.Errorf("binding reached the peer %d times, want none", peerCalls.Load())
		}
		// Defaults: pull, local, not auto.
		other := syncNewDoc(t, d, ctx, "Other", "/kb/other")
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/o"}`, other))
		b = syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, other))
		if b["direction"] != "pull" || b["conflict_rule"] != "local" || b["auto"] != false {
			t.Errorf("default binding = %v, want pull/local/not auto", b)
		}
		for _, bad := range []string{`"direction":"sideways"`, `"conflict_rule":"mine"`} {
			_, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/o",%s}`, other, bad))
			if !res.IsError {
				t.Errorf("set_remote with %s was accepted", bad)
			}
		}
	})
}

// A document bound before RFC IC carries `_remote` and no row: get_binding
// reads it in place as a pull binding of kind loomcycle whose subject is the
// root's author, writing nothing; a sync turns it into a row and removes the
// field.
func TestDocumentSyncBinding_LegacyRemoteFieldIsReadAsAPullBindingAndMigratedBySync(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		_ = peerCalls
		docID := syncNewDoc(t, d, ctx, "Old", "/kb/old")
		// A root made by create_document has no revision row; the document's
		// earliest one (this chunk's, written as u1) names its author.
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"Part","body":"text"}`, docID))
		root := asStr(syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, docID))["root_chunk_id"])
		rev := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, root))["revision"]
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%v,"fields":{"_remote":{"source":"peerA","ref":"/docs/remote"},"keep":"me"}}`, root, rev))

		b := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
		if b["legacy"] != true || b["direction"] != "pull" || b["kind"] != "loomcycle" || b["subject"] != "u1" || b["remote_ref"] != "/docs/remote" {
			t.Errorf("legacy binding = %v", b)
		}
		if l := syncDo(t, d, ctx, `{"op":"list_bindings","scope":"user"}`); len(l["bindings"].([]any)) != 0 {
			t.Errorf("get_binding wrote a row: %v", l)
		}

		if _, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); res.IsError {
			t.Fatalf("sync of a legacy binding: %s", res.Text)
		}
		b = syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
		if b["legacy"] != false || b["state"] != "in_sync" || b["last_outcome"] != "ok" || b["subject"] != "u1" {
			t.Errorf("binding after sync = %v, want a row in_sync acting as u1", b)
		}
		fields, _ := json.Marshal(syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, root))["fields"])
		if strings.Contains(string(fields), "_remote") || !strings.Contains(string(fields), `"keep":"me"`) {
			t.Errorf("root fields after the migration = %s, want _remote gone and the rest kept", fields)
		}
	})
}

// unbind removes the binding row, its base and a legacy field, and never
// contacts the remote; deleting a document ends its binding too (Q6).
func TestDocumentSyncBinding_UnbindRemovesTheBindingAndBaseAndNeverTouchesTheRemote(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
		key, _, err := d.resolveScope(ctx, "user")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.saveSyncBase(ctx, key, docID, []editionPart{{id: "c1", anchor: "a", stableID: "s1", body: "text"}}); err != nil {
			t.Fatal(err)
		}
		before := peerCalls.Load()
		out := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"unbind","scope":"user","id":%q}`, docID))
		if out["unbound"] != true || out["source"] != "peerA" {
			t.Errorf("unbind = %v", out)
		}
		if peerCalls.Load() != before {
			t.Errorf("unbind reached the remote")
		}
		if b := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["bound"] != false {
			t.Errorf("after unbind get_binding = %v", b)
		}
		for _, table := range []string{"document_sync_base", "document_sync_base_text"} {
			res, err := d.query(ctx, key, `SELECT count(*) FROM `+table)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := asInt64(res.Rows[0][0]); n != 0 {
				t.Errorf("%s keeps %d rows after unbind", table, n)
			}
		}
		if again := syncDo(t, d, ctx, fmt.Sprintf(`{"op":"unbind","scope":"user","id":%q}`, docID)); again["unbound"] != false {
			t.Errorf("a second unbind = %v, want unbound false", again)
		}

		// Deleting a bound document ends its binding.
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
		syncDo(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, docID))
		res, err := d.query(ctx, key, `SELECT count(*) FROM document_sync_bindings`)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := asInt64(res.Rows[0][0]); n != 0 {
			t.Errorf("a deleted document keeps its binding row")
		}
	})
}

// list_bindings lists the scope's bindings, under_path narrowing it to the
// documents named there.
func TestDocumentSyncBinding_ListFiltersByUnderPath(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, peerCalls *atomic.Int64) {
		_ = peerCalls
		a := syncNewDoc(t, d, ctx, "A", "/team/a")
		b := syncNewDoc(t, d, ctx, "B", "/team/sub/b")
		c := syncNewDoc(t, d, ctx, "C", "/other/c")
		syncNewDoc(t, d, ctx, "Unbound", "/team/u")
		for _, id := range []string{a, b, c} {
			syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/r/%s"}`, id, id))
		}
		ids := func(out map[string]any) []string {
			var got []string
			for _, e := range out["bindings"].([]any) {
				got = append(got, asStr(e.(map[string]any)["document_id"]))
			}
			sort.Strings(got)
			return got
		}
		all := ids(syncDo(t, d, ctx, `{"op":"list_bindings","scope":"user"}`))
		if len(all) != 3 {
			t.Errorf("list_bindings = %v, want the three bound documents", all)
		}
		team := ids(syncDo(t, d, ctx, `{"op":"list_bindings","scope":"user","under_path":"/team"}`))
		want := []string{a, b}
		sort.Strings(want)
		if strings.Join(team, ",") != strings.Join(want, ",") {
			t.Errorf("under /team = %v, want %v", team, want)
		}
		if lim := syncDo(t, d, ctx, `{"op":"list_bindings","scope":"user","limit":1}`); len(lim["bindings"].([]any)) != 1 || lim["truncated"] != true {
			t.Errorf("limit 1 = %v", lim)
		}
	})
}

// Q11: a sync acts as the subject that made the binding, and asks that
// subject's CURRENT rules every time: revoking its write right stops the next
// sync, whoever calls it.
func TestDocumentSyncBinding_RevokingTheSubjectsWriteRefusesTheNextSync(t *testing.T) {
	d, ctx, _ := bindingFixture(t)
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}}
	subjectSet := func(rules ...authz.Rule) *authz.Effective {
		eff := aclSet(t, rules...)
		eff.Subject.Class = "member"
		return eff
	}
	binder := userDocCtx(ctx, subjectSet(allowAll))
	docID := syncNewDoc(t, d, binder, "Local", "/kb/local")
	syncDo(t, d, binder, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/remote"}`, docID))

	var current *authz.Effective
	asked := 0
	d.SubjectACL = func(_ context.Context, subj authz.Subject) (*authz.Effective, error) {
		asked++
		if subj.ID != "u1" || subj.TenantID != "tnt" || subj.Class != "member" {
			return nil, errors.New("asked about the wrong subject")
		}
		return current, nil
	}
	operator := aclSet(t, allowAll)
	operator.Subject.ID = "op1"
	opCtx := userDocCtx(ctx, operator)

	current = subjectSet(allowAll)
	if _, res := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); res.IsError {
		t.Fatalf("sync while the subject may write: %s", res.Text)
	}
	if asked == 0 {
		t.Fatalf("the binding subject's rules were never asked")
	}
	current = subjectSet(allowAll, denyRule("write", "document:user"))
	_, res := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "may no longer write") {
		t.Errorf("sync after the subject lost write = %v %s, want a refusal", res.IsError, res.Text)
	}
	// With no resolver, a sync by anyone but the subject fails closed.
	d.SubjectACL = nil
	if _, res := docExec(t, d, opCtx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); !res.IsError || !strings.Contains(res.Text, "binding_subject_unverifiable") {
		t.Errorf("sync with no resolver = %v %s, want binding_subject_unverifiable", res.IsError, res.Text)
	}
}

// The sync verb (RFC IC 3.8): a caller denied sync may not bind, sync or
// unbind, though it may still write the document and read its binding.
func TestDocumentSync_ADenyOfSyncRefusesEveryBindingOp(t *testing.T) {
	d, ctx, _ := bindingFixture(t)
	docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID))
	denied := userDocCtx(ctx, aclSet(t,
		authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}},
		denyRule("sync", "document:user:/kb/**")))
	for _, call := range []string{
		`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`,
		`{"op":"sync","scope":"user","id":%q}`,
		`{"op":"unbind","scope":"user","id":%q}`,
	} {
		_, res := docExec(t, d, denied, fmt.Sprintf(call, docID))
		if !res.IsError || !strings.Contains(res.Text, "sync on document:user") {
			t.Errorf("%s with sync denied = %v %s", call, res.IsError, res.Text)
		}
	}
	if b := syncDo(t, d, denied, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["bound"] != true {
		t.Errorf("get_binding with sync denied = %v, want the binding (it asks read)", b)
	}
	if _, res := docExec(t, d, denied, fmt.Sprintf(`{"op":"set_path","scope":"user","id":%q,"path":"/kb/renamed"}`, docID)); res.IsError {
		t.Errorf("a write the deny does not name was refused: %s", res.Text)
	}
}

// Every op the sync verb is asked on asks it of the document, with write beside
// it; resolve_conflict is reserved until the op exists.
func TestDocumentACL_SyncVerbOpsAskSyncAndWrite(t *testing.T) {
	for _, op := range docSyncVerbOps {
		rule, ok := docACLOps[op]
		if !ok {
			if op != "resolve_conflict" {
				t.Errorf("%s is in docSyncVerbOps but the tool has no such op", op)
			}
			continue
		}
		if rule.verb != "sync" || rule.also != "write" || rule.target != docACLDocument {
			t.Errorf("%s = %+v, want sync with write on its document", op, rule)
		}
	}
	for op, rule := range docACLOps {
		if rule.also != "" && rule.target != docACLDocument {
			t.Errorf("%s asks a second verb on a target only docACLDocument serves", op)
		}
	}
	if spec, ok := authz.TypeSpecOf("document"); !ok || !containsString(spec.Verbs, "sync") {
		t.Errorf("the catalog's document verbs %v lack sync", spec.Verbs)
	}
}

// syncActor is who a sync outside a run acts as: its run identity is the
// binding's tenant and subject with no agent, and a credential resolves for
// that subject before the tenant's.
func TestSyncActor_ResolvesTheSubjectsCredentialOverTheTenants(t *testing.T) {
	_, _, s := documentFixture(t)
	creds := peerCredsOver(t, s,
		tenantCred("tnt", "peer", "tenant-value"),
		storedCred{tenant: "tnt", scope: "user", scopeID: "u1", name: "peer", value: "user-value"},
		tenantCred("tnt", "only-tenant", "tenant-only"))
	a := syncBinding{TenantID: "tnt", Subject: "u1"}.actor()
	ctx := a.context(context.Background())
	if id := tools.RunIdentity(ctx); id.TenantID != "tnt" || id.UserID != "u1" || id.AgentID != "" {
		t.Errorf("actor context identity = %+v", id)
	}
	if v, err := creds.ResolveAs(ctx, a, "peer", "https://peer.example.com"); err != nil || v != "user-value" {
		t.Errorf("ResolveAs(peer) = %q, %v; want the subject's own", v, err)
	}
	if v, err := creds.ResolveAs(ctx, a, "only-tenant", "https://peer.example.com"); err != nil || v != "tenant-only" {
		t.Errorf("ResolveAs(only-tenant) = %q, %v; want the tenant's", v, err)
	}
	other := syncActor{TenantID: "tnt", Subject: "u2"}
	if v, err := creds.ResolveAs(ctx, other, "peer", "https://peer.example.com"); err != nil || v != "tenant-value" {
		t.Errorf("another subject's ResolveAs(peer) = %q, %v; want the tenant's", v, err)
	}
}
