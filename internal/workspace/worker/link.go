package worker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/link"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A linked workspace's link (RFC HL §3, plan B8, B11): the address its
// application publishes, reads and acks its declared channels at. The worker
// keeps no queue: each call goes to the core as one Link stream over the
// worker's own connection, and the core decides it from the workspace's row.
//
// The worker learns that a workspace is linked from the ops that start a
// process (OpStart.link, set by the core from the row), and only such a
// process is given the address, in LOOMCYCLE_LINK_URL.
//
// On the host engine the address is a loopback port of the worker with a
// secret path of 256 random bits and a Host check, as the update address
// and the host egress port are. It is a check, not isolation: a process of
// the worker's user that can read a linked process's environment can read
// the secret. In a container session the address is a relay in the
// session's own network namespace (link_relay.go), which nothing outside
// the session reaches; it too has a secret path and a Host check, against a
// page a browser in the session renders.

// linkSecretBytes is the secret path's length: 256 bits.
const linkSecretBytes = 32

// maxLinkInFlight bounds the calls one workspace's address carries at once:
// each holds a stream to the core, a read up to a minute (plan §6).
const maxLinkInFlight = 16

// maxAckBody bounds an ack's body: {"cursor": "<cursor>"}.
const maxAckBody = 4 << 10

// linkServer is one workspace's link address and what serves it: a host
// listener or a container session's relay.
type linkServer struct {
	// mu serialises making and closing the address: a relay takes up to
	// relayReady to start, and the servers' own lock is not held for it.
	mu  sync.Mutex
	url string
	// stop ends what serves the address; done is closed once it has ended
	// (a relay that exited on its own included), so the next linked
	// process makes another.
	stop func()
	done <-chan struct{}
	gone bool
	// startMu guards closing and cancelStart: close cancels a start in
	// progress, so it never waits out relayReady behind mu.
	startMu     sync.Mutex
	closing     bool
	cancelStart context.CancelFunc
}

// close ends the address for good: its workspace is gone or the worker is
// closing.
func (l *linkServer) close() {
	l.startMu.Lock()
	l.closing = true
	if l.cancelStart != nil {
		l.cancelStart()
	}
	l.startMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gone = true
	if l.stop != nil {
		l.stop()
		l.stop = nil
	}
}

// setLinked records whether workspace id is linked, as its latest cell said:
// a kernel outlives the cell that started it, and EnvFor (kernelLinkEnv)
// reads this when the kernel starts. A command and a server go by their own
// op's flag instead. Nothing is recorded once the worker is closing.
func (s *servers) setLinked(id string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.init()
	if on {
		s.linked[id] = true
	} else {
		delete(s.linked, id)
	}
}

func (s *servers) isLinked(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linked[id]
}

// dropLink closes workspace id's address and forgets that it is linked.
func (s *servers) dropLink(id string) {
	s.mu.Lock()
	l := s.links[id]
	delete(s.links, id)
	delete(s.linked, id)
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// linkEnv is the environment a process of workspace id started by an op
// whose OpStart.link is linked starts with: LOOMCYCLE_LINK_URL when linked
// and the engine gives it an address, else nothing. The op's own flag, not
// the workspace's latest: two ops built on either side of a declaration
// change each get what their own row said. An address that cannot be made
// leaves the process without one, never without its start; the address is
// never logged.
func (w *worker) linkEnv(ctx context.Context, id, real string, linked bool) []string {
	if !linked {
		return nil
	}
	u, err := w.linkURL(ctx, id, real)
	if err != nil {
		if w.log != nil {
			w.log.Warn("workspace link unavailable for a process", "workspace_id", id, "err", err)
		}
		return nil
	}
	return []string{workspace.LinkURLEnv + "=" + u}
}

// kernelLinkEnv is kernel.Options.EnvFor: a kernel starts within the cell
// that set the workspace's flag (setLinked), so the flag is that cell's.
func (w *worker) kernelLinkEnv(ctx context.Context, id, dir string) []string {
	return append(w.linkEnv(ctx, id, dir, w.servers.isLinked(id)), w.apiEnv(ctx, id, dir, w.servers.isAPI(id))...)
}

// kernelLinkPath is kernel.Options.PathFor, read as kernelLinkEnv is.
func (w *worker) kernelLinkPath(id string) string {
	return w.linkPath(w.servers.isLinked(id))
}

// linkPath is the folder a linked process gets first on its PATH: on the
// host engine, loomlink's, written into the worker's root on first use
// (plan B13). A container session's image carries loomlink on its own
// PATH. A copy that cannot be written leaves the process without the
// command, never without its start.
func (w *worker) linkPath(linked bool) string {
	if !linked || w.opt.Engine != workspace.EngineHost {
		return ""
	}
	w.loomlinkMu.Lock()
	defer w.loomlinkMu.Unlock()
	if w.loomlinkBin == "" {
		bin, err := link.Write(filepath.Join(w.opt.Root, driversDir))
		if err != nil {
			if w.log != nil {
				w.log.Warn("loomlink unavailable for a linked process", "err", err)
			}
			return ""
		}
		w.loomlinkBin = bin
	}
	return w.loomlinkBin
}

// errLinkClosed refuses an address once the worker is closing.
var errLinkClosed = errors.New("the worker is closing")

// linkFor is workspace id's address entry, made on first use. None is made
// once the worker is closing: Close already closed every address, and one
// made after it would serve until the process exits.
func (s *servers) linkFor(id string) (*linkServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errLinkClosed
	}
	s.init()
	l := s.links[id]
	if l == nil {
		l = &linkServer{}
		s.links[id] = l
	}
	return l, nil
}

