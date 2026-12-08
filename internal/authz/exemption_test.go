package authz

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// RFC HT P1: a tenant or group binding may name groups it does not apply to.

// exemptionInput is a tenant whose readers may read every document, with the
// deny list restricted (no reading /kb/restricted/**) bound tenant-wide except
// for group restricted-readers. groups is the subject's closed group set.
func exemptionInput(groups []string, restricted ACL) Input {
	return Input{
		Subject: Subject{TenantID: "acme", ID: "u", Groups: groups},
		Bindings: []Binding{
			{ACL: "readers", SubjectKind: SubjectTenant},
			{ID: "aclb_r", ACL: "restricted", SubjectKind: SubjectTenant, ExceptGroups: []string{"restricted-readers"}},
		},
		ACLs: map[string]ACLVersion{
			"readers":    {ACL: ACL{Name: "readers", Rules: []Rule{{Effect: Allow, Actions: []string{"read"}, Resources: []string{"document:tenant:/**"}}}}},
			"restricted": {ACL: restricted},
		},
		Now: time.Now(),
	}
}

var restrictedDeny = ACL{Name: "restricted", Rules: []Rule{{Effect: Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/restricted/**"}}}}

func readRestricted(t *testing.T, e *Effective) Decision {
	t.Helper()
	return e.Decide(Request{Subject: e.Subject, Action: "read",
		Resource: Resource{Type: "document", Name: "tenant:/kb/restricted/a", TenantID: "acme"}, Context: Context{Now: time.Now()}})
}

func TestBindingExemption_DeniesOutsidersAndExemptsTheGroupInEveryMode(t *testing.T) {
	for name, c := range map[string]struct {
		groups []string
		denied bool
	}{
		"a member outside the group": {nil, true},
		"a member of the group":      {[]string{"restricted-readers"}, false},
		// Subject.Groups is the nesting closure: a member of a group nested
		// in restricted-readers carries it too.
		"a nested member":   {Closure(GroupGraph{"restricted-readers": {"team"}}, []string{"team"}), false},
		"another group":     {[]string{"staff"}, true},
		"a user added late": {[]string{}, true},
	} {
		e, err := Compile(exemptionInput(c.groups, restrictedDeny))
		if err != nil {
			t.Fatal(err)
		}
		d := readRestricted(t, e)
		if got := d.Outcome == Denied; got != c.denied {
			t.Fatalf("%s: outcome %v, want denied=%v", name, d.Outcome, c.denied)
		}
		// legacy=true: the scope gate would admit the read.
		if got := Resolve(ModeCompat, d, true); got == c.denied {
			t.Errorf("%s: compat admits=%v, want %v", name, got, !c.denied)
		}
		if got := Resolve(ModeEnforce, d, true); got == c.denied {
			t.Errorf("%s: enforce admits=%v, want %v", name, got, !c.denied)
		}
		// Shadow enforces no deny, with or without an exemption: the read is
		// admitted, and only the outsider's deny is a divergence to record.
		if !Resolve(ModeShadow, d, true) {
			t.Errorf("%s: shadow refused the read; shadow never enforces a deny", name)
		}
		if got := Diverges(d, true); got != c.denied {
			t.Errorf("%s: shadow divergence=%v, want %v", name, got, c.denied)
		}
	}
}

func TestBindingExemption_ADanglingGroupExemptsNobody(t *testing.T) {
	in := exemptionInput([]string{"staff"}, restrictedDeny)
	in.Bindings[1].ExceptGroups = []string{"no-such-group"}
	e, err := Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	if d := readRestricted(t, e); d.Outcome != Denied {
		t.Errorf("an exemption naming no group: outcome %v, want denied", d.Outcome)
	}
}

func TestBindingExemption_IsVoidOnAListThatHoldsAnAllow(t *testing.T) {
	mixed := restrictedDeny
	mixed.Rules = append(append([]Rule(nil), mixed.Rules...), Rule{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}})
	e, err := Compile(exemptionInput([]string{"restricted-readers"}, mixed))
	if err != nil {
		t.Fatal(err)
	}
	if d := readRestricted(t, e); d.Outcome != Denied {
		t.Errorf("an exempt member, the list holding an allow: outcome %v, want denied (the exemption is void)", d.Outcome)
	}
	ex := e.Explain(Request{Subject: e.Subject, Action: "read", Resource: Resource{Type: "document", Name: "tenant:/kb/restricted/a", TenantID: "acme"}})
	if len(ex.Exempted) != 1 || !ex.Exempted[0].Void || ex.Exempted[0].Group != "restricted-readers" {
		t.Errorf("explain's exempted bindings: %+v, want one void exemption by restricted-readers", ex.Exempted)
	}
}

func TestBindingExemption_ExplainNamesTheSkippedBindingAndGroup(t *testing.T) {
	e, err := Compile(exemptionInput([]string{"restricted-readers"}, restrictedDeny))
	if err != nil {
		t.Fatal(err)
	}
	ex := e.Explain(Request{Subject: e.Subject, Action: "read", Resource: Resource{Type: "document", Name: "tenant:/kb/restricted/a", TenantID: "acme"}})
	if len(ex.Exempted) != 1 || ex.Exempted[0].Binding.ID != "aclb_r" || ex.Exempted[0].Group != "restricted-readers" || ex.Exempted[0].Void {
		t.Fatalf("exempted bindings: %+v", ex.Exempted)
	}
	for _, b := range ex.Applied {
		if b.ACL == "restricted" {
			t.Errorf("the exempted binding is listed as applied: %+v", ex.Applied)
		}
	}
	raw, _ := json.Marshal(ex)
	if !strings.Contains(string(raw), `"exempted_bindings":[{"binding":{"id":"aclb_r","acl":"restricted","subject_kind":"tenant","except_groups":["restricted-readers"]},"group":"restricted-readers"}]`) {
		t.Errorf("explain JSON: %s", raw)
	}
}

func TestBindingExemption_AppliesToHonoursTheExemption(t *testing.T) {
	b := Binding{ACL: "x", SubjectKind: SubjectGroup, SubjectID: "staff", ExceptGroups: []string{"restricted-readers"}}
	if !b.AppliesTo(Subject{Groups: []string{"staff"}}) {
		t.Error("a staff member outside the exempt group: AppliesTo false")
	}
	if b.AppliesTo(Subject{Groups: []string{"staff", "restricted-readers"}}) {
		t.Error("a staff member inside the exempt group: AppliesTo true")
	}
	if !b.Names(Subject{Groups: []string{"staff", "restricted-readers"}}) {
		t.Error("Names must ignore the exemption")
	}
}

func TestBindingValidate_RefusesAnExemptionItCannotHonour(t *testing.T) {
	many := make([]string, MaxExceptGroups+1)
	for i := range many {
		many[i] = fmt.Sprintf("g%d", i)
	}
	for name, b := range map[string]Binding{
		"user binding":  {ACL: "x", SubjectKind: SubjectUser, SubjectID: "alice", ExceptGroups: []string{"g"}},
		"token binding": {ACL: "x", SubjectKind: SubjectToken, SubjectID: "def", ExceptGroups: []string{"g"}},
		"built-in list": {ACL: BaselineMember, SubjectKind: SubjectTenant, ExceptGroups: []string{"g"}},
		"too many":      {ACL: "x", SubjectKind: SubjectTenant, ExceptGroups: many},
		"invalid name":  {ACL: "x", SubjectKind: SubjectTenant, ExceptGroups: []string{"bad name"}},
	} {
		if err := b.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, b)
		}
	}
	for name, b := range map[string]Binding{
		"tenant binding": {ACL: "x", SubjectKind: SubjectTenant, ExceptGroups: many[:MaxExceptGroups]},
		"group binding":  {ACL: "x", SubjectKind: SubjectGroup, SubjectID: "staff", ExceptGroups: []string{"g"}},
		"no exemption":   {ACL: "x", SubjectKind: SubjectUser, SubjectID: "alice"},
	} {
		if err := b.Validate(); err != nil {
			t.Errorf("%s: Validate refused: %v", name, err)
		}
	}
}

func TestBindingJSON_NoExemptionIsAbsent(t *testing.T) {
	raw, _ := json.Marshal(Binding{ACL: "x", SubjectKind: SubjectTenant})
	if strings.Contains(string(raw), "except_groups") {
		t.Errorf("a binding with no exemption: %s", raw)
	}
	var b Binding
	if err := json.Unmarshal([]byte(`{"acl":"x","subject_kind":"tenant","except_groups":["g"]}`), &b); err != nil || len(b.ExceptGroups) != 1 {
		t.Errorf("decode: %+v %v", b, err)
	}
}
