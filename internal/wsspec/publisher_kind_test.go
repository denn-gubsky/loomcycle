package wsspec

import "testing"

// RFC HL Amendment 1 (G40), RFC HM Amendment 2: on a workspace's own channel
// the sentinels are exact, the person only by the core's marker; everywhere
// else, an agent's publish included, a publisher is a subject.
func TestPublisherKind_TheSentinelsAreExactOnlyOnAWorkspacesChannel(t *testing.T) {
	ws := StoredName("ws1", "events")
	for _, c := range []struct{ stored, publisher, want string }{
		{ws, PublisherApp, PublisherKindApp},
		{ws, PublisherRuntime, PublisherKindRuntime},
		{ws, "alice", PublisherKindSubject},
		{ws, PersonPublisher("alice"), PublisherKindPerson},
		{"app/events", PersonPublisher("alice"), PublisherKindSubject},
		{"app/events", PublisherRuntime, PublisherKindSubject},
		{"app/events", PublisherApp, PublisherKindSubject},
		{"app/events", "bob", PublisherKindSubject},
		{ws, "", ""},
	} {
		if got := PublisherKind(c.stored, c.publisher); got != c.want {
			t.Errorf("PublisherKind(%q, %q) = %q, want %q", c.stored, c.publisher, got, c.want)
		}
	}
}

// The person's marker is reserved as the application's id is: no principal
// or user can be given it, so only the core writes it.
func TestIsReservedSubject_ReservesThePersonsMarker(t *testing.T) {
	for _, s := range []string{PublisherApp, PersonPublisher("alice"), PersonPublisherPrefix} {
		if !IsReservedSubject(s) {
			t.Errorf("%q is not reserved", s)
		}
	}
	for _, s := range []string{"alice", PublisherRuntime, "person:alice", "_personal"} {
		if IsReservedSubject(s) {
			t.Errorf("%q is reserved", s)
		}
	}
	if p, ok := PersonOf(PersonPublisher("alice")); !ok || p != "alice" {
		t.Errorf("PersonOf = %q, %v", p, ok)
	}
	if _, ok := PersonOf(PersonPublisherPrefix); ok {
		t.Error("an empty person was read")
	}
}

