package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// A workspace's app address (RFC IO §4.1): where its program calls the
// runtime as the run that owns the workspace, with POST /v1/call and GET
// /v1/self. The worker keeps nothing of the call: each goes to the core as
// one Api stream over the worker's own connection, naming the workspace the
// request arrived on, and the core decides it from the workspace's row and
// the run that holds it.
//
// The address is made as the link's is (link.go), with an instance and a
// secret of its own: a loopback port with a 256-bit secret path and a Host
// check on the host engine, a relay in the session's own network namespace
// on the container engine. Its bounds and lifetime are its own: a request is
// at most workspace.ApiMaxRequestBytes, an answer
// workspace.ApiMaxAnswerBytes. It goes with the workspace's servers (a
// removal, a park, a restore), so a reopened durable workspace's processes
// are given a new address and nothing serves the old.
//
// A process is given the address only when the op that starts it carries
// OpStart.api, which the core sets from the owning run's grant; the address
// itself grants nothing the core does not check again at each call.

// apiKey carries an op's OpStart.api in its ctx, beside the link's flag the
// op's functions are passed.
type apiKey struct{}

func withAPI(ctx context.Context, on bool) context.Context {
	return context.WithValue(ctx, apiKey{}, on)
}

func apiOf(ctx context.Context) bool {
	on, _ := ctx.Value(apiKey{}).(bool)
	return on
}

// maxApiRelayFrame bounds one call's frame from the relay: a request at the
// bound in base64 and room for the frame's other fields.
const maxApiRelayFrame = workspace.ApiMaxRequestBytes*4/3 + 16<<10

// maxApiRelayAnswer bounds one answer frame the worker sends the relay.
const maxApiRelayAnswer = workspace.ApiMaxAnswerBytes*4/3 + 64<<10

// apiAnswerWait bounds one call, program to core and back: a tool call may
// run long (a large export), but not without end. The worker cancels the
// core's call at it and answers 504, so a call nobody waits for does not run
// on; the address itself waits a little longer (apiAddressWait), so the
// worker's answer, not a bare give-up, is what the program sees.
const (
	apiAnswerWait  = 10 * time.Minute
	apiAddressWait = apiAnswerWait + 30*time.Second
)

// apiDeadlineSlack is how far ahead of the worker's own clock the core may
// end a call for its deadline: the two time the same wait on machines whose
// clocks drift apart a little over ten minutes.
const apiDeadlineSlack = time.Second

// setAPI records whether workspace id's processes get the app address, as
// its latest cell said: a kernel outlives the cell that started it. A
// workspace whose flag goes off loses its address at once: a kernel (or
// any process) started with it keeps only a dead URL, and the next process
// given an address gets a new one with a new secret. The core no longer
// gives the workspace the address (its run lost the grant, or the switch
// went off), so nothing on the worker may keep serving the old one.
func (s *servers) setAPI(id string, on bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.init()
	var stale *linkServer
	if on {
		s.apiOn[id] = true
	} else {
		delete(s.apiOn, id)
		stale = s.apis[id]
		delete(s.apis, id)
	}
	s.mu.Unlock()
	if stale != nil {
		stale.close()
	}
}

func (s *servers) isAPI(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiOn[id]
}

// apiFor is workspace id's app address entry, made on first use; none once
// the worker is closing.
func (s *servers) apiFor(id string) (*linkServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errLinkClosed
	}
	s.init()
	l := s.apis[id]
	if l == nil {
		l = &linkServer{}
		s.apis[id] = l
	}
	return l, nil
}