// linkURL is workspace id's address, made on first use, and again when what
// served it ended (a container relay that exited, a session a restore
// ended). real is the workspace's directory, where a relay starts.
func (w *worker) linkURL(ctx context.Context, id, real string) (string, error) {
	l, err := w.servers.linkFor(id)
	if err != nil {
		return "", err
	}
	return l.address(ctx, func(sctx context.Context) (string, func(), <-chan struct{}, error) {
		if w.opt.Engine == workspace.EngineContainer {
			return w.relayLink(sctx, id, real)
		}
		return w.hostLink(id)
	})
}

// addressStart makes what serves an address: its URL, what stops it and a
// channel closed once it has ended.
type addressStart func(ctx context.Context) (string, func(), <-chan struct{}, error)

// address is l's URL, made by start on first use and again when what served
// it ended.
func (l *linkServer) address(ctx context.Context, start addressStart) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone {
		return "", errLinkClosed
	}
	if l.stop != nil {
		select {
		case <-l.done:
			l.stop()
			l.stop = nil
		default:
			return l.url, nil
		}
	}
	// The start waits for the caller's ctx and for close, which cancels it.
	// What it starts outlives both: the engines do not bind a started
	// program to the ctx.
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l.startMu.Lock()
	if l.closing {
		l.startMu.Unlock()
		return "", errLinkClosed
	}
	l.cancelStart = cancel
	l.startMu.Unlock()
	defer func() {
		l.startMu.Lock()
		l.cancelStart = nil
		l.startMu.Unlock()
	}()
	u, stop, done, err := start(sctx)
	if err != nil {
		return "", err
	}
	l.url, l.stop, l.done = u, stop, done
	return u, nil
}

// hostLink serves workspace id's calls on a loopback port of its own.
func (w *worker) hostLink(id string) (string, func(), <-chan struct{}, error) {
	slots := make(chan struct{}, maxLinkInFlight)
	// Above the longest read's wait, so a long poll is answered.
	return hostAddress(wsspec.MaxLinkWaitMS*time.Millisecond+30*time.Second, func(rw http.ResponseWriter, r *http.Request, rest string) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeLinkReply(rw, linkBusy())
			return
		}
		writeLinkReply(rw, w.linkRequest(r.Context(), id, r.Method, rest, r.URL.RawQuery, r.Body))
	})
}

