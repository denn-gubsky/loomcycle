package shell

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// RFC HM Amendment 5, §A5.3: each form input draws as the browser's own
// control and sends what the core's value rule takes, from the person's
// real input (Chrome's DevTools protocol; the shell acts only on trusted
// events). It needs a Chrome or Chromium (findChrome); without one it is
// skipped.
func TestShell_FormInputsSendWhatTheCoreTakes(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, inputsTreeJS)
	ctx, c := p.ctx, p.c
	waitFor(ctx, t, c, `!!document.querySelector('[data-fl-id="when"] input')`)

	// What each control is: the browser's own, labelled.
	var drawn map[string]string
	c.evalInto(ctx, t, `(() => {
	  const q = (s) => document.querySelector(s);
	  return {
	    dropdown: q('[data-fl-id="kind"] select') ? "select" : "none",
	    multiple: String(q('[data-fl-id="tags"] select').multiple),
	    segmented: q('[data-fl-id="seg"]').dataset.display + ":" + q('[data-fl-id="seg"]').querySelectorAll('input[type="radio"]').length,
	    checkbox: q('[data-fl-id="box"] input').type + ":" + (q('[data-fl-id="box"] input').getAttribute("role") || ""),
	    switch: q('[data-fl-id="sw"] input').getAttribute("role") || "",
	    essay: q('[data-fl-id="essay"] textarea').rows + "",
	    number: q('[data-fl-id="w"] input').type + ":" + q('[data-fl-id="w"] input').step + ":" + q('[data-fl-id="w"] .fl-unit').textContent,
	    date: q('[data-fl-id="day"] input').type + ":" + q('[data-fl-id="day"] input').min,
	    datetime: q('[data-fl-id="when"] input').type,
	    label: q('[data-fl-id="kind"] label span').textContent,
	  };
	})()`, &drawn)
	want := map[string]string{
		"dropdown": "select", "multiple": "true", "segmented": "segmented:3", "checkbox": "checkbox:", "switch": "switch",
		"essay": "4", "number": "number:0.5:kg", "date": "date:2026-01-01", "datetime": "datetime-local", "label": "Kind",
	}
	if !reflect.DeepEqual(drawn, want) {
		t.Errorf("drawn = %v, want %v", drawn, want)
	}

	// A dropdown: its picker opens in the page, and a click on an option
	// picks it.
	p.click("#kind-select", `[data-fl-id="kind"] select`, 0)
	p.click("kind's option", `[data-fl-id="kind"] option[value="1"]`, 0)
	p.expect("a dropdown's pick", map[string]any{"node": "kind", "name": "kind", "value": "dog"})

	// A multiple dropdown: a click picks one, the platform's toggle key
	// (Cmd on macOS, Ctrl elsewhere) with a click adds another.
	p.click("tags' first", `[data-fl-id="tags"] option[value="0"]`, 0)
	p.expect("a list box's pick", map[string]any{"node": "tags", "name": "tags", "value": []any{"a"}})
	toggle := 2
	if runtime.GOOS == "darwin" {
		toggle = 4
	}
	p.click("tags' third", `[data-fl-id="tags"] option[value="2"]`, toggle)
	p.expect("a list box's added pick", map[string]any{"node": "tags", "name": "tags", "value": []any{"a", "c"}})

	// A segmented row and a checkbox: one click each.
	p.click("seg's m", `[data-fl-id="seg"] label:nth-of-type(2)`, 0)
	p.expect("a segment", map[string]any{"node": "seg", "name": "seg", "value": "m"})
	p.click("the checkbox", `[data-fl-id="box"] input`, 0)
	p.expect("a checkbox", map[string]any{"node": "box", "name": "box", "value": true})

	// A multi-line field takes Enter as a new line and sends on Ctrl+Enter.
	c.eval(ctx, t, `document.querySelector('[data-fl-id="essay"] textarea').focus()`)
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "one"})
	c.pressEnter(ctx, t)
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "two"})
	p.key("Enter", 13, "\r", 2)
	p.expect("Ctrl+Enter in a multi-line field", map[string]any{"node": "essay", "name": "essay", "value": "one\ntwo"})

	// A number: Enter sends it on the grid; off the grid, nothing is sent
	// or kept as the person's input, and the field says so.
	c.eval(ctx, t, `document.querySelector('[data-fl-id="w"] input').focus()`)
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "2.5"})
	c.pressEnter(ctx, t)
	p.expect("Enter in a number", map[string]any{"node": "w", "name": "w_go", "value": 2.5})
	p.waitState(t, func(local map[string]any) bool { return local["w"] == 2.5 })
	p.key("a", 65, "", 2) // the select-all command, whatever the platform's key
	c.call(ctx, t, "Input.insertText", map[string]any{"text": "2.4"})
	c.pressEnter(ctx, t)
	var invalid string
	c.evalInto(ctx, t, `document.querySelector('[data-fl-id="w"] input').getAttribute("aria-invalid")`, &invalid)
	if invalid != "true" {
		t.Errorf("an off-grid number: aria-invalid %q, want true", invalid)
	}
	p.waitState(t, func(local map[string]any) bool { _, has := local["w"]; return !has })
	p.none("an off-grid number")

	// A date: typed part by part (each part a whole date to the browser),
	// sent once, when the person leaves the field, with the page's zone.
	var zone string
	c.evalInto(ctx, t, `Intl.DateTimeFormat().resolvedOptions().timeZone`, &zone)
	c.eval(ctx, t, `document.querySelector('[data-fl-id="day"] input').focus()`)
	p.typeDate(`[data-fl-id="day"] input`, "2026-12-15")
	p.key("Tab", 9, "", 0)
	if zone == "" {
		t.Fatal("the browser gives no zone")
	}
	p.expect("a date", map[string]any{"node": "day", "name": "day", "value": "2026-12-15", "tz": zone})
	p.none("a date sent once")

	// A form holding a date sends the page's zone beside its object.
	p.click("the form's date label", `[data-fl-id="when"] > span`, 0)
	p.typeDate(`[data-fl-id="when"] input`, "2027-01-02T09:05")
	p.click("the form's button", `[data-fl-id="f"] .fl-form-submit`, 0)
	p.expect("a form with a date", map[string]any{"node": "f", "name": "send", "value": map[string]any{"when": "2027-01-02T09:05"}, "tz": zone})
}

