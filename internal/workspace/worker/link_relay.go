package worker

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// linkRelaySource is the relay relayLink starts in a container session,
// passed to python3 -I -c as the update relay is: nothing of it lives in
// the workspace.
//
//go:embed link_relay.py
var linkRelaySource string

// Bounds on what the relay writes, which is read as untrusted: a process of
// the session shares the relay's user.
const (
	// maxLinkRelayFrame bounds one call's frame: a 64 KiB body in base64,
	// the path and the query (the relay cuts a target at 4 KiB).
	maxLinkRelayFrame = 128 << 10
	// maxLinkRelayReady bounds the line the relay says where it listens in.
	maxLinkRelayReady = 256
	// linkRelaySecretLen is the relay's secret path: 256 bits in hex.
	linkRelaySecretLen = 64
	// maxLinkRelayAnswer bounds one answer frame the worker sends: an
	// answer's body, at most wsspec.MaxLinkAnswerBytes, in base64, and
	// room for the frame's other fields. An answer over it is replaced by
	// a 502 here; the relay drops one that is not and answers it 502.
	maxLinkRelayAnswer = wsspec.MaxLinkAnswerBytes*4/3 + 64<<10
)

// linkRelayCall is one call as the relay frames it.
type linkRelayCall struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Query  string `json:"query"`
	Body   []byte `json:"body"`
}

// linkRelayAnswer is the worker's answer to one call.
type linkRelayAnswer struct {
	Status     int    `json:"status"`
	RetryAfter uint32 `json:"retry_after,omitempty"`
	Allow      string `json:"allow,omitempty"`
	Body       []byte `json:"body"`
}

// relayLink starts the link relay in workspace id's container session and
// carries each call it frames to the core, answering by the call's id so a
// long read does not hold up a publish. What the relay writes is read as
// untrusted: a frame over the bound, or anything else out of shape, ends it,
// and the worker bounds the calls in flight itself.
func (w *worker) relayLink(ctx context.Context, id, real string) (string, func(), <-chan struct{}, error) {
	return w.startRelay(ctx, id, real, "link",
		[]string{strconv.Itoa(workspace.ChunkSize), strconv.Itoa(maxLinkInFlight), strconv.Itoa(maxLinkRelayAnswer)},
		func(r io.Reader, in io.Writer) { w.serveLinkRelay(id, r, in) })
}

// serveLinkRelay serves a link relay's calls (serveRelay).
func (w *worker) serveLinkRelay(id string, r io.Reader, in io.Writer) {
	serveRelay(r, in, relayBounds{frame: maxLinkRelayFrame, answer: maxLinkRelayAnswer, inFlight: maxLinkInFlight,
		over: linkText(http.StatusBadGateway, "unavailable", "the runtime's answer is over the link's bound"), busy: linkBusy()},
		func(ctx context.Context, c linkRelayCall) linkReply {
			return w.linkRequest(ctx, id, c.Method, c.Path, c.Query, bytes.NewReader(c.Body))
		})
}

// relayBounds are what a relay's frames are held to: the largest call frame
// it may write, the largest answer frame the worker sends (one over it is
// replaced by over), and the calls in flight (one past them is answered
// busy).
type relayBounds struct {
	frame, answer, inFlight int
	over, busy              linkReply
}

