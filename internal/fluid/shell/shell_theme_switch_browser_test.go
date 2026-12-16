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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RFC HM Amendment 4 P3 in a real browser, under the page's own policy and
// sandbox: the person's theme switch and the per-node design choices.
//
//   - The switch lists the themes it names that the design has (auto as
//     "Auto", the others by their labels), the selected one the theme set.
//   - A real tap draws the theme at once, keeps the focus on the option,
//     and posts {node, name: "theme", value} to the core; an untrusted
//     click posts nothing.
//   - When the core answers that it did not store the theme, the page goes
//     back to the stored design.
//   - The arrow keys move the selection.
//   - variant, size, gap, pad and a card's style draw as §A4.8 says.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.
func TestShell_ThemeSwitchAndNodeChoicesDrawAndPost(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	frames, _ := json.Marshal(map[string]json.RawMessage{
		"light": json.RawMessage(designFrame(t, fluid.DesignSelection{System: "paper", Theme: "light"}, 1)),
		"sepia": json.RawMessage(designFrame(t, fluid.DesignSelection{System: "paper", Theme: "sepia"}, 2)),
	})
	setup := strings.Replace(switchSetupJS, "__FRAMES__", string(frames), 1)

	events := make(chan string, 16)
	var answer atomic.Value
	answer.Store("applied")
	const base = "/v1/workspaces/exposures/xp_switch/"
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
		var body []byte
		ct := "text/javascript; charset=utf-8"
		switch rest {
		case "/":
			page, _, _ := Asset("/index.html")
			body = []byte(strings.Replace(string(page), `<script src="./shell.js" defer></script>`,
				`<script src="./fake-stream.js"></script><script src="./shell.js" defer></script><script src="./setup.js" defer></script>`, 1))
			ct = "text/html; charset=utf-8"
		case "/fake-stream.js":
			body = []byte(fakeStreamJS)
		case "/setup.js":
			body = []byte(setup)
		case "/_fluid/event":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			events <- seenRevStripped(b)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"m1","theme":"` + answer.Load().(string) + `"}`))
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
		"--force-prefers-reduced-motion", "--remote-debugging-port=0", pageURL)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	c := dialPage(ctx, t, profile, pageURL)
	defer c.conn.Close(websocket.StatusNormalClosure, "")

	opt := func(theme string) string {
		return `document.querySelector('[data-fl-id="look"] [data-theme="` + theme + `"]')`
	}
	waitFor(ctx, t, c, `!!`+opt("sepia")+` && document.documentElement.dataset.flDesign === "on"`)

	// What the switch lists, and which is selected.
	var drawn struct {
		Themes, Labels []string
		Checked        string
		Hidden         bool
	}
	c.evalInto(ctx, t, `(() => { const bs = [...document.querySelectorAll('[data-fl-id="look"] [data-theme]')];
		return { Themes: bs.map((b) => b.dataset.theme), Labels: bs.map((b) => b.textContent),
			Checked: (bs.find((b) => b.getAttribute("aria-checked") === "true") || {dataset: {}}).dataset.theme || "",
			Hidden: document.querySelector('[data-fl-id="look"]').hidden }; })()`, &drawn)
	if !reflect.DeepEqual(drawn.Themes, []string{"auto", "light", "dark", "sepia"}) || !reflect.DeepEqual(drawn.Labels, []string{"Auto", "Light", "Dark", "Sepia"}) ||
		drawn.Checked != "light" || drawn.Hidden {
		t.Fatalf("the switch draws %+v; want auto, light, dark, sepia (midnight is not paper's), light selected", drawn)
	}

	// The per-node choices.
	var got map[string]string
	c.evalInto(ctx, t, nodeChoicesJS, &got)
	unit := spaceUnit(t, "paper")
	for k, want := range map[string]string{
		"primaryColor": "rgb(138, 59, 18)", "primaryBg": "rgba(0, 0, 0, 0)", // paper's outline main action
		"secondaryBg": "rgb(243, 238, 228)", "secondaryColor": "rgb(34, 32, 28)",
		"ghostBg": "rgba(0, 0, 0, 0)", "ghostLine": "underline",
		"dangerBorder": "rgb(163, 38, 31)", "dangerWidth": "2px", "dangerColor": "rgb(34, 32, 28)",
		"smHeight": "32px", "smFont": "14.88px", "lgBtnHeight": "52px",
		"stackGap": "0px", "stackPad": px(3 * unit),
		"cardBorder": "rgba(0, 0, 0, 0)", "cardShadowSet": "yes", "cardBg": "rgb(243, 238, 228)",
		"textSm": "14.88px",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if got["h1Lg"] <= got["h1Plain"] {
		t.Errorf("a large heading (%s) is not larger than a plain one (%s)", got["h1Lg"], got["h1Plain"])
	}

	click := func(theme string) {
		t.Helper()
		var at struct{ X, Y float64 }
		c.evalInto(ctx, t, `(() => { const r = `+opt(theme)+`.getBoundingClientRect(); return { X: r.x + r.width / 2, Y: r.y + r.height / 2 }; })()`, &at)
		for _, typ := range []string{"mousePressed", "mouseReleased"} {
			c.call(ctx, t, "Input.dispatchMouseEvent", map[string]any{"type": typ, "x": at.X, "y": at.Y, "button": "left", "clickCount": 1})
		}
	}
	expect := func(what, theme string) {
		t.Helper()
		select {
		case b := <-events:
			var m map[string]any
			_ = json.Unmarshal([]byte(b), &m)
			if want := map[string]any{"node": "look", "name": "theme", "value": theme}; !reflect.DeepEqual(m, want) {
				t.Errorf("%s: the core got %s, want %v", what, b, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: nothing reached the core", what)
		}
	}
	bg := func() string {
		var s string
		c.evalInto(ctx, t, `getComputedStyle(document.body).backgroundColor`, &s)
		return s
	}
	checked := func() string {
		var s string
		c.evalInto(ctx, t, `(document.querySelector('[data-fl-id="look"] [aria-checked="true"]') || {dataset: {}}).dataset.theme || ""`, &s)
		return s
	}

	// A real tap: drawn at once, posted, and the focus stays on the option.
	click("sepia")
	expect("a tap on sepia", "sepia")
	waitFor(ctx, t, c, `getComputedStyle(document.body).backgroundColor === "rgb(244, 236, 216)"`)
	var focused string
	c.evalInto(ctx, t, `document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.theme || "" : ""`, &focused)
	if checked() != "sepia" || focused != "sepia" {
		t.Errorf("after the tap: checked %q, focus on %q; want sepia, sepia", checked(), focused)
	}
	// The core stored it and its stream says so.
	c.eval(ctx, t, `window.__emit("design", window.__F.sepia)`)

	// A pick the core does not store goes back to the stored theme.
	answer.Store("skipped")
	click("dark")
	expect("a tap the core skips", "dark")
	waitFor(ctx, t, c, `getComputedStyle(document.body).backgroundColor === "rgb(244, 236, 216)"`)
	if checked() != "sepia" {
		t.Errorf("after a skipped pick the switch shows %q, want the stored sepia", checked())
	}

	// The arrow keys move the selection: left from sepia is dark.
	answer.Store("applied")
	c.eval(ctx, t, opt("sepia")+`.focus()`)
	for _, typ := range []string{"keyDown", "keyUp"} {
		c.call(ctx, t, "Input.dispatchKeyEvent", map[string]any{"type": typ, "key": "ArrowLeft", "code": "ArrowLeft", "windowsVirtualKeyCode": 37, "nativeVirtualKeyCode": 37})
	}
	expect("ArrowLeft", "dark")
	waitFor(ctx, t, c, `document.documentElement.dataset.theme === "dark"`)
	if b := bg(); b != "rgb(26, 24, 21)" {
		t.Errorf("dark background = %s", b)
	}

	// An untrusted click posts nothing.
	c.eval(ctx, t, opt("light")+`.click()`)
	select {
	case b := <-events:
		t.Errorf("an untrusted click reached the core: %s", b)
	case <-time.After(400 * time.Millisecond):
	}
}

func spaceUnit(t *testing.T, system string) float64 {
	t.Helper()
	d, err := fluid.ResolveDesign(fluid.DesignSelection{System: system})
	if err != nil {
		t.Fatal(err)
	}
	u, err := strconv.ParseFloat(strings.TrimSuffix(d.Resolved.Tokens["space-unit"], "px"), 64)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func px(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "px" }

// switchSetupJS draws a tree with a theme switch and the per-node choices,
// under paper's light theme.
const switchSetupJS = `"use strict";
window.__F = __FRAMES__;
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "look", type: "theme_switch", label: "Theme", themes: ["auto", "light", "dark", "sepia", "midnight"] },
  { id: "b1", type: "button", label: "Go", variant: "primary" },
  { id: "b2", type: "button", label: "Later", tone: "primary", variant: "secondary" },
  { id: "b3", type: "button", label: "Skip", variant: "ghost" },
  { id: "b4", type: "button", label: "Delete", variant: "danger" },
  { id: "b5", type: "button", label: "Small", size: "sm" },
  { id: "b6", type: "button", label: "Large", size: "lg" },
  { id: "h1", type: "heading", level: 1, text: "Plain" },
  { id: "h2", type: "heading", level: 1, text: "Large", size: "lg" },
  { id: "tx", type: "text", text: "small", size: "sm" },
  { id: "st", type: "stack", gap: 0, pad: 3, children: [{ id: "a", type: "text", text: "a" }, { id: "b", type: "text", text: "b" }] },
  { id: "cd", type: "card", title: "Card", style: "raised", children: [{ id: "c1", type: "text", text: "in" }] } ] } });