// A list's options are drawn as pills; a dropdown's label holds its whole
// field, so it takes the field's look and no pill around it.
func TestShell_DropdownHasNoOptionPillAroundItsField(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, choicesDisplaysTreeJS)
	waitFor(p.ctx, t, p.c, `!!document.querySelector('[data-fl-id="many"] select')`)
	var got map[string]string
	p.c.evalInto(p.ctx, t, `(() => {
	  const look = (id) => {
	    const s = getComputedStyle(document.querySelector('[data-fl-id="' + id + '"] label'));
	    return [s.borderTopWidth, s.borderTopLeftRadius, s.paddingLeft, s.alignItems].join(" ");
	  };
	  return { list: look("list"), one: look("one"), many: look("many"), seg: look("seg"), text: look("wrap") };
	})()`, &got)
	want := map[string]string{
		"list": "1px 999px 12px center", "seg": "0px 0px 16px center",
		"one": got["text"], "many": got["text"], "text": "0px 0px 0px normal",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("label border, radius, padding, alignment = %v, want %v", got, want)
	}
}

// choicesDisplaysTreeJS draws a choices each way, and a text field whose
// label a dropdown's should look like.
const choicesDisplaysTreeJS = `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "list", type: "choices", label: "List", options: [{ value: "a" }, { value: "b" }] },
  { id: "seg", type: "choices", label: "Seg", display: "segmented", options: [{ value: "a" }, { value: "b" }] },
  { id: "wrap", type: "stack", children: [{ id: "text", type: "text_input", label: "Text" }] },
  { id: "one", type: "choices", label: "One", display: "dropdown", options: [{ value: "a" }, { value: "b" }] },
  { id: "many", type: "choices", label: "Many", display: "dropdown", multiple: true, options: [{ value: "a" }, { value: "b" }] } ] } });
`