// dropApi closes workspace id's app address and forgets it.
func (s *servers) dropApi(id string) {
	s.mu.Lock()
	l := s.apis[id]
	delete(s.apis, id)
	delete(s.apiOn, id)
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// apiEnv is the environment a process of workspace id starts with when its
// op carried OpStart.api: LOOMCYCLE_API_URL, else nothing. An address that
// cannot be made leaves the process without one, never without its start;
// the address is never logged.
func (w *worker) apiEnv(ctx context.Context, id, real string, on bool) []string {
	if !on {
		return nil
	}
	u, err := w.apiURL(ctx, id, real)
	if err != nil {
		if w.log != nil {
			w.log.Warn("workspace app address unavailable for a process", "workspace_id", id, "err", err)
		}
		return nil
	}
	return []string{workspace.ApiURLEnv + "=" + u}
}

// apiURL is workspace id's app address, made on first use and again when
// what served it ended.
func (w *worker) apiURL(ctx context.Context, id, real string) (string, error) {
	l, err := w.servers.apiFor(id)
	if err != nil {
		return "", err
	}
	return l.address(ctx, func(sctx context.Context) (string, func(), <-chan struct{}, error) {
		if w.opt.Engine == workspace.EngineContainer {
			return w.relayApi(sctx, id, real)
		}
		return w.hostApi(id)
	})
}

// apiBucket bounds the calls one address carries to the core
// (workspace.ApiMaxCallsPerS): a bucket of as many, refilled per second.
type apiBucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func newApiBucket() *apiBucket {
	return &apiBucket{tokens: workspace.ApiMaxCallsPerS, last: time.Now()}
}

func (b *apiBucket) take(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(float64(workspace.ApiMaxCallsPerS), b.tokens+now.Sub(b.last).Seconds()*workspace.ApiMaxCallsPerS)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// apiOverRate refuses a call past the address's bucket.
func apiOverRate() linkReply {
	r := linkText(http.StatusTooManyRequests, "rate_limited", "too many calls on the app address")
	r.retryAfter = 1
	return r
}

// hostApi serves workspace id's app calls on a loopback port of its own.
func (w *worker) hostApi(id string) (string, func(), <-chan struct{}, error) {
	slots := make(chan struct{}, workspace.ApiMaxInFlight)
	bucket := newApiBucket()
	return hostAddress(apiAddressWait, func(rw http.ResponseWriter, r *http.Request, rest string) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeLinkReply(rw, apiBusy())
			return
		}
		var body []byte
		if r.Method == http.MethodPost {
			b, tooBig, err := readBounded(r.Body, workspace.ApiMaxRequestBytes)
			if tooBig {
				writeLinkReply(rw, linkText(http.StatusRequestEntityTooLarge, "too_large", "a call's request is at most 1 MiB"))
				return
			}
			if err != nil {
				writeLinkReply(rw, linkText(http.StatusBadRequest, "invalid", "the request could not be read"))
				return
			}
			body = b
		}
		writeLinkReply(rw, w.apiRequest(r.Context(), id, bucket, r.Method, rest, body))
	})
}

// relayApi starts the app address's relay in workspace id's container
// session: its own instance of the link's relay script, with its own secret
// and bounds.
func (w *worker) relayApi(ctx context.Context, id, real string) (string, func(), <-chan struct{}, error) {
	return w.startRelay(ctx, id, real, "app address",
		[]string{strconv.Itoa(workspace.ApiMaxRequestBytes), strconv.Itoa(workspace.ApiMaxInFlight), strconv.Itoa(maxApiRelayAnswer), "app address",
			strconv.Itoa(int(apiAddressWait / time.Second))},
		func(r io.Reader, in io.Writer) { w.serveApiRelay(id, newApiBucket(), r, in) })
}

// serveApiRelay serves an app relay's calls (serveRelay).
func (w *worker) serveApiRelay(id string, bucket *apiBucket, r io.Reader, in io.Writer) {
	serveRelay(r, in, relayBounds{frame: maxApiRelayFrame, answer: maxApiRelayAnswer, inFlight: workspace.ApiMaxInFlight,
		over: linkText(http.StatusBadGateway, "unavailable", "the runtime's answer is over the app address's bound"), busy: apiBusy()},
		func(ctx context.Context, c linkRelayCall) linkReply {
			return w.apiRequest(ctx, id, bucket, c.Method, c.Path, c.Body)
		})
}

