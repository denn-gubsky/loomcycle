package worker

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A workspace's updates (RFC GW §5.3, P9 plan §3.4, owner ruling D-P9-66):
// its application posts what a person did in its page to an address the
// worker serves, and the agent's await takes them in order.
//
// The address is the workspace's alone. On the host engine it is a
// loopback port of the worker with a secret path of 256 random bits: every
// process of the host shares the loopback, so the path is what keeps one
// workspace from posting into another's queue. It is a check, not
// isolation (D-P9-9): a process of the worker's user that can read a
// server's environment can read the path. In a container session the
// address is a relay inside the session's own network namespace, which
// nothing outside the session reaches.
//
// The path is a credential: it is put in the servers' environment only,
// compared in constant time, and never logged, answered or recorded.
//
// In a linked workspace (RFC HL D9, plan B12) a post goes to the core first,
// as the Link call update: the core publishes it on the workspace's update
// channel when the workspace declares one from: app. Whenever the core does
// not take it, the post is queued here for await as before (owner ruling,
// 2026-12-03): the workspace declares no update channel, the workspace is
// parked, or the core is unreachable or fails for a moment. Only the
// channel's own refusals (413, 422, 429) reach the application. The
// container relay can only answer 202 or 429, so those reach it as 429.

// updateSecretBytes is the secret path's length: 256 bits.
const updateSecretBytes = 32

// maxAwaitMS is workspace.MaxAwaitSeconds in milliseconds.
const maxAwaitMS = workspace.MaxAwaitSeconds * 1000

// inbox is one workspace's updates and the feed that fills them.
type inbox struct {
	mu      sync.Mutex
	q       [][]byte
	dropped int
	// linked is what the latest server start said of the workspace
	// (OpStart.link): whether a post goes to the core first.
	linked bool
	// ready holds a token whenever q may be non-empty: a push leaves one,
	// an await takes it.
	ready chan struct{}

	// feedMu serialises making and closing the feed.
	feedMu sync.Mutex
	url    string
	// stop ends the feed; done is closed once it has ended (a relay that
	// exited on its own included), so the next server start makes another.
	stop func()
	done <-chan struct{}
	gone bool

	// startMu guards closing and cancelStart: close cancels a relay start
	// in progress, so it never waits out relayReady behind feedMu.
	startMu     sync.Mutex
	closing     bool
	cancelStart context.CancelFunc
}

func newInbox() *inbox { return &inbox{ready: make(chan struct{}, 1)} }

// push queues an update and reports whether it fit.
func (b *inbox) push(p []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.q) >= workspace.MaxUpdates {
		b.dropped++
		return false
	}
	b.q = append(b.q, p)
	select {
	case b.ready <- struct{}{}:
	default:
	}
	return true
}

func (b *inbox) setLinked(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.linked = on
}

func (b *inbox) isLinked() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.linked
}

// pop takes the oldest update, how many still wait, and the drops since the
// last pop that reported them.
func (b *inbox) pop() ([]byte, bool, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.q) == 0 {
		return nil, false, 0, 0
	}
	p := b.q[0]
	b.q[0] = nil
	b.q = b.q[1:]
	dropped := b.dropped
	b.dropped = 0
	if len(b.q) > 0 {
		select {
		case b.ready <- struct{}{}:
		default:
		}
	}
	return p, true, len(b.q), dropped
}

// close ends the feed; what was queued goes with the inbox.
func (b *inbox) close() {
	b.startMu.Lock()
	b.closing = true
	if b.cancelStart != nil {
		b.cancelStart()
	}
	b.startMu.Unlock()
	b.feedMu.Lock()
	defer b.feedMu.Unlock()
	b.gone = true
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
}

// inboxFor is workspace id's inbox, made on first use.
func (s *servers) inboxFor(id string) *inbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	b := s.inboxes[id]
	if b == nil {
		b = newInbox()
		s.inboxes[id] = b
	}
	return b
}

// dropInbox closes workspace id's inbox and forgets it.
func (s *servers) dropInbox(id string) {
	s.mu.Lock()
	b := s.inboxes[id]
	delete(s.inboxes, id)
	s.mu.Unlock()
	if b != nil {
		b.close()
	}
}