// inputsTreeJS draws one of each form input.
const inputsTreeJS = `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "kind", type: "choices", label: "Kind", display: "dropdown", bind: "kind", options: [{ value: "cat", label: "Cat" }, { value: "dog", label: "Dog" }], on: { change: { event: "kind" } } },
  { id: "tags", type: "choices", label: "Tags", display: "dropdown", multiple: true, options: [{ value: "a" }, { value: "b" }, { value: "c" }], on: { change: { event: "tags" } } },
  { id: "seg", type: "choices", label: "Size", display: "segmented", options: [{ value: "s", label: "S" }, { value: "m", label: "M" }, { value: "l", label: "L" }], on: { change: { event: "seg" } } },
  { id: "box", type: "toggle", label: "Tame", display: "checkbox", on: { change: { event: "box" } } },
  { id: "sw", type: "toggle", label: "Wild" },
  { id: "essay", type: "text_input", label: "Essay", multiline: true, rows: 4, on: { submit: { event: "essay" } } },
  { id: "w", type: "number_input", label: "Weight", unit: "kg", min: 0.5, max: 10, step: 0.5, bind: "w", on: { submit: { event: "w_go" } } },
  { id: "day", type: "date_input", label: "Day", min: "2026-01-01", bind: "day", on: { change: { event: "day" } } },
  { id: "f", type: "form", submit_label: "Book", on: { submit: { event: "send" } }, children: [
    { id: "when", type: "date_input", label: "When", mode: "datetime", bind: "when" } ] } ] } });
`

// inputsPage is a shell page under its own policy, with the person's
// events and state posts recorded.
type inputsPage struct {
	t      *testing.T
	ctx    context.Context
	c      *cdp
	events chan string
	mu     sync.Mutex
	state  map[string]any
}

func openInputsPage(t *testing.T, treeJS string) *inputsPage {
	t.Helper()
	page, _, _ := Asset("/index.html")
	return openPersonsPage(t, page, treeJS)
}

// openPersonsPage is openInputsPage for the shell page index.
func openPersonsPage(t *testing.T, index []byte, treeJS string) *inputsPage {
	t.Helper()
	chrome := chromeOrSkip(t)
	p := &inputsPage{t: t, events: make(chan string, 32)}
	const base = "/v1/workspaces/exposures/xp_inputs/"
	clips := newHarnessClips()
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rest := "/" + strings.TrimPrefix(r.URL.Path, base)
		if clips.serve(w, r, rest) {
			return
		}
		var body []byte
		ct := "text/javascript; charset=utf-8"
		switch rest {
		case "/":
			body = []byte(strings.Replace(string(index), `<script src="./shell.js" defer></script>`,
				`<script src="./fake-stream.js"></script><script src="./shell.js" defer></script><script src="./tree.js" defer></script>`, 1))
			ct = "text/html; charset=utf-8"
		case "/fake-stream.js":
			body = []byte(fakeStreamJS)
		case "/tree.js":
			body = []byte(treeJS)
		case "/_fluid/event":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			p.events <- seenRevStripped(b)
			w.WriteHeader(http.StatusAccepted)
			return
		case "/_fluid/error":
			// A render error, told apart from an event (expect reads JSON;
			// none reports anything that comes).
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			p.events <- "error: " + string(b)
			w.WriteHeader(http.StatusAccepted)
			return
		case "/_fluid/state":
			var st struct {
				Local map[string]any `json:"local"`
			}
			if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&st) == nil && st.Local != nil {
				p.mu.Lock()
				p.state = st.Local
				p.mu.Unlock()
			}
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

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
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
		"--remote-debugging-port=0", "--window-size=800,1600", pageURL)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	p.ctx = ctx
	p.c = dialPage(ctx, t, profile, pageURL)
	t.Cleanup(func() { p.c.conn.Close(websocket.StatusNormalClosure, "") })
	return p
}

