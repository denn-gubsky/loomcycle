package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The container engine's link relay (plan B11), run here as a host process
// on the rig: it answers each call as the host address does. The
// session-only address is the docker test's.
func relayLinkURL(t *testing.T, g *linkRig, id string) *url.URL {
	t.Helper()
	requirePython(t)
	g.w.opt.Engine = workspace.EngineContainer
	raw, err := g.w.linkURL(context.Background(), id, filepath.Join(g.w.opt.Root, id))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() != "127.0.0.1" || len(strings.Trim(u.Path, "/")) != linkRelaySecretLen {
		t.Fatalf("relay url %q: want http://127.0.0.1:<port>/<256-bit secret>", raw)
	}
	return u
}

func relayDo(t *testing.T, method, u, host string, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func TestLinkRelay_AnswersEachCallAsTheHostAddressDoes(t *testing.T) {
	g := newLinkRig(t)
	u := relayLinkURL(t, g, "ws_a")
	base := u.String()
	secret := strings.Trim(u.Path, "/")
	// The Host and the secret first: each wrong part is a bare 404.
	for name, c := range map[string]struct{ url, host string }{
		"wrong secret": {"http://" + u.Host + "/" + strings.Repeat("0", len(secret)) + "/channels", ""},
		"no secret":    {"http://" + u.Host + "/channels", ""},
		"another host": {base + "/channels", "evil.example:" + u.Port()},
	} {
		if code, _, body := relayDo(t, http.MethodGet, c.url, c.host, nil); code != http.StatusNotFound || body != "" {
			t.Errorf("%s: %d %q, want a bare 404", name, code, body)
		}
	}
	if code, _, body := relayDo(t, http.MethodGet, base+"/channels", "", nil); code != http.StatusOK || !strings.Contains(body, `"done"`) {
		t.Fatalf("channels = %d %s", code, body)
	}
	code, _, body := relayDo(t, http.MethodPost, base+"/publish/done", "", []byte(`{"ok":true}`))
	if code != http.StatusAccepted || !strings.Contains(body, `"id"`) {
		t.Fatalf("publish = %d %s", code, body)
	}
	if got := g.channelHolds(t, "ws_a", "done"); len(got) != 1 || got[0] != `{"ok":true}` {
		t.Fatalf("_ws/ws_a/done holds %q", got)
	}
	for _, c := range []struct {
		method, path string
		body         []byte
		code         int
		want         string
	}{
		{http.MethodPost, "/publish/control", []byte(`{}`), http.StatusForbidden, "wrong_direction"},
		{http.MethodGet, "/publish/done", nil, http.StatusMethodNotAllowed, "method_not_allowed"},
		{http.MethodPut, "/publish/done", []byte(`{}`), http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/publish/done", bytes.Repeat([]byte("x"), workspace.ChunkSize+1), http.StatusRequestEntityTooLarge, "too_large"},
		{http.MethodPost, "/ack/control", []byte(`nope`), http.StatusBadRequest, "invalid_cursor"},
		{http.MethodGet, "/read/control?wait_s=61", nil, http.StatusBadRequest, "invalid"},
		{http.MethodGet, "/nope", nil, http.StatusNotFound, "unknown_call"},
	} {
		code, h, body := relayDo(t, c.method, base+c.path, "", c.body)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s %s = %d %q, want %d %q", c.method, c.path, code, body, c.code, c.want)
		}
		if code == http.StatusMethodNotAllowed && h.Get("Allow") == "" {
			t.Errorf("%s %s: a 405 with no Allow", c.method, c.path)
		}
	}
}

// Calls are answered by id: a read waiting for a message does not hold up
// a publish, and the agent's message then answers the read.
func TestLinkRelay_AWaitingReadDoesNotHoldUpAPublish(t *testing.T) {
	g := newLinkRig(t)
	base := relayLinkURL(t, g, "ws_a").String()
	read := make(chan string, 1)
	go func() {
		_, _, body := relayDo(t, http.MethodGet, base+"/read/control?wait_s=20", "", nil)
		read <- body
	}()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	if code, _, body := relayDo(t, http.MethodPost, base+"/publish/done", "", []byte(`{}`)); code != http.StatusAccepted {
		t.Fatalf("publish beside a waiting read = %d %s", code, body)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the publish took %v beside a waiting read", d)
	}
	if _, err := g.pub.Write(context.Background(), channels.WriteRequest{Channel: wsspec.StoredName("ws_a", "control"), TenantID: "acme", Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"stop":true}`), PublishedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-read:
		if !strings.Contains(body, `{"stop":true}`) {
			t.Errorf("the read answered %q", body)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the agent's message did not answer the waiting read")
	}
}

// aloneRelay is the link relay run alone, its frames read by the test.
type aloneRelay struct {
	base   string
	stdin  io.Writer
	framed chan uint32 // the id of each call the relay framed
}

func startAloneRelay(t *testing.T) *aloneRelay {
	t.Helper()
	requirePython(t)
	cmd := exec.Command("python3", "-I", "-c", linkRelaySource, strconv.Itoa(workspace.ChunkSize), strconv.Itoa(maxLinkInFlight), strconv.Itoa(maxLinkRelayAnswer))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	r := bufio.NewReader(stdout)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	port, secret, ok := parseLinkRelayReady(line)
	if !ok {
		t.Fatalf("ready line %q", line)
	}
	a := &aloneRelay{base: "http://127.0.0.1:" + strconv.Itoa(port) + "/" + secret, stdin: stdin, framed: make(chan uint32, 64)}
	go func() {
		var head [9]byte
		for {
			if _, err := io.ReadFull(r, head[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(head[5:9]))); err != nil {
				return
			}
			a.framed <- binary.BigEndian.Uint32(head[1:5])
		}
	}()
	return a
}

func (a *aloneRelay) next(t *testing.T) uint32 {
	t.Helper()
	select {
	case id := <-a.framed:
		return id
	case <-time.After(20 * time.Second):
		t.Fatal("the relay framed no call")
		return 0
	}
}

func (a *aloneRelay) answer(t *testing.T, id uint32, frame []byte) {
	t.Helper()
	var head [9]byte
	head[0] = 'A'
	binary.BigEndian.PutUint32(head[1:5], id)
	binary.BigEndian.PutUint32(head[5:9], uint32(len(frame)))
	if _, err := a.stdin.Write(append(head[:], frame...)); err != nil {
		t.Fatal(err)
	}
}

// Past maxLinkInFlight calls the relay answers a call 429 with Retry-After
// itself. Nothing answers the calls it frames, so each stays in flight.
func TestLinkRelay_BoundsTheCallsInFlight(t *testing.T) {
	a := startAloneRelay(t)
	cl := &http.Client{Timeout: 60 * time.Second}
	for range maxLinkInFlight {
		go func() {
			if resp, err := cl.Get(a.base + "/read/control?wait_s=30"); err == nil {
				resp.Body.Close()
			}
		}()
	}
	for range maxLinkInFlight {
		a.next(t)
	}
	code, h, body := relayDo(t, http.MethodGet, a.base+"/channels", "", nil)
	if code != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(body, "rate_limited") {
		t.Fatalf("a call past %d in flight = %d %v %q, want 429 with Retry-After", maxLinkInFlight, code, h, body)
	}
}

// An answer frame over the relay's bound is read and dropped and its call
// answered 502; the relay goes on answering the next call.
func TestLinkRelay_AnOversizeAnswerIsRefusedNotFatal(t *testing.T) {
	a := startAloneRelay(t)
	got := make(chan int, 1)
	go func() {
		code, _, _ := relayDo(t, http.MethodGet, a.base+"/channels", "", nil)
		got <- code
	}()
	a.answer(t, a.next(t), bytes.Repeat([]byte("x"), maxLinkRelayAnswer+1))
	if code := <-got; code != http.StatusBadGateway {
		t.Fatalf("the oversize answer's call = %d, want 502", code)
	}
	go func() {
		code, _, _ := relayDo(t, http.MethodGet, a.base+"/channels", "", nil)
		got <- code
	}()
	ok, _ := json.Marshal(linkRelayAnswer{Status: http.StatusOK, Body: []byte(`{"channels":{}}`)})
	a.answer(t, a.next(t), ok)
	if code := <-got; code != http.StatusOK {
		t.Fatalf("the next call = %d, want 200: the relay did not go on", code)
	}
}

// Messages whose JSON escaping would have grown an answer past every bound
// (six bytes per <, > and &) are read through the relay, whole, and the
// relay is still there afterwards.
func TestLinkRelay_HTMLHeavyMessagesAreReadThroughTheRelay(t *testing.T) {
	g := newLinkRig(t)
	base := relayLinkURL(t, g, "ws_a").String()
	payload := `"` + strings.Repeat("<", 60_000) + `"`
	for range 6 {
		if _, err := g.pub.Write(context.Background(), channels.WriteRequest{Channel: wsspec.StoredName("ws_a", "control"), TenantID: "acme", Scope: store.MemoryScopeTenant,
			Payload: json.RawMessage(payload), PublishedBy: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	code, _, body := relayDo(t, http.MethodGet, base+"/read/control", "", nil)
	if code != http.StatusOK {
		t.Fatalf("read = %d %.200s", code, body)
	}
	var r struct {
		Messages []struct {
			Payload json.RawMessage `json:"payload"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil || len(r.Messages) != 6 || string(r.Messages[5].Payload) != payload {
		t.Fatalf("read %d messages (%v), want the 6 whole", len(r.Messages), err)
	}
	if code, _, body := relayDo(t, http.MethodGet, base+"/channels", "", nil); code != http.StatusOK {
		t.Fatalf("after the read the relay answered %d %s", code, body)
	}
}

// A relay that ended (a restore stops the session) is made again for the
// next linked process, at a new address.
func TestLinkRelay_AnEndedRelayIsMadeAgain(t *testing.T) {
	g := newLinkRig(t)
	u1 := relayLinkURL(t, g, "ws_a").String()
	l, err := g.w.servers.linkFor("ws_a")
	if err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.stop()
	done := l.done
	l.mu.Unlock()
	<-done
	u2 := relayLinkURL(t, g, "ws_a").String()
	if u2 == u1 {
		t.Fatal("the ended relay's address was answered again")
	}
	if code, _, body := relayDo(t, http.MethodGet, u2+"/channels", "", nil); code != http.StatusOK {
		t.Errorf("channels on the new relay = %d %s", code, body)
	}
}

// What the relay writes is untrusted: a frame over the bound, a frame that
// is not one, or a wrong lead byte ends the reading, and nothing past it
// is answered; a good frame is answered under its own id.
func TestLinkRelay_AFrameOutOfShapeEndsIt(t *testing.T) {
	w, _ := newTestWorker(t)
	frame := func(lead byte, id uint32, payload []byte, n uint32) []byte {
		var head [9]byte
		head[0] = lead
		binary.BigEndian.PutUint32(head[1:5], id)
		binary.BigEndian.PutUint32(head[5:9], n)
		return append(head[:], payload...)
	}
	good, _ := json.Marshal(linkRelayCall{Method: http.MethodGet, Path: "nope"})
	for name, tail := range map[string][]byte{
		"over the bound": frame('Q', 2, nil, maxLinkRelayFrame+1),
		"not JSON":       frame('Q', 2, []byte("{x"), 2),
		"wrong lead":     frame('X', 2, good, uint32(len(good))),
	} {
		in := append(frame('Q', 7, good, uint32(len(good))), tail...)
		in = append(in, frame('Q', 9, good, uint32(len(good)))...)
		var out bytes.Buffer
		w.serveLinkRelay("ws1", bytes.NewReader(in), &out)
		b := out.Bytes()
		if len(b) < 9 || b[0] != 'A' || binary.BigEndian.Uint32(b[1:5]) != 7 {
			t.Fatalf("%s: the good frame was not answered under its id: %q", name, b)
		}
		n := binary.BigEndian.Uint32(b[5:9])
		var a linkRelayAnswer
		if err := json.Unmarshal(b[9:9+n], &a); err != nil || a.Status != http.StatusNotFound || !strings.Contains(string(a.Body), "unknown_call") {
			t.Errorf("%s: answer %+v (%v)", name, a, err)
		}
		if len(b) != int(9+n) {
			t.Errorf("%s: a frame after the bad one was answered: %q", name, b[9+n:])
		}
	}
}

func TestLinkRelay_ParsesOnlyItsReadyLine(t *testing.T) {
	secret := strings.Repeat("ab", 32)
	if p, s, ok := parseLinkRelayReady("P8080 " + secret + "\n"); !ok || p != 8080 || s != secret {
		t.Fatalf("a good line = %d %q %v", p, s, ok)
	}
	for _, line := range []string{
		"P8080 " + secret, "P0 " + secret + "\n", "P70000 " + secret + "\n", "P80 " + secret[:62] + "\n",
		"P80 " + strings.Repeat("ZZ", 32) + "\n", "8080 " + secret + "\n", "P8080\n", "Px " + secret + "\n",
	} {
		if _, _, ok := parseLinkRelayReady(line); ok {
			t.Errorf("parsed %q", line)
		}
	}
}

// silentStarts is a host engine whose started programs never say where they
// listen: a relay start that waits until its deadline.
type silentStarts struct{ engine.Engine }

func (s silentStarts) Start(ctx context.Context, req engine.StartRequest) (engine.Process, error) {
	req.Argv, req.Command = []string{"sleep", "60"}, ""
	return s.Engine.Start(ctx, req)
}

// A relay start ends with the caller's ctx, and the workspace's removal
// does not wait out the start: it cancels it.
func TestLinkRelay_AStartEndsWithItsCtxAndWithRemoval(t *testing.T) {
	w, root := newTestWorker(t)
	t.Cleanup(w.servers.Close)
	w.engine = silentStarts{w.engine}
	w.opt.Engine = workspace.EngineContainer
	real := filepath.Join(root, "ws1")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := w.linkURL(ctx, "ws1", real); err == nil {
		t.Fatal("a relay that never got ready gave an address")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the start took %v past its ctx", d)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := w.linkURL(context.Background(), "ws1", real)
		errc <- err
	}()
	time.Sleep(300 * time.Millisecond) // the start is under way
	start = time.Now()
	w.servers.dropLink("ws1")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("removal waited %v for a relay start", d)
	}
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("a start cancelled by removal gave an address")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start did not end with the removal")
	}
}

// The update relay's start, like the link relay's, ends with the caller's
// ctx, and the workspace's removal cancels it rather than waiting it out.
func TestUpdateRelay_AStartEndsWithItsCtxAndWithRemoval(t *testing.T) {
	w, root := newTestWorker(t)
	t.Cleanup(w.servers.Close)
	w.engine = silentStarts{w.engine}
	w.opt.Engine = workspace.EngineContainer
	real := filepath.Join(root, "ws1")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := w.updateURL(ctx, "ws1", real); err == nil {
		t.Fatal("a relay that never got ready gave an address")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the start took %v past its ctx", d)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := w.updateURL(context.Background(), "ws1", real)
		errc <- err
	}()
	time.Sleep(300 * time.Millisecond) // the start is under way
	start = time.Now()
	w.servers.dropInbox("ws1")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("removal waited %v for a relay start", d)
	}
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("a start cancelled by removal gave an address")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start did not end with the removal")
	}
}
