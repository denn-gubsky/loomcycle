package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT P1 through a real surface: a Document read under a subtree a
// tenant-wide deny keeps from everyone but one group, with the caller's set
// compiled by the resolver from stored rows, as a request's is.
func TestDocumentACL_ATenantWideDenyWithAnExemptionKeepsTheSubtreeForTheGroup(t *testing.T) {
	d, base, st := documentFixture(t)
	ctx := context.Background()
	out, res := docExec(t, d, tenantDocCtx(base, nil), `{"op":"create_document","scope":"tenant","title":"Plan","path":"/kb/restricted/plan"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	restricted := out["document_id"].(string)
	out, res = docExec(t, d, tenantDocCtx(base, nil), `{"op":"create_document","scope":"tenant","title":"Notes","path":"/kb/public/notes"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	public := out["document_id"].(string)

	if _, err := st.AclDefPut(ctx, store.AclDefRow{TenantID: "tnt", Name: "restricted",
		Rules: json.RawMessage(`[{"effect":"deny","actions":["read"],"resources":["document:tenant:/kb/restricted/**"]}]`)}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"restricted-readers", "team"} {
		if _, err := st.GroupPut(ctx, store.GroupRow{TenantID: "tnt", Name: g}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []store.GroupMemberRow{
		{TenantID: "tnt", GroupName: "restricted-readers", MemberKind: store.GroupMemberUser, MemberID: "inside"},
		{TenantID: "tnt", GroupName: "restricted-readers", MemberKind: store.GroupMemberGroup, MemberID: "team"},
		{TenantID: "tnt", GroupName: "team", MemberKind: store.GroupMemberUser, MemberID: "nested"},
	} {
		if err := st.GroupMemberAdd(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "tnt", ACLName: "restricted", SubjectKind: "tenant",
		ExceptGroups: []string{"restricted-readers", "no-such-group"}}); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		r := aclres.New(st, mode, 0)
		// "later" has no row at all: a user created after the binding, in no
		// group, is denied like any outsider.
		for subject, denied := range map[string]bool{"outside": true, "later": true, "inside": false, "nested": false} {
			eff, err := r.ResolveSubject(ctx, authz.Subject{TenantID: "tnt", ID: subject, Class: "member"})
			if err != nil {
				t.Fatal(err)
			}
			call := authz.WithMode(tenantDocCtx(base, eff), mode)
			_, res := docExec(t, d, call, `{"op":"get_document","scope":"tenant","id":"`+restricted+`"}`)
			// Shadow enforces no deny, with or without an exemption: it only
			// records the divergence (authz.Resolve).
			if denied && mode != authz.ModeShadow {
				refusedByACL(t, string(mode)+": "+subject+" reads /kb/restricted/plan", res)
			} else {
				allowed(t, string(mode)+": "+subject+" reads /kb/restricted/plan", res)
			}
			_, res = docExec(t, d, call, `{"op":"get_document","scope":"tenant","id":"`+public+`"}`)
			allowed(t, string(mode)+": "+subject+" reads /kb/public/notes", res)
		}
	}
}
