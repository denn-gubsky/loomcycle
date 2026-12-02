package wsspec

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

// IsReservedSubject reports whether s may not be a user's or a token's
// subject: PublisherApp, so no principal can publish as the workspace's
// application. PublisherRuntime is not reserved: runs started on the
// runtime's behalf (team walks, channel hooks) carry it as their user id,
// and the loop names it "the runtime" only on a workspace's own channel.
func IsReservedSubject(s string) bool {
	return s == PublisherApp
}
