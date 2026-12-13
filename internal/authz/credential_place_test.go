package authz

import "testing"

// `place` (RFC ID part B) stores a credential in another user's or agent's
// scope. Only the operator baselines hold it, and `manage` — which every
// member holds on its own credentials — never implies it.

func TestBaselines_PlaceCredentialOnlyForOperators(t *testing.T) {
	subj := Subject{TenantID: "acme", ID: "alice"}
	for name, want := range map[string]Outcome{
		BaselineAdmin: Allowed, BaselineTenantOperator: Allowed,
		BaselineMember: NoMatch, BaselineIsolated: NoMatch,
	} {
		e := compile(t, subj, []Binding{{ACL: name, SubjectKind: SubjectUser, SubjectID: "alice"}}, Baselines()[name])
		for _, res := range []string{"user:forge", "agent:forge"} {
			if got := ask(e, "place", "credential", res); got != want {
				t.Errorf("%s: place credential:%s = %v, want %v", name, res, got, want)
			}
		}
	}
}

func TestCatalog_ManageCredentialNeverImpliesPlace(t *testing.T) {
	subj := Subject{TenantID: "acme", ID: "alice"}
	manage := mustACL(t, `{"name":"manage-all","rules":[{"effect":"allow","actions":["manage"],"resources":["credential:*"]}]}`)
	e := compile(t, subj, []Binding{{ACL: "manage-all", SubjectKind: SubjectUser, SubjectID: "alice"}}, manage)
	if got := ask(e, "manage", "credential", "user:forge"); got != Allowed {
		t.Fatalf("manage credential:user:forge = %v, want allowed (the rule under test)", got)
	}
	for _, res := range []string{"user:forge", "agent:forge"} {
		if got := ask(e, "place", "credential", res); got == Allowed {
			t.Errorf("place credential:%s = %v under a manage-only rule, want not allowed", res, got)
		}
	}
}
