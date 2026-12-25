package authz

import (
	"context"
	"errors"
	"testing"
)

func TestResolveHeld_IsHeldToEachSubjectAndNeverToOneFewer(t *testing.T) {
	deny := mustACL(t, `{"name":"d","rules":[{"effect":"deny","actions":["invoke"],"resources":["tool:Bash"]}]}`)
	sets := map[string]*Effective{
		"eve": compile(t, Subject{TenantID: "t", ID: "eve"}, nil),
		"dev": compile(t, Subject{TenantID: "t", ID: "dev"}, []Binding{{ACL: "d", SubjectKind: SubjectTenant}}, deny),
	}
	resolve := func(_ context.Context, s Subject) (*Effective, error) {
		if s.ID == "fault" {
			return nil, errors.New("store down")
		}
		return sets[s.ID], nil
	}
	dev := SubjectRef{TenantID: "t", Subject: "dev"}
	eff, err := ResolveHeld(context.Background(), resolve, Subject{TenantID: "t", ID: "eve"}, []SubjectRef{dev})
	if err != nil || ask(eff, "invoke", "tool", "Bash") != Denied {
		t.Fatalf("held set: %v, want dev's deny in it", err)
	}
	// What it records resolves to the same rules again.
	ref := eff.Ref()
	if ref == nil || ref.Subject != "eve" || len(ref.HeldTo) != 1 || !ref.HeldTo[0].Same(dev) {
		t.Errorf("Ref() = %+v, want eve held to dev", ref)
	}
	for _, id := range []string{"fault", "unknown"} {
		if eff, err := ResolveHeld(context.Background(), resolve, Subject{ID: "eve"}, []SubjectRef{{Subject: id}}); err == nil {
			t.Errorf("a set held to %q, whose rules cannot be read, resolved: %+v", id, eff)
		}
	}
}

func TestStrictestMode_CountsEverySubjectsTenant(t *testing.T) {
	modeOf := func(tenant string) Mode {
		if tenant == "strict" {
			return ModeEnforce
		}
		return ModeCompat
	}
	if m := StrictestMode(modeOf, "t", []SubjectRef{{TenantID: "t"}, {TenantID: "strict"}}); m != ModeEnforce {
		t.Errorf("mode = %v, want enforce", m)
	}
	if m := StrictestMode(modeOf, "t", nil); m != ModeCompat {
		t.Errorf("mode = %v, want compat", m)
	}
}