// click clicks the element sel matches once nothing is drawn over it,
// with the DevTools protocol's modifiers (2 is Ctrl).
func (p *inputsPage) click(what, sel string, modifiers int) {
	p.t.Helper()
	q := strconv.Quote(sel)
	// While a view transition runs its overlay takes the click, and while
	// an entrance animates the target moves under the pointer: on a slow
	// runner either swallows the click, so wait for the page to be still.
	waitFor(p.ctx, p.t, p.c, `!document.documentElement.dataset.flMotion && document.getAnimations().every(a =>
		a.playState !== "running" || a.effect.getTiming().iterations === Infinity)`)
	waitFor(p.ctx, p.t, p.c, `(() => { const e = document.querySelector(`+q+`); if (!e) return false;
		e.scrollIntoView({block: "nearest"}); const r = e.getBoundingClientRect();
		const at = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2); return !!at && (at === e || e.contains(at)); })()`)
	var at struct{ X, Y float64 }
	p.c.evalInto(p.ctx, p.t, `(() => { const r = document.querySelector(`+q+`).getBoundingClientRect(); return { X: r.x + r.width / 2, Y: r.y + r.height / 2 }; })()`, &at)
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		// No move first: in a list box, a move after a click extends the
		// pick to a range, as a drag would.
		buttons := 0
		if typ == "mousePressed" {
			buttons = 1
		}
		p.c.call(p.ctx, p.t, "Input.dispatchMouseEvent", map[string]any{"type": typ, "x": at.X, "y": at.Y, "button": "left", "buttons": buttons, "clickCount": 1, "modifiers": modifiers})
	}
	time.Sleep(150 * time.Millisecond)
}

func (p *inputsPage) key(key string, code int, text string, modifiers int) {
	p.t.Helper()
	down := map[string]any{"type": "rawKeyDown", "key": key, "windowsVirtualKeyCode": code, "modifiers": modifiers}
	if text != "" && modifiers == 0 {
		down["type"], down["text"] = "keyDown", text
	}
	if key == "a" && modifiers != 0 {
		down["commands"] = []string{"selectAll"}
	}
	p.c.call(p.ctx, p.t, "Input.dispatchKeyEvent", down)
	p.c.call(p.ctx, p.t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "windowsVirtualKeyCode": code, "modifiers": modifiers})
}