// startRelay starts the relay (link_relay.py) in workspace id's container
// session with args after its source, and serves what it frames with serve.
// what names the address in errors and logs.
func (w *worker) startRelay(ctx context.Context, id, real, what string, args []string, serve func(r io.Reader, in io.Writer)) (string, func(), <-chan struct{}, error) {
	p, err := w.engine.Start(ctx, engine.StartRequest{Workspace: id, Root: real, Dir: real,
		Argv: append([]string{"python3", "-I", "-c", linkRelaySource}, args...)})
	if err != nil {
		return "", nil, nil, fmt.Errorf("starting the %s relay: %w", what, err)
	}
	// stopping tells an end the worker asked for from one it did not: a
	// relay that ends by itself leaves every process given its address
	// with a dead one, so that is logged.
	var stopping atomic.Bool
	stop := func() {
		stopping.Store(true)
		_ = p.Kill()
	}
	r := bufio.NewReaderSize(p.Stdout(), maxLinkRelayReady)
	type ready struct {
		port   int
		secret string
		err    error
	}
	got := make(chan ready, 1)
	safego.Go(context.WithoutCancel(ctx), "workspace.worker.link-relay-ready", func() {
		line, err := r.ReadSlice('\n')
		if err != nil {
			got <- ready{err: errors.New("the relay did not say where it listens")}
			return
		}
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
		return "", nil, nil, fmt.Errorf("the %s relay: %w", what, rd.err)
	}
	safego.Go(context.Background(), "workspace.worker.link-relay", func() {
		serve(r, p.Stdin())
		if !stopping.Load() && w.log != nil {
			w.log.Warn("a workspace's relay ended by itself; its processes' address is dead until the next process given one starts it", "workspace_id", id, "relay", what)
		}
		stop()
	})
	return "http://127.0.0.1:" + strconv.Itoa(rd.port) + "/" + rd.secret, stop, p.Done(), nil
}

// parseLinkRelayReady reads "P<port> <secret>\n".
func parseLinkRelayReady(line string) (int, string, bool) {
	rest, ok := strings.CutPrefix(line, "P")
	if !ok {
		return 0, "", false
	}
	rest, ok = strings.CutSuffix(rest, "\n")
	if !ok {
		return 0, "", false
	}
	ps, secret, ok := strings.Cut(rest, " ")
	if !ok || len(secret) != linkRelaySecretLen || strings.Trim(secret, "0123456789abcdef") != "" {
		return 0, "", false
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 {
		return 0, "", false
	}
	return port, secret, true
}

// serveRelay reads the relay's calls from r until it ends or writes
// anything out of shape, hands each to handle, and writes each answer to in.
// The calls in flight end with it.
func serveRelay(r io.Reader, in io.Writer, b relayBounds, handle func(context.Context, linkRelayCall) linkReply) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, b.inFlight)
	)
	// The calls in flight are cancelled first, then waited for.
	defer wg.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answer := func(callID uint32, rep linkReply) {
		out, err := json.Marshal(linkRelayAnswer{Status: rep.code, RetryAfter: rep.retryAfter, Allow: rep.allow, Body: rep.body})
		if err != nil || len(out) > b.answer {
			out, _ = json.Marshal(linkRelayAnswer{Status: b.over.code, Body: b.over.body})
		}
		var head [9]byte
		head[0] = 'A'
		binary.BigEndian.PutUint32(head[1:5], callID)
		binary.BigEndian.PutUint32(head[5:9], uint32(len(out))) // #nosec G115 -- an answer is at most a few MB, far below 2^32
		mu.Lock()
		defer mu.Unlock()
		_, _ = in.Write(append(head[:], out...))
	}
	// The relay's cancels ("C", RFC IO PR4): a call it stopped waiting for
	// is cancelled, so it does not run on with nobody to answer.
	var (
		cmu     sync.Mutex
		cancels = map[uint32]context.CancelFunc{}
	)
	for {
		var head [9]byte
		if _, err := io.ReadFull(r, head[:]); err != nil || (head[0] != 'Q' && head[0] != 'C') {
			return
		}
		callID := binary.BigEndian.Uint32(head[1:5])
		n := binary.BigEndian.Uint32(head[5:9])
		if head[0] == 'C' {
			if n != 0 {
				return
			}
			cmu.Lock()
			if c := cancels[callID]; c != nil {
				c()
			}
			cmu.Unlock()
			continue
		}
		if int64(n) > int64(b.frame) {
			return
		}
		frame := make([]byte, n)
		if _, err := io.ReadFull(r, frame); err != nil {
			return
		}
		var c linkRelayCall
		if err := json.Unmarshal(frame, &c); err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			answer(callID, b.busy)
			continue
		}
		cctx, ccancel := context.WithCancel(ctx)
		cmu.Lock()
		cancels[callID] = ccancel
		cmu.Unlock()
		wg.Add(1)
		safego.Go(ctx, "workspace.worker.link-relay-call", func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer func() {
				cmu.Lock()
				delete(cancels, callID)
				cmu.Unlock()
				ccancel()
			}()
			answer(callID, handle(cctx, c))
		})
	}
}
