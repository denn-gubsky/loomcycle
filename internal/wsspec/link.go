package wsspec

// What the two ends of a workspace's link agree on (RFC HL §3): the calls an
// application makes, the bounds on a read, the cursor a workspace reads its
// channels under and the publisher its messages are recorded as. Here, below
// both, because the worker that carries a call and the core's handler that
// performs it sit side by side and import neither the other.

// The calls an application makes on its link, LinkStart.call on the worker
// protocol and the first path segment of its address.
const (
	// LinkCallPublish publishes one message on a from: app channel.
	LinkCallPublish = "publish"
	// LinkCallRead reads a from: agent channel after the workspace's cursor,
	// waiting for a message when there is none.
	LinkCallRead = "read"
	// LinkCallAck commits the workspace's cursor on a from: agent channel.
	LinkCallAck = "ack"
	// LinkCallChannels answers the workspace's declaration.
	LinkCallChannels = "channels"
	// LinkCallUpdate is a post to the workspace's update address, carried
	// by the worker and never named by an application on its link (RFC HL
	// D9, plan B12): a publish on UpdateChannel when the workspace declares
	// it from: app, else refused not_declared, and the worker queues the
	// post for await as it did before the link.
	LinkCallUpdate = "update"
	// LinkCallNotice carries one of the worker's own notices (notices.go):
	// never an application's call, so the worker's address refuses it.
	LinkCallNotice = "notice"
)

// UpdateChannel is the declared channel a linked workspace's update address
// publishes on (RFC HL D9).
const UpdateChannel = "update"

// The bounds on a read (RFC HL P2 plan, ruling 10).
const (
	// MaxLinkWaitMS is the longest a read waits for a message.
	MaxLinkWaitMS = 60_000
	// MaxLinkReadLimit is the most messages one read answers, and the
	// number answered when the call names none.
	MaxLinkReadLimit = 16
	// MaxLinkAnswerBytes bounds one answer's body.
	MaxLinkAnswerBytes = 1 << 20
	// MaxLinkCursorLen bounds a cursor a call carries: a message id.
	MaxLinkCursorLen = 128
)

// LinkSubscriber is the cursor's subscriber a workspace's applications read
// its from: agent channels under (RFC HL §1.1, plan B9): one per workspace,
// shared by every process in it, apart from the agent's own reads.
func LinkSubscriber(workspaceID string) string { return "ws:" + workspaceID }
