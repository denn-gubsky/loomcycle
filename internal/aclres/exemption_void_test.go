package aclres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT D2's void rule needs the resolver's half: the list of a binding the
// subject is exempt from must still reach Compile, or the engine cannot see
// that the list holds an allow and the exemption lifts the deny. A stored row
// pairs the two when the list gained its allow around the write checks (a
// restore, a direct store write).
func TestResolve_AnExemptionOnAStoredListThatAllowsIsVoidAndTheDenyApplies(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if _, err := st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "mixed", Rules: json.RawMessage(
		`[{"effect":"deny","actions":["invoke"],"resources":["tool:Bash"]},{"effect":"allow","actions":["invoke"],"resources":["tool:Read"]}]`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "readers"}); err != nil {
		t.Fatal(err)
	}
	if err := st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "readers", MemberKind: "user", MemberID: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "mixed", SubjectKind: "tenant",
		ExceptGroups: []string{"readers"}}); err != nil {
		t.Fatal(err)
	}
	p, err := New(st, authz.ModeCompat, 0).Resolve(ctx, member("alice"))
	if err != nil {
		t.Fatal(err)
	}
	if got := decide(p.Effective, "invoke", "tool", "Bash"); got != authz.Denied {
		t.Errorf("invoke tool:Bash for the exempt member = %v, want denied (the exemption is void)", got)
	}
	ex := p.Effective.Exemptions()
	if len(ex) != 1 || ex[0].Binding.ACL != "mixed" || ex[0].Group != "readers" || !ex[0].Void {
		t.Errorf("exemptions = %+v, want one void exemption of mixed by readers", ex)
	}
}
