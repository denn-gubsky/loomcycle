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
	// PersonPublisherPrefix marks a message the core published for the
	// person using a workspace's FluidUI surface (RFC HM Amendments 1, 2):
	// PersonPublisher(subject). No principal or user may carry a subject
	// with it (IsReservedSubject), so only the core's intake writes it.
	PersonPublisherPrefix = "_person:"
	// ComponentPublisherPrefix marks a message the core published for a
	// custom component of a FluidUI surface (RFC HM Amendment 3):
	// ComponentPublisher(subject), subject being the person whose page
	// showed it. A component is the agent's own code and may emit with no
	// gesture of the person's, so it is never the person's. Reserved as the
	// person's marker is.
	ComponentPublisherPrefix = "_component:"
	// AgentPublisherPrefix marks a message the core published for an agent
	// member of a shared FluidUI surface (RFC IH §6.10, D13):
	// AgentPublisher(run id). An agent's act is never a person's, never its
	// user's and never the owner's. Reserved as the person's marker is.
	AgentPublisherPrefix = "_agent:"
)

// AgentPublisher is the publisher id of a message the core published for
// the agent member whose run is runID.
func AgentPublisher(runID string) string { return AgentPublisherPrefix + runID }

// AgentOf is the run an AgentPublisher id names, and whether p is one.
func AgentOf(p string) (string, bool) {
	s, ok := strings.CutPrefix(p, AgentPublisherPrefix)
	return s, ok && s != ""
}

// ComponentPublisher is the publisher id of a message the core published
// for a custom component on the page of the person subject.
func ComponentPublisher(subject string) string { return ComponentPublisherPrefix + subject }

// ComponentOf is the person a ComponentPublisher id names (whose page showed
// the component), and whether p is one.
func ComponentOf(p string) (string, bool) {
	s, ok := strings.CutPrefix(p, ComponentPublisherPrefix)
	return s, ok && s != ""
}

// PersonPublisher is the publisher id of a message the core published for
// the person subject.
func PersonPublisher(subject string) string { return PersonPublisherPrefix + subject }

// PersonOf is the person a PersonPublisher id names, and whether p is one.
func PersonOf(p string) (string, bool) {
	s, ok := strings.CutPrefix(p, PersonPublisherPrefix)
	return s, ok && s != ""
}

// The kinds of a listener delivery's publisher (RFC HL Amendment 1, G40).
const (
	// PublisherKindApp is the workspace's application, on its own channel.
	PublisherKindApp = "app"
	// PublisherKindRuntime is the runtime, on a workspace's own channel.
	PublisherKindRuntime = "runtime"
	// PublisherKindPerson is the person using a workspace's FluidUI
	// surface: a message the core published for them (PersonPublisher),
	// never inferred from any other publisher (RFC HM Amendment 2).
	PublisherKindPerson = "person"
	// PublisherKindComponent is a custom component of a workspace's FluidUI
	// surface: a message the core published for it (ComponentPublisher).
	// The agent's code, never shown as the person's action.
	PublisherKindComponent = "component"
	// PublisherKindAgent is an agent member of a workspace's shared FluidUI
	// surface: a message the core published for it (AgentPublisher). Never
	// shown as a person's (RFC IH D13).
	PublisherKindAgent = "agent"
	// PublisherKindSubject is anyone else: a person, a token, or an agent's
	// run, which publishes as its user, so the two are not told apart.
	PublisherKindSubject = "subject"
)

// PublisherKind classifies a message's publisher p on the channel stored as
// stored. On a workspace's own channel the sentinels are exact: only the
// link writes as the application, only the runtime as _system, and only the
// core's FluidUI intake as a PersonPublisher or a ComponentPublisher.
// Elsewhere _system may be a team walk or a channel-hook run, and an
// agent's publish carries its user's id, so every other publisher is a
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
		if _, ok := PersonOf(p); ok {
			return PublisherKindPerson
		}
		if _, ok := ComponentOf(p); ok {
			return PublisherKindComponent
		}
		if _, ok := AgentOf(p); ok {
			return PublisherKindAgent
		}
	}
	return PublisherKindSubject
}

// IsReservedSubject reports whether s may not be a user's or a token's
// subject: PublisherApp, so no principal can publish as the workspace's
// application, and any PersonPublisher, ComponentPublisher or AgentPublisher
// id, so none can publish as the person using a surface, one of its
// components or one of its agent members (RFC IH §7).
// PublisherRuntime is not reserved: runs started on the runtime's behalf
// (team walks, channel hooks) carry it as their user id, and the loop names
// it "the runtime" only on a workspace's own channel.
func IsReservedSubject(s string) bool {
	return s == PublisherApp || strings.HasPrefix(s, PersonPublisherPrefix) || strings.HasPrefix(s, ComponentPublisherPrefix) ||
		strings.HasPrefix(s, AgentPublisherPrefix)
}