// typeDate types value into the focused date field part by part, in the
// order the browser's locale draws them, as the snapshot driver does.
func (p *inputsPage) typeDate(sel, value string) {
	p.t.Helper()
	raw := p.c.call(p.ctx, p.t, "Runtime.evaluate", map[string]any{"expression": `document.querySelector(` + strconv.Quote(sel) + `)`})
	var ev struct {
		Result struct {
			ObjectID string `json:"objectId"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil || ev.Result.ObjectID == "" {
		p.t.Fatalf("no field %s", sel)
	}
	var desc struct {
		Node map[string]any `json:"node"`
	}
	_ = json.Unmarshal(p.c.call(p.ctx, p.t, "DOM.describeNode", map[string]any{"objectId": ev.Result.ObjectID, "depth": -1, "pierce": true}), &desc)
	var parts []string
	var walkNode func(n map[string]any)
	walkNode = func(n map[string]any) {
		if attrs, ok := n["attributes"].([]any); ok {
			for i := 0; i+1 < len(attrs); i += 2 {
				if s, _ := attrs[i+1].(string); attrs[i] == "pseudo" && strings.HasPrefix(s, "-webkit-datetime-edit-") && strings.HasSuffix(s, "-field") {
					parts = append(parts, strings.TrimSuffix(strings.TrimPrefix(s, "-webkit-datetime-edit-"), "-field"))
				}
			}
		}
		for _, k := range []string{"shadowRoots", "children"} {
			kids, _ := n[k].([]any)
			for _, ch := range kids {
				if m, ok := ch.(map[string]any); ok {
					walkNode(m)
				}
			}
		}
	}
	walkNode(desc.Node)
	date, clock, _ := strings.Cut(value, "T")
	v := map[string]string{}
	if d := strings.Split(date, "-"); len(d) == 3 {
		v["year"], v["month"], v["day"] = d[0], d[1], d[2]
	}
	if hm := strings.Split(clock, ":"); len(hm) == 2 {
		h, _ := strconv.Atoi(hm[0])
		v["hour"], v["minute"], v["ampm"] = hm[0], hm[1], "A"
		if h >= 12 {
			v["ampm"] = "P"
		}
		for _, part := range parts {
			if part == "ampm" {
				v["hour"] = strconv.Itoa(100 + (h+11)%12 + 1)[1:]
			}
		}
	}
	// Each part from the first: whether a full part moves on by itself
	// depends on its bounds.
	for i, part := range parts {
		s, ok := v[part]
		if !ok {
			p.t.Fatalf("the field draws a part %q the value %q has not", part, value)
		}
		for range parts {
			p.key("ArrowLeft", 37, "", 0)
		}
		for range i {
			p.key("ArrowRight", 39, "", 0)
		}
		for _, r := range s {
			ch := string(r)
			p.c.call(p.ctx, p.t, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": ch, "text": ch})
			p.c.call(p.ctx, p.t, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": ch})
		}
	}
}

// seenRevStripped is an event the page posted without its seen_rev, which
// every event carries (RFC IH §6.7): the revision the page drew, a whole
// number. One without it reads as a body no test expects.
func seenRevStripped(b []byte) string {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return string(b)
	}
	rev, ok := m["seen_rev"].(float64)
	if !ok || rev < 0 || rev != float64(int(rev)) {
		return "no seen_rev: " + string(b)
	}
	delete(m, "seen_rev")
	out, err := json.Marshal(m)
	if err != nil {
		return string(b)
	}
	return string(out)
}

func (p *inputsPage) expect(what string, want map[string]any) {
	p.t.Helper()
	select {
	case b := <-p.events:
		var got map[string]any
		if err := json.Unmarshal([]byte(b), &got); err != nil {
			p.t.Fatalf("%s: the event is no JSON: %q", what, b)
		}
		if !reflect.DeepEqual(got, want) {
			p.t.Errorf("%s: the core got %v, want %v", what, got, want)
		}
	case <-time.After(5 * time.Second):
		// What the page shows, so a miss on a CI runner can be read.
		var page string
		p.c.evalInto(p.ctx, p.t, `(() => { const a = document.activeElement;
			return "motion=" + (document.documentElement.dataset.flMotion || "-") +
			" focus=" + (a ? a.tagName + "/" + (a.dataset.flPart || (a.closest("[data-fl-id]") || {dataset: {}}).dataset.flId || "") : "-") +
			" open-dialogs=" + [...document.querySelectorAll(".fl-dialog:not([hidden])")].map(d => d.dataset.flId).join(","); })()`, &page)
		p.t.Fatalf("%s: no event reached the core (page: %s)", what, page)
	}
}

// none waits past the date's settle time for an event that should not come.
func (p *inputsPage) none(what string) {
	p.t.Helper()
	select {
	case b := <-p.events:
		p.t.Errorf("%s: an extra event reached the core: %s", what, b)
	case <-time.After(1200 * time.Millisecond):
	}
}

func (p *inputsPage) waitState(t *testing.T, ok func(map[string]any) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		st := p.state
		p.mu.Unlock()
		if st != nil && ok(st) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t.Errorf("the person's state never reached what was expected: %v", p.state)
}