// apiBusy refuses a call past workspace.ApiMaxInFlight.
func apiBusy() linkReply {
	r := linkText(http.StatusTooManyRequests, "rate_limited", "too many calls on the app address at once")
	r.retryAfter = 1
	return r
}

// apiRequest reads one call from a program's request (path is what follows
// the secret: v1/call or v1/self) and carries it to the core. The host
// address and a container relay both call it, so the two answer alike.
func (w *worker) apiRequest(ctx context.Context, id string, bucket *apiBucket, method, path string, body []byte) linkReply {
	var call, want string
	switch path {
	case workspace.ApiPathCall:
		call, want = workspace.ApiCallCall, http.MethodPost
	case workspace.ApiPathSelf:
		call, want = workspace.ApiCallSelf, http.MethodGet
	default:
		return linkText(http.StatusNotFound, "unknown_call", "the app address takes POST v1/call and GET v1/self")
	}
	if method != want {
		r := linkText(http.StatusMethodNotAllowed, "method_not_allowed", path+" takes "+want)
		r.allow = want
		return r
	}
	if len(body) > workspace.ApiMaxRequestBytes {
		return linkText(http.StatusRequestEntityTooLarge, "too_large", "a call's request is at most 1 MiB")
	}
	if call == workspace.ApiCallSelf {
		body = nil
	}
	// Spent only by a call that goes to the core: a malformed one is
	// answered here and costs the core nothing.
	if !bucket.take(time.Now()) {
		return apiOverRate()
	}
	return w.apiCall(ctx, id, call, body)
}

// apiCall carries one call to the core on the worker's newest connection. A
// replica that does not run the call's run answers wrong_replica with the
// one that does, and the call is sent once more on the connection to that
// replica (RFC IO Q-A); an owner the worker is not attached to, or a second
// redirect, is answered run_not_live.
func (w *worker) apiCall(ctx context.Context, id, call string, body []byte) linkReply {
	ctx, cancel := context.WithTimeout(ctx, w.apiWait())
	defer cancel()
	rep, err := w.apiRoute(ctx, id, call, body)
	// Only a call that failed reads as cancelled: an answer that came back
	// as the wait ran out is the core's, and a 504 for it would invite a
	// retried write. The deadline is read from the clock, not only from
	// ctx.Err(): the core holds its own copy of it (the grpc-timeout
	// header), which can end the stream a moment before this context's
	// timer marks it done.
	switch {
	case err == nil:
		return rep
	case apiWaitRanOut(ctx, err):
		return linkText(http.StatusGatewayTimeout, "unavailable", "the call did not finish in time and was cancelled")
	}
	return apiUnavailable(err)
}

// apiWaitRanOut reports whether a call that failed with err ran out of its
// wait: ctx's deadline has passed, by ctx.Err() or by the clock, or the
// stream was cancelled within apiDeadlineSlack of it. Any other failure just
// before the deadline is a runtime that did not answer.
func apiWaitRanOut(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return false
	}
	left := time.Until(dl)
	if c := status.Code(err); c == codes.Canceled || c == codes.DeadlineExceeded {
		left -= apiDeadlineSlack
	}
	return left <= 0
}

// apiWait is apiAnswerWait, or a test's shorter one.
func (w *worker) apiWait() time.Duration {
	if w.apiWaitForTest > 0 {
		return w.apiWaitForTest
	}
	return apiAnswerWait
}

// apiRoute carries the call, redirected once to the replica the core names.
// An error is a stream to the core that broke before it answered.
func (w *worker) apiRoute(ctx context.Context, id, call string, body []byte) (linkReply, error) {
	client, replica := w.links.pickWithReplica()
	if client == nil {
		return linkText(http.StatusServiceUnavailable, "unavailable", "the workspace worker is not attached to the runtime; try again"), nil
	}
	ans, err := w.apiOnce(ctx, client, id, call, body)
	if err != nil {
		return linkReply{}, err
	}
	if ans.wrongReplica == "" {
		return ans.reply, nil
	}
	notLive := linkText(http.StatusServiceUnavailable, "run_not_live", "the run this workspace acts as runs on a replica this worker cannot reach")
	if ans.wrongReplica == replica {
		return notLive, nil
	}
	other := w.links.onReplica(ans.wrongReplica)
	if other == nil {
		return notLive, nil
	}
	ans, err = w.apiOnce(ctx, other, id, call, body)
	switch {
	case err != nil:
		return linkReply{}, err
	case ans.wrongReplica != "":
		return notLive, nil
	}
	return ans.reply, nil
}

