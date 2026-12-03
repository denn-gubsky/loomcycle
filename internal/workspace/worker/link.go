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
	"path/filepath"
	"strconv"
	"strings"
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
// the secret. A container session gets no address yet (its relay is RFC HL
// P2, PR 6), and a container worker does not report the link label, so no
// linked workspace is placed on one.

// linkSecretBytes is the secret path's length: 256 bits.
const linkSecretBytes = 32

// maxLinkInFlight bounds the calls one workspace's address carries at once:
// each holds a stream to the core, a read up to a minute (plan §6).
const maxLinkInFlight = 16

// maxAckBody bounds an ack's body: {"cursor": "<cursor>"}.
const maxAckBody = 4 << 10

// linkServer is one workspace's link address.
type linkServer struct {
	url   string
	srv   *http.Server
	slots chan struct{}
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
		_ = l.srv.Close()
	}
}

// linkEnv is the environment a process of workspace id started by an op
// whose OpStart.link is linked starts with: LOOMCYCLE_LINK_URL when linked
// and the engine gives it an address, else nothing. The op's own flag, not
// the workspace's latest: two ops built on either side of a declaration
// change each get what their own row said. An address that cannot be made
// leaves the process without one, never without its start; the address is
// never logged.
func (w *worker) linkEnv(id string, linked bool) []string {
	if !linked || w.opt.Engine != workspace.EngineHost {
		return nil
	}
	u, err := w.linkURL(id)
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
func (w *worker) kernelLinkEnv(id string) []string {
	return w.linkEnv(id, w.servers.isLinked(id))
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

// linkURL is workspace id's address, made on first use. None is made once
// the worker is closing: Close already closed every address, and one made
// after it would serve until the process exits.
func (w *worker) linkURL(id string) (string, error) {
	w.servers.mu.Lock()
	defer w.servers.mu.Unlock()
	if w.servers.closed {
		return "", errLinkClosed
	}
	w.servers.init()
	if l := w.servers.links[id]; l != nil {
		return l.url, nil
	}
	l, err := w.hostLink(id)
	if err != nil {
		return "", err
	}
	w.servers.links[id] = l
	return l.url, nil
}

// hostLink serves workspace id's calls on a loopback port of its own.
func (w *worker) hostLink(id string) (*linkServer, error) {
	var raw [linkSecretBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	secret := hex.EncodeToString(raw[:])
	// 127.0.0.1, never a wildcard: the address is for this host's
	// processes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	host := ln.Addr().String()
	l := &linkServer{url: "http://" + host + "/" + secret, slots: make(chan struct{}, maxLinkInFlight)}
	want := []byte(secret)
	l.srv = &http.Server{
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
			select {
			case l.slots <- struct{}{}:
				defer func() { <-l.slots }()
			default:
				rw.Header().Set("Retry-After", "1")
				linkText(rw, http.StatusTooManyRequests, "rate_limited", "too many calls on the link at once")
				return
			}
			w.serveLink(rw, r, id, rest)
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Above the longest read's wait, so a long poll is answered.
		WriteTimeout:   wsspec.MaxLinkWaitMS*time.Millisecond + 30*time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		// The server's own error lines could carry a request's path.
		ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError),
	}
	safego.Go(context.Background(), "workspace.worker.link", func() { _ = l.srv.Serve(ln) })
	return l, nil
}

// serveLink reads one call from the application's request (path is what
// follows the secret: publish/<channel>, read/<channel>, ack/<channel> or
// channels) and carries it to the core.
func (w *worker) serveLink(rw http.ResponseWriter, r *http.Request, id, path string) {
	call, channel, _ := strings.Cut(path, "/")
	start := &workspacepb.LinkStart{WorkerId: w.opt.ID, WorkspaceId: id, Call: call, Channel: channel}
	method := http.MethodPost
	switch call {
	case wsspec.LinkCallChannels:
		method = http.MethodGet
		if channel != "" {
			linkText(rw, http.StatusNotFound, "unknown_call", "channels takes no channel")
			return
		}
	case wsspec.LinkCallRead:
		method = http.MethodGet
	case wsspec.LinkCallPublish, wsspec.LinkCallAck:
	default:
		linkText(rw, http.StatusNotFound, "unknown_call", "the link takes publish/<channel>, read/<channel>, ack/<channel> and channels")
		return
	}
	if r.Method != method {
		rw.Header().Set("Allow", method)
		linkText(rw, http.StatusMethodNotAllowed, "method_not_allowed", call+" takes "+method)
		return
	}
	if call != wsspec.LinkCallChannels && channel != wsspec.RuntimeChannel && !wsspec.ValidChannelName(channel) {
		linkText(rw, http.StatusNotFound, "not_declared", "not a channel name")
		return
	}
	switch call {
	case wsspec.LinkCallPublish:
		// Bounded at the largest message a channel takes: a body at the
		// bound is passed whole, one over it is refused here with 413.
		body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, workspace.ChunkSize))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				linkText(rw, http.StatusRequestEntityTooLarge, "too_large", "a message is at most 64 KB")
				return
			}
			linkText(rw, http.StatusBadRequest, "invalid", "the message could not be read")
			return
		}
		start.Body = body
	case wsspec.LinkCallRead:
		q := r.URL.Query()
		wait, ok := queryInt(q.Get("wait_s"), wsspec.MaxLinkWaitMS/1000)
		limit, ok2 := queryInt(q.Get("limit"), wsspec.MaxLinkReadLimit)
		if !ok || !ok2 || len(q.Get("cursor")) > wsspec.MaxLinkCursorLen {
			linkText(rw, http.StatusBadRequest, "invalid", "read takes wait_s from 0 to "+strconv.Itoa(wsspec.MaxLinkWaitMS/1000)+", limit from 1 to "+strconv.Itoa(wsspec.MaxLinkReadLimit)+" and a cursor a read answered")
			return
		}
		start.WaitMs, start.Limit, start.Cursor = wait*1000, limit, q.Get("cursor")
	case wsspec.LinkCallAck:
		var in struct {
			Cursor string `json:"cursor"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, maxAckBody))
		if err != nil || json.Unmarshal(body, &in) != nil || in.Cursor == "" || len(in.Cursor) > wsspec.MaxLinkCursorLen {
			linkText(rw, http.StatusBadRequest, "invalid_cursor", `ack takes {"cursor": "<the cursor a read answered>"}`)
			return
		}
		start.Cursor = in.Cursor
	}
	ans, err := w.linkCall(r.Context(), start)
	if err != nil {
		var refused *linkUnavailable
		if errors.As(err, &refused) {
			linkText(rw, refused.code, "unavailable", refused.reason)
			return
		}
		linkText(rw, http.StatusBadGateway, "unavailable", "the runtime cannot be reached")
		return
	}
	code := int(ans.GetStatus())
	if code < 100 || code > 599 {
		code = http.StatusBadGateway
	}
	rw.Header().Set("Content-Type", "application/json")
	if n := ans.GetRetryAfterS(); n > 0 {
		rw.Header().Set("Retry-After", strconv.FormatUint(uint64(n), 10))
	}
	rw.WriteHeader(code)
	_, _ = rw.Write(ans.GetBody())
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

// linkText answers the application with a refusal of the worker's own, in
// the shape the core answers one.
func linkText(rw http.ResponseWriter, code int, class, detail string) {
	b, _ := json.Marshal(map[string]string{"error": class, "detail": detail})
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_, _ = rw.Write(b)
}
