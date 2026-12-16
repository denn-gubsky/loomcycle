package wsspec

import "testing"

// RFC IH §6.10, §7: an agent member's marker is reserved, classified as an
// agent (never a person) only on a workspace's own channel, and its origin
// records the user it acted for under the role agent.
func TestAgentPublisher_ReservedAndNeverAPerson(t *testing.T) {
	p := AgentPublisher("r_1")
	if !IsReservedSubject(p) || !IsReservedSubject(AgentPublisherPrefix) {
		t.Fatalf("%q is not reserved", p)
	}
	if got := PublisherKind(StoredName("ws_1", "events"), p); got != PublisherKindAgent {
		t.Errorf("on a workspace channel: %q; want agent", got)
	}
	if got := PublisherKind("app/events", p); got != PublisherKindSubject {
		t.Errorf("elsewhere: %q; want subject", got)
	}
	if run, ok := AgentOf(p); !ok || run != "r_1" {
		t.Errorf("AgentOf = %q, %v", run, ok)
	}
	if _, ok := AgentOf(AgentPublisherPrefix); ok {
		t.Error("the bare prefix names a run")
	}
	o := SurfaceAgentOrigin("bob")
	if role, ok := SurfaceRoleOf(o); !ok || role != RoleAgent {
		t.Errorf("role of %q = %q, %v; want agent", o, role, ok)
	}
	if u, ok := SurfaceActingFor(o); !ok || u != "bob" {
		t.Errorf("acting for = %q, %v", u, ok)
	}
	if _, ok := SurfaceActingFor(SurfaceRoleOrigin("participant")); ok {
		t.Error("a person's origin names a user acted for")
	}
}