// hostAddress serves an address on a loopback port of its own, with a secret
// path of linkSecretBytes random bytes: serve is handed each request whose
// Host and secret match, with what follows the secret; any other is a bare
// 404. writeTimeout bounds an answer.
func hostAddress(writeTimeout time.Duration, serve func(rw http.ResponseWriter, r *http.Request, rest string)) (string, func(), <-chan struct{}, error) {
	var raw [linkSecretBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, nil, err
	}
	secret := hex.EncodeToString(raw[:])
	// 127.0.0.1, never a wildcard: the address is for this host's
	// processes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, err
	}
	host := ln.Addr().String()
	want := []byte(secret)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			// The Host and the secret first, before anything else about the
			// request is looked at, so no answer tells one wrong part from
			// another; a page a rebound DNS name pointed here names another
			// host.
			first, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
			if r.Host != host || subtle.ConstantTimeCompare([]byte(first), want) != 1 {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			serve(rw, r, rest)
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		// The server's own error lines could carry a request's path.
		ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError),
	}
	done := make(chan struct{})
	safego.Go(context.Background(), "workspace.worker.link", func() {
		defer close(done)
		_ = srv.Serve(ln)
	})
	return "http://" + host + "/" + secret, func() { _ = srv.Close() }, done, nil
}

// linkReply is the answer to one call on the link, as the application's
// HTTP answer: a status, the core's JSON (or the worker's own refusal), with
// 429 the seconds to wait and with 405 the method the call takes.
type linkReply struct {
	code       int
	retryAfter uint32
	allow      string
	body       []byte
}

// linkBusy refuses a call past maxLinkInFlight.
func linkBusy() linkReply {
	r := linkText(http.StatusTooManyRequests, "rate_limited", "too many calls on the link at once")
	r.retryAfter = 1
	return r
}

// writeLinkReply answers the host address's request with rep.
func writeLinkReply(rw http.ResponseWriter, rep linkReply) {
	rw.Header().Set("Content-Type", "application/json")
	if rep.retryAfter > 0 {
		rw.Header().Set("Retry-After", strconv.FormatUint(uint64(rep.retryAfter), 10))
	}
	if rep.allow != "" {
		rw.Header().Set("Allow", rep.allow)
	}
	rw.WriteHeader(rep.code)
	_, _ = rw.Write(rep.body)
}