// updateURL is the address workspace id's servers post updates to, making
// the workspace's inbox and its feed on first use, and again when the feed
// ended (a container relay that exited, a session a restore ended).
func (w *worker) updateURL(ctx context.Context, id, real string) (string, error) {
	b := w.servers.inboxFor(id)
	b.feedMu.Lock()
	defer b.feedMu.Unlock()
	if b.gone {
		return "", errors.New("the workspace is being removed")
	}
	if b.stop != nil {
		select {
		case <-b.done:
			b.stop()
			b.stop = nil
		default:
			return b.url, nil
		}
	}
	var (
		url  string
		stop func()
		done <-chan struct{}
		err  error
	)
	// The start waits for the caller's ctx and for close, which cancels it;
	// what it starts outlives both (the engines do not bind a started
	// program to the ctx).
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.startMu.Lock()
	if b.closing {
		b.startMu.Unlock()
		return "", errors.New("the workspace is being removed")
	}
	b.cancelStart = cancel
	b.startMu.Unlock()
	defer func() {
		b.startMu.Lock()
		b.cancelStart = nil
		b.startMu.Unlock()
	}()
	deliver := func(ctx context.Context, p []byte) updateReply { return w.deliverUpdate(ctx, id, b, p) }
	if w.opt.Engine == workspace.EngineContainer {
		url, stop, done, err = w.relayUpdates(sctx, id, real, deliver)
	} else {
		url, stop, done, err = hostUpdates(deliver)
	}
	if err != nil {
		return "", err
	}
	b.url, b.stop, b.done = url, stop, done
	return url, nil
}

// updateReply is what a post to the update address is answered: a status,
// with 429 the seconds to wait, and the core's JSON when the core answered.
type updateReply struct {
	code       int
	retryAfter uint32
	body       []byte
}

// updateLinkTimeout bounds how long a linked post waits for the core: under
// the host address's 30 s write timeout, so the answer still reaches the
// application.
const updateLinkTimeout = 20 * time.Second

// deliverUpdate takes one post p to workspace id's update address: to the
// core first when the workspace is linked (plan B12), and into b for await
// when it is not, or when the core did not take the post. A post the core
// published (202) is never also queued; a post the channel refused (413,
// 422, 429) is answered with the refusal and not queued.
//
// A post whose answer is lost after the core wrote it (a stream that broke
// on the way back) is queued too, so in that rare case it is both on the
// channel and queued for await: at-least-once, as a retry by the
// application would be.
func (w *worker) deliverUpdate(ctx context.Context, id string, b *inbox, p []byte) updateReply {
	if b.isLinked() {
		lctx, cancel := context.WithTimeout(ctx, updateLinkTimeout)
		ans, err := w.linkCall(lctx, &workspacepb.LinkStart{WorkerId: w.opt.ID, WorkspaceId: id, Call: wsspec.LinkCallUpdate, Body: p})
		cancel()
		// Not reached, refused at the stream (a parked workspace: the
		// core finds no ready row), or failed in the core: the core did
		// not take the post.
		if err == nil && !queueForAwait(ans) && ans.GetStatus() < http.StatusInternalServerError {
			code := int(ans.GetStatus())
			if code < 100 {
				code = http.StatusBadGateway
			}
			return updateReply{code: code, retryAfter: ans.GetRetryAfterS(), body: ans.GetBody()}
		}
	}
	if !b.push(p) {
		return updateReply{code: http.StatusTooManyRequests}
	}
	return updateReply{code: http.StatusAccepted}
}

// queueForAwait reports whether the core's answer to an update call means
// the workspace has no update channel to publish on: the post then goes to
// await, as before the link.
func queueForAwait(ans *workspacepb.LinkAnswer) bool {
	if ans.GetStatus() != http.StatusForbidden {
		return false
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(ans.GetBody(), &e) != nil {
		return false
	}
	switch e.Error {
	case "not_declared", "not_linked", "link_off":
		return true
	}
	return false
}

// hostUpdates serves the posts deliver takes on a loopback port of its own
// with a secret path.
func hostUpdates(deliver func(context.Context, []byte) updateReply) (string, func(), <-chan struct{}, error) {
	var raw [updateSecretBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, nil, err
	}
	secret := hex.EncodeToString(raw[:])
	want := []byte("/" + secret)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, err
	}
	host := l.Addr().String()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			// The Host and the path first, before anything else about the
			// request is looked at, so no answer tells a wrong path from a
			// wrong method; a page a rebound DNS name pointed here names
			// another Host (as the link address and the container relay
			// check).
			if r.Host != host || subtle.ConstantTimeCompare([]byte(r.URL.EscapedPath()), want) != 1 || r.URL.RawQuery != "" {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method != http.MethodPost {
				rw.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			acceptUpdate(rw, r, http.MaxBytesReader(rw, r.Body, workspace.MaxUpdateBytes), deliver)
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// The server's own error lines could carry a request's path.
		ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError),
	}
	done := make(chan struct{})
	safego.Go(context.Background(), "workspace.worker.updates", func() {
		defer close(done)
		_ = srv.Serve(l)
	})
	port := l.Addr().(*net.TCPAddr).Port
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/" + secret, func() { _ = srv.Close() }, done, nil
}

