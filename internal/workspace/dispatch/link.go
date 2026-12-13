package dispatch

import (
	"context"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// LinkCall is one call a linked workspace's application made (RFC HL §3), as
// its worker described it. It names a declared channel of the workspace,
// never a stored channel name.
type LinkCall struct {
	// Call is wsspec.LinkCallPublish, LinkCallRead, LinkCallAck,
	// LinkCallChannels, LinkCallUpdate or the worker's own LinkCallNotice;
	// anything else is the function's to refuse.
	Call    string
	Channel string
	// Body is a publish's message.
	Body []byte
	// Wait is how long a read waits for a message; Limit the most it
	// answers (0: the function's default).
	Wait  time.Duration
	Limit int
	// Cursor is a read's starting point or an ack's cursor.
	Cursor string
}

// LinkAnswer is a call's answer, as the application's HTTP answer.
type LinkAnswer struct {
	Status int
	Body   []byte
	// RetryAfter is the seconds a 429 says to wait; 0 for none.
	RetryAfter int
}

// LinkFunc performs one call on the workspace's channels. row is the
// workspace's row as the store holds it, read here and never taken from the
// worker: its tenant and its channel declaration decide what the call may
// do. A refusal is an answer like any other.
type LinkFunc func(ctx context.Context, row store.WorkspaceRow, call LinkCall) LinkAnswer

// SetLink sets what answers the workers' Link streams. Called once at boot,
// only when workspace.link is on; until then, and when never called, every
// call is refused.
func (d *Dispatcher) SetLink(f LinkFunc) { d.link.Store(&f) }

// Bounds on what a LinkStart may carry, past those wsspec gives a call. The
// handler decides what passes; these keep a worker from making the core hold
// an unbounded start.
const (
	maxLinkCall    = 16
	maxLinkChannel = 64
	// maxLinkBody is the largest message a declared channel takes (its
	// max_bytes is at most 64 KB): a bigger one the worker answers 413
	// itself.
	maxLinkBody = workspace.ChunkSize
)

// linkCalls are the call names counted under their own name; any other is
// counted as "link", so a worker cannot grow the metric's labels.
var linkCalls = map[string]bool{
	wsspec.LinkCallPublish: true, wsspec.LinkCallRead: true, wsspec.LinkCallAck: true, wsspec.LinkCallChannels: true,
	wsspec.LinkCallUpdate: true,
	wsspec.LinkCallNotice: true,
}

// Link serves one Link stream: one call of a linked workspace's application,
// through its worker.
//
// The stream is accepted exactly as an Egress stream is: only from the
// principal that attached the worker id it names, of a protocol that has the
// stream, and only for a workspace whose row is on that worker, ready and
// held by a run. What the call may do is decided from that row.
func (d *Dispatcher) Link(stream workspacepb.WorkspaceService_LinkServer) error {
	name, outcome := "link", "refused"
	defer func() { d.count(name, outcome) }()
	owner, _, _, firstFrame, err := d.openStream(stream.Context(), "link")
	if err != nil {
		return err
	}
	defer firstFrame()
	start, err := recvFirst(stream.Context(), d, "link", stream.Recv)
	firstFrame()
	if err != nil {
		return err
	}
	if err := checkLinkStart(start); err != nil {
		return err
	}
	if linkCalls[start.GetCall()] {
		name = "link_" + start.GetCall()
	}
	d.mu.Lock()
	// The id is built from what this stream's own token grants: a stream
	// naming a worker another principal attached finds nothing.
	w := d.workers[owner+"/"+start.GetWorkerId()]
	if w == nil {
		d.mu.Unlock()
		return status.Error(codes.PermissionDenied, "no worker this token grants is attached under that id")
	}
	// A worker's calls are bounded as its requests out are (G-N1): a read
	// holds its stream, a goroutine and a bus wait for up to a minute, and
	// the worker's own bound on calls in flight does not hold against a
	// client holding its token.
	if limit := w.egressLimit(); w.linkLive >= limit {
		d.refuseLocked("link", "over_limit")
		d.mu.Unlock()
		return status.Errorf(codes.ResourceExhausted, "the worker already has %d link calls in flight, its bound; this one is refused", limit)
	}
	w.linkLive++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		w.linkLive--
		d.mu.Unlock()
	}()
	select {
	case <-w.lost:
		return status.Error(codes.PermissionDenied, "the worker is no longer attached")
	default:
	}
	// A worker that predates the stream was never placed a linked
	// workspace: one that opens it is refused by name.
	if w.protocol < workspace.LinkProtocolVersion {
		return status.Errorf(codes.FailedPrecondition, "%s: the worker speaks workspace protocol %d; the link needs %d", workspace.ClassProtocolTooOld, w.protocol, workspace.LinkProtocolVersion)
	}
	// A worker lost mid-call ends the call: a read waiting on the bus
	// stops waiting rather than answering a stream no one reads.
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	safego.Go(ctx, "workspace.dispatch.link-lost", func() {
		select {
		case <-w.lost:
			cancel()
		case <-ctx.Done():
		}
	})
	row, err := d.egressRow(ctx, w, start.GetWorkspaceId(), store.WorkspaceReady)
	if err != nil {
		return err
	}
	ans := LinkAnswer{Status: http.StatusForbidden, Body: []byte(`{"error":"link_off","detail":"this runtime serves no workspace link (workspace.link is off)"}`)}
	if f := d.link.Load(); f != nil {
		ans = (*f)(ctx, row, LinkCall{
			Call: start.GetCall(), Channel: start.GetChannel(), Body: start.GetBody(),
			Wait: time.Duration(start.GetWaitMs()) * time.Millisecond, Limit: int(start.GetLimit()), Cursor: start.GetCursor(),
		})
	}
	if ctx.Err() != nil {
		outcome = "cancelled"
		return ctx.Err()
	}
	switch {
	case ans.Status >= 500:
		outcome = "failed"
	case ans.Status < 400:
		outcome = "ok"
	}
	retry := uint32(0)
	if ans.RetryAfter > 0 {
		retry = uint32(ans.RetryAfter)
	}
	return stream.Send(&workspacepb.LinkAnswer{Status: int32(ans.Status), Body: ans.Body, RetryAfterS: retry})
}

// checkLinkStart bounds what a start carries.
func checkLinkStart(s *workspacepb.LinkStart) error {
	switch {
	case !workspace.ValidID(s.GetWorkspaceId()):
		return status.Error(codes.InvalidArgument, "a malformed workspace id")
	case len(s.GetCall()) > maxLinkCall, len(s.GetChannel()) > maxLinkChannel, len(s.GetCursor()) > wsspec.MaxLinkCursorLen:
		return status.Error(codes.InvalidArgument, "the call's name, channel or cursor is too long")
	case len(s.GetBody()) > maxLinkBody:
		return status.Error(codes.InvalidArgument, "the call's body is over 64 KB")
	case s.GetWaitMs() > wsspec.MaxLinkWaitMS, s.GetLimit() > wsspec.MaxLinkReadLimit:
		return status.Errorf(codes.InvalidArgument, "a read waits at most %d ms and answers at most %d messages", wsspec.MaxLinkWaitMS, wsspec.MaxLinkReadLimit)
	}
	return nil
}