// readBounded reads body up to most bytes; tooBig reports one past them.
func readBounded(body io.Reader, most int64) (b []byte, tooBig bool, err error) {
	b, err = io.ReadAll(io.LimitReader(body, most+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > most {
		return nil, true, nil
	}
	return b, false, nil
}

// linkRequest reads one call from an application's request (path is what
// follows the secret: publish/<channel>, read/<channel>, ack/<channel> or
// channels; query its raw query) and carries it to the core. The host
// address and a container relay both call it, so the two answer alike.
func (w *worker) linkRequest(ctx context.Context, id, method, path, rawQuery string, body io.Reader) linkReply {
	call, channel, _ := strings.Cut(path, "/")
	start := &workspacepb.LinkStart{WorkerId: w.opt.ID, WorkspaceId: id, Call: call, Channel: channel}
	want := http.MethodPost
	switch call {
	case wsspec.LinkCallChannels:
		want = http.MethodGet
		if channel != "" {
			return linkText(http.StatusNotFound, "unknown_call", "channels takes no channel")
		}
	case wsspec.LinkCallRead:
		want = http.MethodGet
	case wsspec.LinkCallPublish, wsspec.LinkCallAck:
	default:
		return linkText(http.StatusNotFound, "unknown_call", "the link takes publish/<channel>, read/<channel>, ack/<channel> and channels")
	}
	if method != want {
		r := linkText(http.StatusMethodNotAllowed, "method_not_allowed", call+" takes "+want)
		r.allow = want
		return r
	}
	if call != wsspec.LinkCallChannels && channel != wsspec.RuntimeChannel && !wsspec.ValidChannelName(channel) {
		return linkText(http.StatusNotFound, "not_declared", "not a channel name")
	}
	switch call {
	case wsspec.LinkCallPublish:
		// Bounded at the largest message a channel takes: a body at the
		// bound is passed whole, one over it is refused here with 413.
		b, tooBig, err := readBounded(body, workspace.ChunkSize)
		if tooBig {
			return linkText(http.StatusRequestEntityTooLarge, "too_large", "a message is at most 64 KB")
		}
		if err != nil {
			return linkText(http.StatusBadRequest, "invalid", "the message could not be read")
		}
		start.Body = b
	case wsspec.LinkCallRead:
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			q = nil
		}
		wait, ok := queryInt(q.Get("wait_s"), wsspec.MaxLinkWaitMS/1000)
		limit, ok2 := queryInt(q.Get("limit"), wsspec.MaxLinkReadLimit)
		if err != nil || !ok || !ok2 || len(q.Get("cursor")) > wsspec.MaxLinkCursorLen {
			return linkText(http.StatusBadRequest, "invalid", "read takes wait_s from 0 to "+strconv.Itoa(wsspec.MaxLinkWaitMS/1000)+", limit from 1 to "+strconv.Itoa(wsspec.MaxLinkReadLimit)+" and a cursor a read answered")
		}
		start.WaitMs, start.Limit, start.Cursor = wait*1000, limit, q.Get("cursor")
	case wsspec.LinkCallAck:
		var in struct {
			Cursor string `json:"cursor"`
		}
		b, tooBig, err := readBounded(body, maxAckBody)
		if tooBig || err != nil || json.Unmarshal(b, &in) != nil || in.Cursor == "" || len(in.Cursor) > wsspec.MaxLinkCursorLen {
			return linkText(http.StatusBadRequest, "invalid_cursor", `ack takes {"cursor": "<the cursor a read answered>"}`)
		}
		start.Cursor = in.Cursor
	}
	ans, err := w.linkCall(ctx, start)
	if err != nil {
		var refused *linkUnavailable
		if errors.As(err, &refused) {
			return linkText(refused.code, "unavailable", refused.reason)
		}
		return linkText(http.StatusBadGateway, "unavailable", "the runtime cannot be reached")
	}
	code := int(ans.GetStatus())
	if code < 100 || code > 599 {
		code = http.StatusBadGateway
	}
	// The core bounds an answer at MaxLinkAnswerBytes as encoded, well
	// under the gRPC client's 4 MB receive default; one over it is not
	// passed on.
	if len(ans.GetBody()) > wsspec.MaxLinkAnswerBytes {
		return linkText(http.StatusBadGateway, "unavailable", "the runtime's answer is over the link's bound")
	}
	return linkReply{code: code, retryAfter: ans.GetRetryAfterS(), body: ans.GetBody()}
}

// linkUnavailable is a call the runtime did not answer: code is the status
// the application is answered, reason the detail it reads.
type linkUnavailable struct {
	code   int
	reason string
}

func (e *linkUnavailable) Error() string { return e.reason }

// linkCall carries one call to the core as one Link stream over the worker's
// newest connection and returns the core's answer. A call the core did not
// answer is a *linkUnavailable.
func (w *worker) linkCall(ctx context.Context, start *workspacepb.LinkStart) (*workspacepb.LinkAnswer, error) {
	client := w.links.pick()
	if client == nil {
		return nil, &linkUnavailable{code: http.StatusServiceUnavailable, reason: "the workspace worker is not attached to the runtime; try again"}
	}
	ctx, cancel := context.WithCancel(w.outgoing(ctx))
	defer cancel()
	s, err := client.Link(ctx)
	if err == nil {
		err = s.Send(start)
	}
	if err == nil {
		err = s.CloseSend()
	}
	var ans *workspacepb.LinkAnswer
	if err == nil {
		ans, err = s.Recv()
	}
	if err != nil {
		reason := "the runtime cannot be reached"
		if st, ok := status.FromError(err); ok && st.Message() != "" {
			reason = "the runtime refused the call: " + st.Message()
		}
		return nil, &linkUnavailable{code: http.StatusBadGateway, reason: reason}
	}
	return ans, nil
}

// queryInt reads a query value from 0 to most; empty is 0.
func queryInt(v string, most uint32) (uint32, bool) {
	if v == "" {
		return 0, true
	}
	// Parsed at 32 bits, so the value is never narrowed on the way to the
	// uint32 fields of the link start.
	n, err := strconv.ParseUint(v, 10, 32)
	return uint32(n), err == nil && n <= uint64(most)
}

// linkText is a refusal of the worker's own, in the shape the core answers
// one.
func linkText(code int, class, detail string) linkReply {
	b, _ := json.Marshal(map[string]string{"error": class, "detail": detail})
	return linkReply{code: code, body: b}
}