// acceptUpdate reads one update's body (bounded by the caller) and delivers
// it: 202, or 413 past the size bound, or 429 when the queue is full, or
// what the core answered a linked post.
func acceptUpdate(rw http.ResponseWriter, r *http.Request, body io.Reader, deliver func(context.Context, []byte) updateReply) {
	p, err := io.ReadAll(body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			rw.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	rep := deliver(r.Context(), p)
	if rep.retryAfter > 0 {
		rw.Header().Set("Retry-After", strconv.FormatUint(uint64(rep.retryAfter), 10))
	}
	if rep.body != nil {
		rw.Header().Set("Content-Type", "application/json")
	}
	rw.WriteHeader(rep.code)
	_, _ = rw.Write(rep.body)
}

// awaitOp waits for workspace id's next update, up to the op's timeout.
func (w *worker) awaitOp(ctx context.Context, id string, raw []byte) answer {
	var in workspace.AwaitArgs
	if a := decodeArgs(raw, &in); a.class != "" {
		return a
	}
	if in.TimeoutMS < 1 || in.TimeoutMS > maxAwaitMS {
		return refuse(workspace.ClassInvalid, "timeout_ms must be from 1 to %d", maxAwaitMS)
	}
	b := w.servers.inboxFor(id)
	timer := time.NewTimer(time.Duration(in.TimeoutMS) * time.Millisecond)
	defer timer.Stop()
	timedOut := func() answer {
		out, _ := json.Marshal(workspace.AwaitAnswer{TimedOut: true})
		return answer{output: out}
	}
	for {
		if p, ok, pending, dropped := b.pop(); ok {
			ans := workspace.AwaitAnswer{Pending: pending, Dropped: dropped}
			if utf8.Valid(p) {
				s := string(p)
				ans.Update = &s
			} else {
				s := base64.StdEncoding.EncodeToString(p)
				ans.UpdateBase64 = &s
			}
			out, _ := json.Marshal(ans)
			return answer{output: out}
		}
		select {
		case <-b.ready:
		case <-timer.C:
			return timedOut()
		case <-ctx.Done():
			return timedOut()
		}
	}
}

// updateRelaySource is the relay relayUpdates starts in a session, passed
// to python3 -I -c as the tunnel's relay is: nothing of it lives in the
// workspace.
//
//go:embed update_relay.py
var updateRelaySource string

// relayReady bounds how long a relay has to say where it listens.
const relayReady = 30 * time.Second

// relayUpdates starts the update relay in workspace id's container session
// and hands deliver each post it carries. The address is the session's own
// loopback, which nothing outside the session reaches, with a secret path
// and a Host check against a page a browser in the session renders. What
// the relay writes is read as untrusted: a frame over the size bound, or
// anything else out of shape, ends it.
func (w *worker) relayUpdates(ctx context.Context, id, real string, deliver func(context.Context, []byte) updateReply) (string, func(), <-chan struct{}, error) {
	p, err := w.engine.Start(ctx, engine.StartRequest{Workspace: id, Root: real, Dir: real,
		Argv: []string{"python3", "-I", "-c", updateRelaySource, strconv.Itoa(workspace.MaxUpdateBytes)}})
	if err != nil {
		return "", nil, nil, fmt.Errorf("starting the update relay: %w", err)
	}
	stop := func() { _ = p.Kill() }
	r := bufio.NewReaderSize(p.Stdout(), maxLinkRelayReady)
	type ready struct {
		port   int
		secret string
		err    error
	}
	got := make(chan ready, 1)
	safego.Go(context.WithoutCancel(ctx), "workspace.worker.update-relay-ready", func() {
		line, err := r.ReadSlice('\n')
		if err != nil {
			got <- ready{err: errors.New("the relay did not say where it listens")}
			return
		}
		// The same "P<port> <secret>" line the link relay writes.
		port, secret, ok := parseLinkRelayReady(string(line))
		if !ok {
			got <- ready{err: errors.New("the relay did not say where it listens")}
			return
		}
		got <- ready{port: port, secret: secret}
	})
	var rd ready
	select {
	case rd = <-got:
	case <-time.After(relayReady):
		rd.err = errors.New("the relay did not start in time")
	case <-ctx.Done():
		rd.err = ctx.Err()
	}
	if rd.err != nil {
		stop()
		return "", nil, nil, fmt.Errorf("the update relay: %w", rd.err)
	}
	safego.Go(context.Background(), "workspace.worker.update-relay", func() {
		defer stop()
		var head [5]byte
		for {
			if _, err := io.ReadFull(r, head[:]); err != nil || head[0] != 'U' {
				return
			}
			n := binary.BigEndian.Uint32(head[1:])
			if n > workspace.MaxUpdateBytes {
				return
			}
			body := make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			// The relay says only 202 or 429: anything but a
			// delivered post is 429 to the application.
			ack := []byte("A")
			if deliver(context.Background(), body).code != http.StatusAccepted {
				ack = []byte("F")
			}
			if _, err := p.Stdin().Write(ack); err != nil {
				return
			}
		}
	})
	return "http://127.0.0.1:" + strconv.Itoa(rd.port) + "/" + rd.secret, stop, p.Done(), nil
}
