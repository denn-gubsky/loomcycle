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