// apiOnceAnswer is one stream's answer: the reply, or the replica it names.
type apiOnceAnswer struct {
	reply        linkReply
	wrongReplica string
}

// apiOnce carries one call on one Api stream of client.
func (w *worker) apiOnce(ctx context.Context, client workspacepb.WorkspaceServiceClient, id, call string, body []byte) (apiOnceAnswer, error) {
	ctx, cancel := context.WithCancel(w.outgoing(ctx))
	defer cancel()
	s, err := client.Api(ctx)
	if err != nil {
		return apiOnceAnswer{}, err
	}
	send := func(m *workspacepb.ApiFromWorker) error {
		if err := s.Send(m); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return nil
	}
	// io.EOF from a Send is the core having ended the stream (an answer
	// sent before the body was read); the Recv below reads it.
	if err := send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_Start{Start: &workspacepb.ApiStart{
		WorkerId: w.opt.ID, WorkspaceId: id, Call: call, HasBody: body != nil,
	}}}); err != nil {
		return apiOnceAnswer{}, err
	}
	if body != nil {
		for off := 0; off < len(body); off += workspace.ChunkSize {
			// A buffer of its own for every chunk (RFC GW §8, spike B).
			chunk := append([]byte(nil), body[off:min(off+workspace.ChunkSize, len(body))]...)
			if err := send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_Body{Body: &workspacepb.Chunk{Data: chunk}}}); err != nil {
				return apiOnceAnswer{}, err
			}
		}
		if err := send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_BodyEnd{BodyEnd: &workspacepb.InputEnd{}}}); err != nil {
			return apiOnceAnswer{}, err
		}
	}
	_ = s.CloseSend()
	m, err := s.Recv()
	if err != nil {
		return apiOnceAnswer{}, err
	}
	head := m.GetHead()
	if head == nil {
		return apiOnceAnswer{}, errors.New("the runtime's answer did not start with its head")
	}
	if r := head.GetWrongReplica(); r != "" {
		return apiOnceAnswer{wrongReplica: r}, nil
	}
	code := int(head.GetStatus())
	if code < 100 || code > 599 {
		code = http.StatusBadGateway
	}
	// Past the head the core has run the call: a stream that breaks now is
	// an answer cut short, never a call that did not finish in time. A 504
	// for it would invite the program to retry a write that already ran.
	cut := apiOnceAnswer{reply: linkText(http.StatusBadGateway, "unavailable", "the runtime's answer was cut")}
	var out []byte
	for {
		m, err := s.Recv()
		if err != nil {
			return cut, nil
		}
		switch {
		case m.GetBody() != nil:
			data := m.GetBody().GetData()
			// The core bounds an answer; one over it is not passed on.
			if len(out)+len(data) > workspace.ApiMaxAnswerBytes {
				return apiOnceAnswer{reply: linkText(http.StatusBadGateway, "unavailable", "the runtime's answer is over the app address's bound")}, nil
			}
			out = append(out, data...)
		case m.GetDone() != nil:
			if m.GetDone().GetError() != "" {
				return cut, nil
			}
			return apiOnceAnswer{reply: linkReply{code: code, retryAfter: head.GetRetryAfterS(), body: out}}, nil
		default:
			return cut, nil
		}
	}
}

// apiUnavailable is a call the runtime did not answer.
func apiUnavailable(err error) linkReply {
	reason := "the runtime cannot be reached"
	if st, ok := status.FromError(err); ok && st.Message() != "" {
		reason = "the runtime refused the call: " + st.Message()
	}
	return linkText(http.StatusBadGateway, "unavailable", reason)
}