window.__emit("data", { rev: 0, values: {} });
window.__emit("design", window.__F.light);
`

const nodeChoicesJS = `(() => {
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const cs = (id) => getComputedStyle(q(id));
  const r = (v) => String(Math.round(parseFloat(v) * 100) / 100) + "px";
  return {
    primaryColor: cs("b1").color, primaryBg: cs("b1").backgroundColor,
    secondaryBg: cs("b2").backgroundColor, secondaryColor: cs("b2").color,
    ghostBg: cs("b3").backgroundColor, ghostLine: cs("b3").textDecorationLine,
    dangerBorder: cs("b4").borderTopColor, dangerWidth: cs("b4").borderTopWidth, dangerColor: cs("b4").color,
    smHeight: cs("b5").minHeight, smFont: r(cs("b5").fontSize), lgBtnHeight: cs("b6").minHeight,
    h1Plain: String(parseFloat(cs("h1").fontSize)).padStart(8, "0"), h1Lg: String(parseFloat(cs("h2").fontSize)).padStart(8, "0"),
    textSm: r(cs("tx").fontSize),
    stackGap: cs("st").rowGap, stackPad: cs("st").paddingTop,
    cardBorder: cs("cd").borderTopColor, cardShadowSet: cs("cd").boxShadow !== "none" ? "yes" : "no", cardBg: cs("cd").backgroundColor,
  };
})()`
