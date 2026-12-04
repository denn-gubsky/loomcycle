package shell

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLink is the workspace's link as the shell sees it (RFC HL §3): the
// agent's commands on ui, read with a wait and acknowledged by cursor, and
// the shell's publishes on events, input and state.
type fakeLink struct {
	mu        sync.Mutex
	commands  []json.RawMessage
	acked     int
	published map[string][]json.RawMessage
	refuse    int // a status every publish answers, 0 for 202
	changed   chan struct{}
}

func newFakeLink() *fakeLink {
	return &fakeLink{published: map[string][]json.RawMessage{}, changed: make(chan struct{}, 64)}
}

func (l *fakeLink) send(cmd string) {
	l.mu.Lock()
	l.commands = append(l.commands, json.RawMessage(cmd))
	l.mu.Unlock()
	l.changed <- struct{}{}
}

func (l *fakeLink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/publish/"):
		ch := strings.TrimPrefix(r.URL.Path, "/publish/")
		body, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		refuse := l.refuse
		if refuse == 0 {
			l.published[ch] = append(l.published[ch], json.RawMessage(body))
		}
		l.mu.Unlock()
		if refuse == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "3")
		}
		if refuse != 0 {
			w.WriteHeader(refuse)
			_, _ = w.Write([]byte(`{"error":"refused"}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"m"}`))
	case r.URL.Path == "/read/ui":
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait_s"))
		deadline := time.After(time.Duration(wait) * time.Second)
		for {
			l.mu.Lock()
			from := l.acked
			msgs := l.commands[from:]
			l.mu.Unlock()
			if len(msgs) > 0 {
				out := []map[string]any{}
				for i, m := range msgs {
					out = append(out, map[string]any{"id": fmt.Sprint(from + i), "payload": m})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"messages": out, "cursor": strconv.Itoa(from + len(msgs))})
				return
			}
			select {
			case <-l.changed:
			case <-deadline:
				_, _ = w.Write([]byte(`{"messages":[],"cursor":""}`))
				return
			case <-r.Context().Done():
				return
			}
		}
	case r.URL.Path == "/ack/ui":
		var b struct {
			Cursor string `json:"cursor"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		n, _ := strconv.Atoi(b.Cursor)
		l.mu.Lock()
		l.acked = n
		l.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	default:
		http.NotFound(w, r)
	}
}

func (l *fakeLink) publishedOn(ch string) []json.RawMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]json.RawMessage(nil), l.published[ch]...)
}

func (l *fakeLink) ackedCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acked
}

// linkServer serves the fake link until the test ends. Its close is a
// cleanup registered before the shell's, so the shell is stopped first and
// its long read does not hold the close for its whole wait.
func linkServer(t *testing.T, link *fakeLink) *httptest.Server {
	t.Helper()
	ls := httptest.NewServer(link)
	t.Cleanup(ls.Close)
	return ls
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// workspace writes the shell's files into a fresh workspace root, as the
// Surface tool does.
func workspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fs, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	for p, body := range fs {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

type runningShell struct {
	base string
	cmd  *exec.Cmd
}

// start runs Command in root, as the workspace's server would be, and
// waits for it to answer.
func start(t *testing.T, root string, link *httptest.Server) *runningShell {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	port := freePort(t)
	// exec: dash (Linux's /bin/sh) does not replace itself with the last
	// command as bash does, and a killed sh would leave python running.
	cmd := exec.Command("/bin/sh", "-c", "exec "+Command(port))
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "LOOMCYCLE_LINK_URL="+link.URL)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &runningShell{base: fmt.Sprintf("http://127.0.0.1:%d", port), cmd: cmd}
	t.Cleanup(s.stop)
	for i := 0; i < 100; i++ {
		if r, err := http.Get(s.base + "/tree"); err == nil {
			_ = r.Body.Close()
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the shell never answered")
	return nil
}

func (s *runningShell) stop() {
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_, _ = s.cmd.Process.Wait()
	}
}

type snapshot struct {
	Rev    int             `json:"rev"`
	Tree   json.RawMessage `json:"tree"`
	Closed bool            `json:"closed"`
	Local  map[string]any  `json:"local"`
}

func (s *runningShell) tree(t *testing.T) snapshot {
	t.Helper()
	r, err := http.Get(s.base + "/tree")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	var snap snapshot
	if err := json.NewDecoder(r.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func (s *runningShell) waitRev(t *testing.T, rev int) snapshot {
	t.Helper()
	for i := 0; i < 100; i++ {
		if snap := s.tree(t); snap.Rev == rev {
			return snap
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the shell never reached revision %d (at %d)", rev, s.tree(t).Rev)
	return snapshot{}
}

func (s *runningShell) post(t *testing.T, path, body string) (int, string) {
	t.Helper()
	r, err := http.Post(s.base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

const render1 = `{"fluid":1,"kind":"render","rev":1,"tree":{"id":"s1","type":"screen","children":[
  {"id":"q","type":"heading","text":"Does it live in water?"},
  {"id":"yes","type":"choice","label":"Yes","value":true,"on":{"press":{"event":"choose","wake":true}}},
  {"id":"note","type":"text_input","bind":"note","on":{"change":{"event":"note"}}}
]}}`

// The shell applies the agent's commands in order, keeps the tree, and
// acknowledges each command only once it is applied.
func TestShell_AppliesTheAgentsCommandsAndAcknowledgesThem(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	root := workspace(t)
	sh := start(t, root, ls)

	link.send(render1)
	sh.waitRev(t, 1)
	link.send(`{"fluid":1,"kind":"patch","rev":2,"ops":[
	  {"op":"update","id":"q","props":{"text":"Does it have fur?"}},
	  {"op":"insert","parent":"s1","index":2,"node":{"id":"no","type":"choice","label":"No","value":false,"on":{"press":{"event":"choose","wake":true}}}},
	  {"op":"remove","id":"note"}]}`)
	snap := sh.waitRev(t, 2)
	var root2 struct {
		Children []map[string]any `json:"children"`
	}
	if err := json.Unmarshal(snap.Tree, &root2); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range root2.Children {
		ids = append(ids, c["id"].(string))
	}
	if strings.Join(ids, ",") != "q,yes,no" || root2.Children[0]["text"] != "Does it have fur?" {
		t.Fatalf("tree after the patch = %s", snap.Tree)
	}
	for i := 0; i < 50 && link.ackedCount() != 2; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if got := link.ackedCount(); got != 2 {
		t.Fatalf("acknowledged %d commands, want 2", got)
	}
	kept, err := os.ReadFile(filepath.Join(root, Dir, "tree.json"))
	if err != nil || !strings.Contains(string(kept), `"rev":2`) {
		t.Fatalf("kept tree = %s, %v", kept, err)
	}
	// The shell said it was up, before any tree.
	if ready := link.publishedOn("input"); len(ready) == 0 || !strings.Contains(string(ready[0]), `"kind":"ready"`) {
		t.Errorf("input = %s, want a ready notice first", ready)
	}

	link.send(`{"fluid":1,"kind":"close","rev":3}`)
	if snap := sh.waitRev(t, 3); !snap.Closed {
		t.Errorf("after close: %+v", snap)
	}
}

// An event goes on events when the tree marked it wake, on input when not,
// in the envelope the core checks; one the tree does not declare is not
// published at all.
func TestShell_PublishesWhatThePersonDoes(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	sh := start(t, workspace(t), ls)
	link.send(render1)
	sh.waitRev(t, 1)

	if code, body := sh.post(t, "/event", `{"node":"yes","name":"choose","value":true}`); code != http.StatusAccepted {
		t.Fatalf("a waking event: %d %s", code, body)
	}
	if code, body := sh.post(t, "/event", `{"node":"note","name":"note","value":"a cat"}`); code != http.StatusAccepted {
		t.Fatalf("a quiet event: %d %s", code, body)
	}
	if code, _ := sh.post(t, "/event", `{"node":"yes","name":"delete_all"}`); code != http.StatusBadRequest {
		t.Errorf("an undeclared event: %d, want 400", code)
	}
	if code, _ := sh.post(t, "/event", `{"node":"gone","name":"choose"}`); code != http.StatusConflict {
		t.Errorf("an event of a node the page no longer has: %d, want 409", code)
	}
	ev := link.publishedOn("events")
	if len(ev) != 1 || string(ev[0]) != `{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}` {
		t.Fatalf("events = %s", ev)
	}
	in := link.publishedOn("input")
	if len(in) != 2 || string(in[1]) != `{"fluid":1,"kind":"event","rev":1,"node":"note","name":"note","value":"a cat"}` {
		t.Fatalf("input = %s", in)
	}

	// The person's local input goes on state, at most once a second, and
	// only the keys the tree binds.
	if code, _ := sh.post(t, "/state", `{"local":{"note":"a ca","prompt":"x"}}`); code != http.StatusAccepted {
		t.Fatal("state refused")
	}
	sh.post(t, "/state", `{"local":{"note":"a cat"}}`)
	var st []json.RawMessage
	for i := 0; i < 60 && len(st) == 0; i++ {
		time.Sleep(50 * time.Millisecond)
		st = link.publishedOn("state")
	}
	if len(st) != 1 || string(st[0]) != `{"fluid":1,"rev":1,"local":{"note":"a cat"}}` {
		t.Fatalf("state = %s", st)
	}

	// A busy agent: the link's 429 reaches the page with when to retry.
	link.mu.Lock()
	link.refuse = http.StatusTooManyRequests
	link.mu.Unlock()
	if code, body := sh.post(t, "/event", `{"node":"yes","name":"choose","value":true}`); code != http.StatusTooManyRequests || !strings.Contains(body, `"retry_after":3`) {
		t.Errorf("a throttled event: %d %s", code, body)
	}
}

// A restarted shell shows the tree it kept and goes on from the next
// command, which the link holds until it is acknowledged.
func TestShell_ARestartKeepsTheTreeAndTheNextCommand(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	root := workspace(t)
	first := start(t, root, ls)
	link.send(render1)
	first.waitRev(t, 1)
	for i := 0; i < 50 && link.ackedCount() != 1; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	first.stop()

	link.send(`{"fluid":1,"kind":"patch","rev":2,"ops":[{"op":"remove","id":"note"}]}`)
	second := start(t, root, ls)
	snap := second.waitRev(t, 2)
	if strings.Contains(string(snap.Tree), `"note"`) || !strings.Contains(string(snap.Tree), `"yes"`) {
		t.Fatalf("after a restart = %s", snap.Tree)
	}
}

// The page streams the whole surface at once and on every change, so a
// frame that reconnects misses nothing.
func TestShell_StreamsTheSurfaceOnEveryChange(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	sh := start(t, workspace(t), ls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, sh.base+"/stream", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	if ct := r.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("stream content type %q", ct)
	}
	lines := bufio.NewScanner(r.Body)
	lines.Buffer(make([]byte, 1<<20), 1<<20)
	next := func() snapshot {
		for lines.Scan() {
			if d, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var s snapshot
				if err := json.Unmarshal([]byte(d), &s); err != nil {
					t.Fatal(err)
				}
				return s
			}
		}
		t.Fatalf("the stream ended: %v", lines.Err())
		return snapshot{}
	}
	if s := next(); s.Rev != 0 {
		t.Fatalf("first snapshot rev %d, want the empty surface", s.Rev)
	}
	link.send(render1)
	if s := next(); s.Rev != 1 || !strings.Contains(string(s.Tree), "Does it live in water?") {
		t.Fatalf("snapshot after render = %+v", s)
	}
}

// The page serves its own files with a policy that runs no script but its
// own, and a picture of the workspace, never anything else in it.
func TestShell_ServesThePageAndOnlyPictures(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	root := workspace(t)
	for name, body := range map[string]string{"cat.png": "\x89PNG", "notes.txt": "secret", ".env": "KEY=x", "img/.hidden.png": "x"} {
		full := filepath.Join(root, name)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sh := start(t, root, ls)
	get := func(p string) (int, http.Header) {
		r, err := http.Get(sh.base + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode, r.Header
	}
	code, h := get("/")
	if code != 200 || !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("the page: %d, CSP %q", code, h.Get("Content-Security-Policy"))
	}
	for _, p := range []string{"/shell.js", "/shell.css", "/files/cat.png"} {
		if code, _ := get(p); code != 200 {
			t.Errorf("%s: %d", p, code)
		}
	}
	for _, p := range []string{"/files/notes.txt", "/files/.env", "/files/img/.hidden.png", "/files/../shell.go.png", "/files/.fluid/tree.json", "/files/%2e%2e/etc/passwd.png"} {
		if code, _ := get(p); code != 404 {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}
}

func TestCommand_RunsTheShellIsolatedOnThePort(t *testing.T) {
	if got := Command(8790); got != "python3 -I .fluid/shell.py --port 8790" {
		t.Fatalf("Command = %q", got)
	}
	fs, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".fluid/shell.py", ".fluid/index.html", ".fluid/shell.js", ".fluid/shell.css"} {
		if fs[p] == "" {
			t.Errorf("Files lacks %s", p)
		}
	}
}

// The page's posts are its own fetches: a form another site submits
// (text/plain, no preflight) and a length the server cannot bound are
// refused before anything is read or published.
func TestShell_RefusesPostsThePageDidNotMake(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	sh := start(t, workspace(t), ls)
	link.send(render1)
	sh.waitRev(t, 1)
	post := func(ctype, length, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, sh.base+"/event", strings.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		if length != "" {
			req.Header.Set("Content-Length", length)
			req.ContentLength = -1
			req.TransferEncoding = nil
		}
		raw, err := net.Dial("tcp", strings.TrimPrefix(sh.base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		// A server that reads an unbounded body waits for an end that
		// never comes: fail, never hang.
		_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
		hdr := "POST /event HTTP/1.1\r\nHost: x\r\nContent-Type: " + ctype + "\r\n"
		if length != "" {
			hdr += "Content-Length: " + length + "\r\n"
		}
		hdr += "Connection: close\r\n\r\n" + body
		if _, err := raw.Write([]byte(hdr)); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(raw), req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	ev := `{"node":"yes","name":"choose","value":true}`
	if code := post("text/plain", fmt.Sprint(len(ev)), ev); code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: %d, want 415", code)
	}
	if code := post("application/json", "-1", ev); code != http.StatusBadRequest {
		t.Errorf("a negative length: %d, want 400", code)
	}
	if code := post("application/json", "", ev); code != http.StatusLengthRequired {
		t.Errorf("no length: %d, want 411", code)
	}
	if n := len(link.publishedOn("events")); n != 0 {
		t.Fatalf("%d refused posts were published", n)
	}
	if code := post("application/json; charset=utf-8", fmt.Sprint(len(ev)), ev); code != http.StatusAccepted {
		t.Errorf("the page's own post: %d, want 202", code)
	}
}

// A refused post's unread body must not be read as the connection's next
// request: the shell closes the connection on a post.
func TestShell_APostNeverLeavesItsBodyOnTheConnection(t *testing.T) {
	link := newFakeLink()
	ls := linkServer(t, link)
	sh := start(t, workspace(t), ls)
	link.send(render1)
	sh.waitRev(t, 1)
	raw, err := net.Dial("tcp", strings.TrimPrefix(sh.base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	// A text/plain post whose body is itself a JSON post of an event.
	inner := `{"node":"yes","name":"choose","value":true}`
	smuggled := "POST /event HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: " + fmt.Sprint(len(inner)) + "\r\n\r\n" + inner
	outer := "POST /event HTTP/1.1\r\nHost: x\r\nContent-Type: text/plain\r\nContent-Length: " + fmt.Sprint(len(smuggled)) + "\r\n\r\n" + smuggled
	if _, err := raw.Write([]byte(outer)); err != nil {
		t.Fatal(err)
	}
	all, _ := io.ReadAll(raw)
	if n := strings.Count(string(all), "HTTP/1.1 "); n != 1 {
		t.Fatalf("%d responses on one connection, want 1:\n%s", n, all)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(link.publishedOn("events")); n != 0 {
		t.Fatalf("the smuggled event was published (%d)", n)
	}
}
