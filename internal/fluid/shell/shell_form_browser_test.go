package shell

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A form is sent to the core under the page's own policy, sandbox
// included. The sandbox has no allow-forms, so a browser blocks a native
// submission before its submit event fires: before the fix the shell drew a
// submit button and listened for submit, and nothing ever reached the core.
// The person's gestures are real input (Chrome's DevTools protocol), since
// the shell acts only on trusted events: typing, Enter in a field, a click
// on the button, and Enter on the focused button.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.
func TestShell_FormSubmitReachesTheCoreUnderTheSandbox(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	if !strings.HasPrefix(Policy, "sandbox allow-scripts; ") {
		t.Fatalf("the page's policy no longer starts with its sandbox: %q", Policy)
	}

	events := make(chan string, 16)
	const base = "/v1/workspaces/exposures/xp_form/"
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		// The sandboxed page is an opaque origin: its posts to the core are
		// cross-origin, as on the exposure route (setFrameCORS).
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rest := "/" + strings.TrimPrefix(r.URL.Path, base)
		var body []byte
		ct := "text/javascript; charset=utf-8"
		switch rest {
		case "/":
			page, _, _ := Asset("/index.html")
			body = []byte(strings.Replace(string(page), `<script src="./shell.js" defer></script>`,
				`<script src="./fake-stream.js"></script><script src="./shell.js" defer></script><script src="./form.js" defer></script>`, 1))
			ct = "text/html; charset=utf-8"
		case "/fake-stream.js":
			body = []byte(fakeStreamJS)
		case "/form.js":
			body = []byte(formTreeJS)
		case "/_fluid/event":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			events <- seenRevStripped(b)
			w.WriteHeader(http.StatusAccepted)
			return
		case "/_fluid/state":
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			b, typ, ok := Asset(rest)
			if !ok {
				http.NotFound(w, r)
				return
			}
			body, ct = b, typ
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Security-Policy", Policy)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	profile, err := os.MkdirTemp("", "loomcycle-shell-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for i := 0; i < 50 && os.RemoveAll(profile) != nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	})
	pageURL := ts.URL + base
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run",
		"--no-default-browser-check", "--disable-extensions", "--lang=en-US", "--user-data-dir="+profile,
		"--remote-debugging-port=0", pageURL)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	c := dialPage(ctx, t, profile, pageURL)
	defer c.conn.Close(websocket.StatusNormalClosure, "")

	waitFor(ctx, t, c, `!!document.querySelector('[data-fl-id="in"] input') && !!document.querySelector('[data-fl-id="own"] input')`)

	next := func(what string) map[string]any {
		t.Helper()
		select {
		case b := <-events:
			var m map[string]any
			if err := json.Unmarshal([]byte(b), &m); err != nil {
				t.Fatalf("%s: the event is no JSON: %q", what, b)
			}
			return m
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no event reached the core", what)
		case <-ctx.Done():
			t.Fatalf("%s: %v", what, ctx.Err())
		}
		return nil
	}
	expect := func(what string, want map[string]any) {
		t.Helper()
		if got := next(what); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the core got %v, want %v", what, got, want)
		}
	}
	form := func(value map[string]any) map[string]any {
		return map[string]any{"node": "f", "name": "reveal", "value": value}
	}

	// Typing, then Enter in a field without a submit of its own: the form.
	c.eval(ctx, t, `document.querySelector('[data-fl-id="in"] input').focus()`)
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "a cat"})
	c.pressEnter(ctx, t)
	expect("Enter in the form's field", form(map[string]any{"guess": "a cat"}))

	// Enter in a field that sends its own submit sends that, not the form.
	c.eval(ctx, t, `document.querySelector('[data-fl-id="own"] input').focus()`)
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "x"})
	c.pressEnter(ctx, t)
	expect("Enter in a field with its own submit", map[string]any{"node": "own", "name": "own", "value": "x"})

	// A click on the form's button, then Enter on the focused button: the
	// submit control is a keyboard-reachable button.
	// The click lands once no view transition is drawing over the page.
	waitFor(ctx, t, c, `(() => { const b = document.querySelector('[data-fl-id="f"] .fl-form-submit');
		const r = b.getBoundingClientRect(); return document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === b; })()`)
	var at struct{ X, Y float64 }
	c.evalInto(ctx, t, `(() => { const b = document.querySelector('[data-fl-id="f"] .fl-form-submit');
		const r = b.getBoundingClientRect(); return { X: r.x + r.width / 2, Y: r.y + r.height / 2 }; })()`, &at)
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		c.call(ctx, t, "Input.dispatchMouseEvent", map[string]any{"type": typ, "x": at.X, "y": at.Y, "button": "left", "clickCount": 1})
	}
	both := form(map[string]any{"guess": "a cat", "note": "x"})
	expect("a click on the form's button", both)
	var tag string
	c.evalInto(ctx, t, `(() => { const b = document.querySelector('[data-fl-id="f"] .fl-form-submit'); b.focus();
		return document.activeElement === b ? b.tagName + ":" + b.type : "unfocusable"; })()`, &tag)
	if tag != "BUTTON:button" {
		t.Errorf("the form's submit control is %q, want a focusable BUTTON:button", tag)
	}
	c.pressEnter(ctx, t)
	expect("Enter on the focused button", both)

	select {
	case b := <-events:
		t.Errorf("an extra event reached the core: %s", b)
	case <-time.After(300 * time.Millisecond):
	}
}

