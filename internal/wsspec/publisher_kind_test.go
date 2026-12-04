package wsspec

import "testing"

// RFC HL Amendment 1 (G40): the sentinels are exact only on a workspace's own
// channel; everything else, an agent's publish included, is a subject.
func TestPublisherKind_TheSentinelsAreExactOnlyOnAWorkspacesChannel(t *testing.T) {
	ws := StoredName("ws1", "events")
	for _, c := range []struct{ stored, publisher, want string }{
		{ws, PublisherApp, PublisherKindApp},
		{ws, PublisherRuntime, PublisherKindRuntime},
		{ws, "alice", PublisherKindSubject},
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
