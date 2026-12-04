package wsspec

import "strings"

// The publishers a workspace channel's messages carry when no person or
// agent wrote them (RFC HL §2, B6). The loop names them in the trusted line
// it puts before each message, so the model is told who sent it without
// reading the store's sentinel.
const (
	// PublisherApp is the workspace's application: a process the agent
	// started there, publishing through the link.
	PublisherApp = "_workspace_app"
	// PublisherRuntime is the runtime itself (its notices on RuntimeChannel,
	// and every internal publish). It is channels.SystemPublisherUserID,
	// which this leaf cannot import; a test keeps the two equal.
	PublisherRuntime = "_system"
)

// The kinds of a listener delivery's publisher (RFC HL Amendment 1, G40).
const (
	// PublisherKindApp is the workspace's application, on its own channel.
	PublisherKindApp = "app"
	// PublisherKindRuntime is the runtime, on a workspace's own channel.
	PublisherKindRuntime = "runtime"
	// PublisherKindSubject is anyone else: a person, a token, or an agent's
	// run, which publishes as its user, so the two are not told apart.
	PublisherKindSubject = "subject"
)

// PublisherKind classifies a message's publisher p on the channel stored as
// stored. Only on a workspace's own channel are the two sentinels exact:
// there only the link writes as the application and only the runtime as
// _system. Elsewhere _system may be a team walk or a channel-hook run, and
// an agent's publish carries its user's id, so every other publisher is a
// subject. "" for no publisher.
func PublisherKind(stored, p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(stored, ChannelPrefix) {
		switch p {
		case PublisherApp:
			return PublisherKindApp
		case PublisherRuntime:
			return PublisherKindRuntime
		}
	}
	return PublisherKindSubject
}

// IsReservedSubject reports whether s may not be a user's or a token's
// subject: PublisherApp, so no principal can publish as the workspace's
// application. PublisherRuntime is not reserved: runs started on the
// runtime's behalf (team walks, channel hooks) carry it as their user id,
// and the loop names it "the runtime" only on a workspace's own channel.
func IsReservedSubject(s string) bool {
	return s == PublisherApp
}