// formTreeJS draws a form with a field of its own and one that sends its
// own submit.
const formTreeJS = `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "f", type: "form", submit_label: "Tell me", on: { submit: { event: "reveal" } }, children: [
    { id: "in", type: "text_input", bind: "guess" },
    { id: "own", type: "text_input", bind: "note", on: { submit: { event: "own" } } } ] } ] } });
`

// cdp is a minimal DevTools-protocol client on one page target.
type cdp struct {
	conn *websocket.Conn
	id   int
}

// dialPage finds the browser's DevTools port (DevToolsActivePort in its
// profile) and connects to the page at pageURL.
func dialPage(ctx context.Context, t *testing.T, profile, pageURL string) *cdp {
	t.Helper()
	var port string
	for port == "" {
		if f, err := os.Open(filepath.Join(profile, "DevToolsActivePort")); err == nil {
			s := bufio.NewScanner(f)
			if s.Scan() {
				port = strings.TrimSpace(s.Text())
			}
			_ = f.Close()
		}
		if port != "" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the browser never opened its DevTools port")
		case <-time.After(100 * time.Millisecond):
		}
	}
	for {
		var targets []struct {
			Type, URL            string
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if resp, err := http.Get("http://127.0.0.1:" + port + "/json/list"); err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
		}
		for _, tg := range targets {
			if tg.Type == "page" && strings.HasPrefix(tg.URL, pageURL) && tg.WebSocketDebuggerURL != "" {
				conn, _, err := websocket.Dial(ctx, tg.WebSocketDebuggerURL, nil)
				if err != nil {
					t.Fatalf("connect to the page: %v", err)
				}
				conn.SetReadLimit(1 << 24)
				return &cdp{conn: conn}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("the browser never listed the page")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *cdp) call(ctx context.Context, t *testing.T, method string, params any) json.RawMessage {
	t.Helper()
	c.id++
	msg, _ := json.Marshal(map[string]any{"id": c.id, "method": method, "params": params})
	if err := c.conn.Write(ctx, websocket.MessageText, msg); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	for {
		_, b, err := c.conn.Read(ctx)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var res struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &res) != nil || res.ID != c.id {
			continue // an event, or another call's answer
		}
		if res.Error != nil {
			t.Fatalf("%s: %s", method, res.Error.Message)
		}
		return res.Result
	}
}

func (c *cdp) evalInto(ctx context.Context, t *testing.T, expr string, into any) {
	t.Helper()
	raw := c.call(ctx, t, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("evaluate %s: %v", expr, err)
	}
	if res.ExceptionDetails != nil {
		t.Fatalf("evaluate %s: %s", expr, res.ExceptionDetails.Text)
	}
	if into != nil && len(res.Result.Value) > 0 {
		if err := json.Unmarshal(res.Result.Value, into); err != nil {
			t.Fatalf("evaluate %s: %v", expr, err)
		}
	}
}

func (c *cdp) eval(ctx context.Context, t *testing.T, expr string) { c.evalInto(ctx, t, expr, nil) }

func (c *cdp) pressEnter(ctx context.Context, t *testing.T) {
	t.Helper()
	for _, typ := range []string{"keyDown", "keyUp"} {
		p := map[string]any{"type": typ, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13}
		if typ == "keyDown" {
			p["text"] = "\r"
		}
		c.call(ctx, t, "Input.dispatchKeyEvent", p)
	}
}

// waitFor evaluates expr until it is true. An evaluation that fails (in the
// page's first moments DevTools may have no execution context yet) counts
// as not yet, so a test never fails on how early it connected.
func waitFor(ctx context.Context, t *testing.T, c *cdp, expr string) {
	t.Helper()
	for {
		if c.tryTrue(ctx, t, expr) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the page never drew: %s", expr)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// tryTrue is whether expr evaluates to true; false when it cannot be
// evaluated.
func (c *cdp) tryTrue(ctx context.Context, t *testing.T, expr string) bool {
	t.Helper()
	c.id++
	msg, _ := json.Marshal(map[string]any{"id": c.id, "method": "Runtime.evaluate", "params": map[string]any{"expression": expr, "returnByValue": true}})
	if err := c.conn.Write(ctx, websocket.MessageText, msg); err != nil {
		t.Fatalf("evaluate %s: %v", expr, err)
	}
	for {
		_, b, err := c.conn.Read(ctx)
		if err != nil {
			t.Fatalf("evaluate %s: %v", expr, err)
		}
		var res struct {
			ID     int `json:"id"`
			Result struct {
				Result struct {
					Value bool `json:"value"`
				} `json:"result"`
			} `json:"result"`
		}
		if json.Unmarshal(b, &res) != nil || res.ID != c.id {
			continue // an event, or another call's answer
		}
		return res.Result.Result.Value
	}
}
