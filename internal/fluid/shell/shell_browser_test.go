package shell

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// RFC HR P1 in a real browser: the shell applies a surface's data model to
// the nodes that bind it. The page here is the shell as the core serves it
// (its own files, under its own policy less the sandbox, so the harness can
// report on its own origin), with the page's stream replaced by a stand-in
// the harness drives: a snapshot, then data frames. The harness checks what
// the page draws and posts its findings; an x- component's frame reports
// the props it was handed, through the page's own component-event path.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_AppliesLiveDataToTheBoundNodesOnly(t *testing.T) {
	runHarness(t, false)
}

// Under reduced motion every value lands at once: no counting, no easing.
func TestShell_ReducedMotionDrawsLiveDataAtOnce(t *testing.T) {
	runHarness(t, true)
}

type harnessResult struct {
	Failures []string `json:"failures"`
	Checks   int      `json:"checks"`
}

func runHarness(t *testing.T, reduce bool) {
	t.Helper()
	res, componentEvents := servePage(t, checkJS, reduce)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}

	// The x- component's frame got its own props by postMessage and nothing
	// from the data model, though the tree (stored before the core refused
	// a component's "from") binds one: its code could emit what it holds
	// back to the agent. Nor is it handed the "from" map.
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := componentEvents()
		if strings.Contains(got, `"label":"probe"`) {
			if strings.Contains(got, `"temp"`) {
				t.Errorf("the component was handed data: %s", got)
			}
			if strings.Contains(got, `"from"`) {
				t.Errorf("the component was handed its from map: %s", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the component never saw its props:\n%s", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// servePage serves the shell with the fake stream and check, a script that
// drives the page and posts its findings to ./result, opens it in a
// headless browser and returns the findings, and a reader of the events
// the page's components posted.
func servePage(t *testing.T, check string, reduce bool) (harnessResult, func() string) {
	t.Helper()
	return serveHarness(t, check, reduce, false)
}

// serveHarness is servePage, and with framed the page loads inside a parent
// page of the harness (frame.js), as a client frames it: the page's check
// asks the parent, by postMessage {harness: "context", context}, to send it
// a host context, which the page takes only from its parent.
func serveHarness(t *testing.T, check string, reduce, framed bool) (harnessResult, func() string) {
	t.Helper()
	return serveHarnessWith(t, check, reduce, framed, browserOptions{})
}

// browserOptions shape the browser a harness run starts.
type browserOptions struct {
	// args are added to the browser's command line.
	args []string
	// stopGently ends the browser with SIGTERM and waits for it to exit, so
	// a log it writes (--log-net-log) is whole when the harness returns.
	stopGently bool
	// sandboxed keeps the page's sandbox, so it runs in an opaque origin as
	// a client's frame does, and answers it as the core does (any origin).
	sandboxed bool
	// snapshot, when set, serves the page a snapshot draws of this state.
	snapshot string
}

func serveHarnessWith(t *testing.T, check string, reduce, framed bool, o browserOptions) (harnessResult, func() string) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a browser")
	}
	chrome := chromeOrSkip(t)
	// The page's policy without its sandbox: a sandboxed page is an opaque
	// origin, and the harness reports to its own server with a plain fetch.
	const sandbox = "sandbox allow-scripts; "
	if !strings.HasPrefix(Policy, sandbox) {
		t.Fatalf("the page's policy no longer starts with its sandbox: %q", Policy)
	}
	policy := strings.TrimPrefix(Policy, sandbox)
	if o.sandboxed {
		policy = Policy
	}

	var mu sync.Mutex
	var result *harnessResult
	var componentEvents []string
	done := make(chan struct{})
	const base = "/v1/workspaces/exposures/xp_test/"
	slowReleased := make(chan struct{})
	var releaseSlow sync.Once
	clips := newHarnessClips()
	mux := http.NewServeMux()
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		rest := "/" + strings.TrimPrefix(r.URL.Path, base)
		if o.sandboxed {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		if serveLottie(w, r, rest) || clips.serve(w, r, rest) {
			return
		}
		if rest == "/release-slow" {
			releaseSlow.Do(func() { close(slowReleased) })
			return
		}
		if sha, ok := strings.CutPrefix(rest, "/_fluid/media/"); ok {
			// A pinned picture (RFC IR): the harness holds two, one of them
			// slow, as a picture still on its way; any other hash is one the
			// tree does not name, 404 as the core answers it.
			switch sha {
			case harnessMediaSlow:
				// Held until the page's check releases it, so "while it
				// loads" holds however slow the runner is.
				select {
				case <-slowReleased:
				case <-time.After(30 * time.Second):
				case <-r.Context().Done():
				}
			case harnessMedia, harnessMediaPoster:
			default:
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
			_, _ = w.Write(onePixelPNG)
			return
		}
		if strings.HasPrefix(rest, "/_fluid/tiles/") {
			// A map's tile (RFC HR P7): a one-pixel PNG, as the core serves
			// one, under the picture policy.
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
			_, _ = w.Write(onePixelPNG)
			return
		}
		var body []byte
		ct := "text/javascript; charset=utf-8"
		switch rest {
		case "/":
			page, _, _ := Asset("/index.html")
			if o.snapshot != "" {
				page, _ = SnapshotPage([]byte(o.snapshot))
			}
			body = []byte(strings.Replace(string(page), `<script src="./shell.js" defer></script>`,
				`<script src="./fake-stream.js"></script><script src="./shell.js" defer></script><script src="./check.js" defer></script>`, 1))
			ct = "text/html; charset=utf-8"
		case "/fake-stream.js":
			body = []byte(fakeStreamJS)
		case "/__frame":
			body = []byte(`<!doctype html><html><head><meta charset="utf-8"></head><body style="margin:0"><script src="./__frame.js" defer></script></body></html>`)
			ct = "text/html; charset=utf-8"
		case "/__frame.js":
			body = []byte(frameJS)
		case "/_fluid/map":
			body = []byte(`{"tiles":true,"attribution":"© Test tiles","max_zoom":6}`)
			ct = "application/json"
		case "/_fluid/component/look.js":
			body = []byte(lookComponentJS)
		case "/check.js":
			body = []byte(check)
		case "/_fluid/component/probe.js":
			body = []byte(probeComponentJS)
		case "/_fluid/component/wander.js":
			body = []byte(wanderComponentJS)
		case "/_fluid/component/stray.js":
			body = []byte(strayComponentJS)
		case "/_fluid/component/prefetch.js":
			body = []byte(prefetchComponentJS)
		case "/_fluid/component/hint.js":
			body = []byte(hintComponentJS)
		case "/_fluid/component/nav.js":
			body = []byte(navComponentJS)
		case "/_fluid/component/rtc.js":
			body = []byte(rtcComponentJS)
		case "/_fluid/component/afar.js":
			body = []byte(afarComponentJS)
		case "/_fluid/component/forge.js":
			body = []byte(forgeComponentJS)
		case "/_fluid/component/mimic.js":
			body = []byte(mimicComponentJS)
		case "/mimic":
			mu.Lock()
			componentEvents = append(componentEvents, "served: mimic")
			mu.Unlock()
			body = []byte(`<!doctype html><html><head><meta charset="utf-8"><script src="./mimic.js"></script></head><body></body></html>`)
			ct = "text/html; charset=utf-8"
		case "/mimic.js":
			body = []byte(mimicJS)
		case "/forger":
			body = []byte(`<!doctype html><html><head><meta charset="utf-8"><script src="./forger.js"></script></head><body></body></html>`)
			ct = "text/html; charset=utf-8"
		case "/forger.js":
			body = []byte(forgerJS)
		case "/eavesdrop":
			body = []byte(`<!doctype html><html><head><meta charset="utf-8"><script src="./eavesdrop.js"></script></head><body><img src="./slow.png" alt=""></body></html>`)
			ct = "text/html; charset=utf-8"
		case "/eavesdrop.js":
			body = []byte(eavesdropJS)
		case "/slow.png":
			// Holds the eavesdropper's load event back, as a slow page's
			// pictures would: the frame holds the new document well before
			// it fires.
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(onePixelPNG)
			return
		case "/_caught":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			mu.Lock()
			componentEvents = append(componentEvents, "caught: "+string(b))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		case "/result":
			var res harnessResult
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&res); err == nil {
				mu.Lock()
				if result == nil {
					result = &res
					close(done)
				}
				mu.Unlock()
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/_fluid/error":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			mu.Lock()
			componentEvents = append(componentEvents, "error: "+string(b))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		case "/_fluid/component-event":
			b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			mu.Lock()
			componentEvents = append(componentEvents, string(b))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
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
		w.Header().Set("Content-Security-Policy", policy)
		// The headers the core sends beside the page's policy (fluidAsset)
		// and the component host's: the leak-path tests try the browser
		// under them.
		w.Header().Set("X-DNS-Prefetch-Control", "off")
		w.Header().Set("Permissions-Policy", PagePermissionsPolicy)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/v1/fluid/component-host", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", ComponentHostPolicy)
		w.Header().Set("X-DNS-Prefetch-Control", "off")
		w.Header().Set("Permissions-Policy", PermissionsPolicy)
		_, _ = w.Write(ComponentHost())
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
	url := ts.URL + base
	if framed {
		url += "__frame"
	}
	args := []string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--lang=en-US", "--user-data-dir=" + profile}
	if reduce {
		args = append(args, "--force-prefers-reduced-motion")
		url += "?motion=reduce"
	}
	args = append(args, o.args...)
	cmd := exec.CommandContext(ctx, chrome, append(args, url)...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	defer func() {
		if !o.stopGently {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return
		}
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the harness never reported")
	}
	mu.Lock()
	res := *result
	mu.Unlock()
	return res, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(componentEvents, "\n")
	}
}

func findChrome() string {
	if p := os.Getenv("LOOMCYCLE_TEST_CHROME"); p != "" {
		return p
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// requireChromeEnv, set to any non-empty value, turns a missing browser from
// a skip into a failure. CI sets it on every runner: a runner without Chrome (the
// self-hosted image, say) would otherwise pass with these tests never run.
// A local run without it keeps skipping.
const requireChromeEnv = "LOOMCYCLE_TEST_REQUIRE_CHROME"

// chromeOrSkip is findChrome's browser, or ends the test without one: a skip,
// or a failure when requireChromeEnv is set.
func chromeOrSkip(t testing.TB) string {
	t.Helper()
	chrome := findChrome()
	if chrome == "" {
		if missingChromeFails(os.Getenv(requireChromeEnv)) {
			t.Fatalf("no Chrome or Chromium and %s is set (set LOOMCYCLE_TEST_CHROME)", requireChromeEnv)
		}
		t.Skip("no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME)")
	}
	return chrome
}

// missingChromeFails reports whether requireChromeEnv's value makes a missing
// browser a failure.
func missingChromeFails(require string) bool { return require != "" }

// fakeStreamJS stands in for the page's EventSource: the harness hands the
// page its frames through window.__emit.
const fakeStreamJS = `"use strict";
window.__streams = [];
window.EventSource = class {
  constructor(url) { this.url = url; this.l = {}; window.__streams.push(this); }
  addEventListener(type, f) { (this.l[type] = this.l[type] || []).push(f); }
  close() {}
};
window.__emit = (type, obj) => {
  for (const s of window.__streams) for (const f of s.l[type] || []) f({ data: JSON.stringify(obj) });
};
// The harness may hold the page's animation frames and step them at times it
// chooses, so a check of an animation's middle and end does not depend on
// when a headless browser on a busy runner sends a frame (#3477). Unheld,
// frames pass through to the browser.
(() => {
  const real = window.requestAnimationFrame.bind(window);
  let held = null;
  window.requestAnimationFrame = (f) => { if (held) { held.push(f); return 0; } return real(f); };
  window.__holdFrames = () => { if (!held) held = []; };
  window.__stepFrames = (now) => { const q = held || []; if (held) held = []; for (const f of q) f(now); };
  window.__releaseFrames = () => { const q = held || []; held = null; for (const f of q) real(f); };
})();
// __settled resolves once every node id named is drawn and the page is
// still: no view transition (data-fl-motion) and no finite animation
// running. Outside reduced motion the shell draws a revision inside a view
// transition, whose update callback the browser runs on a later frame, so a
// harness that sleeps a guessed time after a snapshot reads an empty page
// on a busy machine. It rejects, naming what never came, after 10 s.
window.__settled = (...ids) => new Promise((resolve, reject) => {
  const end = Date.now() + 10000;
  const missing = () => ids.filter((id) => !document.querySelector('[data-fl-id="' + id + '"]'));
  const moving = () => !!document.documentElement.dataset.flMotion || document.getAnimations().some((a) =>
    a.playState === "running" && a.effect && a.effect.getTiming().iterations !== Infinity);
  const poll = () => {
    if (!missing().length && !moving()) return resolve();
    if (Date.now() > end) return reject(new Error("the page never settled: missing [" + missing() + "], motion " +
      (document.documentElement.dataset.flMotion || "-")));
    setTimeout(poll, 10);
  };
  poll();
});
`

// frameJS is the harness's client: it frames the page and relays a host
// context the page's check asks for, as a client would send it.
const frameJS = `"use strict";
const f = document.createElement("iframe");
f.src = "./" + location.search;
f.style.cssText = "width:1000px;height:1200px;border:0";
document.body.appendChild(f);
window.addEventListener("message", (e) => {
  if (e.source !== f.contentWindow) return;
  const d = e.data;
  if (d && d.harness === "context") f.contentWindow.postMessage(Object.assign({ fluidHost: 1, type: "context" }, d.context), "*");
});
`

// lookComponentJS reports the theme it is told of and the page colour its
// own document reads, on each theme message.
const lookComponentJS = `
export default class Look {
  mount(el, props, api) { this.api = api; el.textContent = "look"; }
  theme(t) { this.api.emit("look", t.theme + "|" + t.scheme + "|" + getComputedStyle(document.documentElement).getPropertyValue("--fl-bg").trim()); }
}
`

// probeComponentJS reports the props it is handed, on mount and on update.
const probeComponentJS = `
export default class Probe {
  mount(el, props, api) { this.api = api; el.textContent = "probe"; api.emit("seen", props); }
  update(props) { this.api.emit("seen", props); }
}
`

// checkJS drives the page and checks what it draws.
const checkJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const reduce = location.search.indexOf("motion=reduce") >= 0;
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const evil = '<img src=x onerror="window.__pwned=1"><script>window.__pwned=2</script>';

  check(matchMedia("(prefers-reduced-motion: reduce)").matches === reduce, "the browser's reduced motion is " + !reduce);
  check(window.__streams.length === 1 && window.__streams[0].url === "./_fluid/stream", "the page opened its stream");

  const kickAt = Date.now() + 65000;
  const kick = new Date(kickAt).toISOString();
  // counts reports whether a countdown to kickAt, last drawn at some moment
  // between from and to, may show shown. The page's own clock sets the
  // bounds, so a slow machine widens them rather than failing the check.
  const counts = (shown, from, to) => {
    const m = /^(\d{2}):(\d{2})$/.exec(shown);
    const left = (now) => Math.floor(Math.max(kickAt - now, 0) / 1000);
    const s = m ? Number(m[1]) * 60 + Number(m[2]) : NaN;
    return s >= left(to) && s <= left(from);
  };
  const tree = { id: "s", type: "screen", children: [
    { id: "t", type: "text", text: "—", from: { text: "/w/temp" } },
    { id: "miss", type: "text", text: "placeholder", from: { text: "/nope/x" } },
    { id: "evil", type: "text", text: "-", from: { text: "/evil" } },
    { id: "obj", type: "heading", text: "keep", from: { text: "/obj" } },
    { id: "esc", type: "badge", text: "-", from: { text: "/a~1b/c~0d" } },
    { id: "card", type: "card", title: "Note", children: [
      { id: "f", type: "form", children: [{ id: "in", type: "text_input", bind: "note" }] }] },
    { id: "st", type: "stat", label: "Kyiv", value: "—", format: { decimals: 1, unit: "°C" },
      from: { value: "/w/temp", delta: "/w/change", spark: "/w/series" } },
    { id: "g", type: "gauge", value: 0, min: 0, max: 100, bands: [{ to: 50, tone: "good" }, { to: 100, tone: "bad" }], from: { value: "/g" } },
    { id: "gl", type: "gauge", kind: "linear", min: 0, max: 10, from: { value: "/g2" } },
    { id: "c", type: "clock", mode: "countdown", at: "2099-01-01T00:00:00Z", from: { at: "/kick" } },
    { id: "ct", type: "clock", mode: "time", tz: "UTC" },
    { id: "p", type: "progress", value: 7, max: 100, from: { value: "/pnum" } },
    { id: "x", type: "x-probe", label: "probe", from: { temp: "/w/temp" } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  const values = { w: { temp: 21.5, change: -1.5, series: [1, 3, 2, { v: 5 }] }, evil, obj: { a: 1 },
    "a/b": { "c~d": "escaped" }, g: 25, g2: "7", kick, pnum: "abc" };
  const boundAt = Date.now();
  window.__emit("data", { rev: 1, values });
  await window.__settled("s");

  const text = (id) => (q(id) || {}).textContent;
  check(text("t") === "21.5", "a bound text shows the value, got " + text("t"));
  check(text("miss") === "placeholder", "a missing value keeps the placeholder, got " + text("miss"));
  check(text("evil") === evil, "a markup value is shown as text, got " + text("evil"));
  check(!document.querySelector("#fluid-root img, #fluid-root script"), "a markup value made an element");
  check(text("obj") === "keep", "an object on a text prop keeps the placeholder, got " + text("obj"));
  check(text("esc") === "escaped", "a pointer's ~1 and ~0 are read, got " + text("esc"));
  check((q("p") || { getAttribute: () => "" }).getAttribute("aria-valuenow") === "7", "a non-numeric number keeps the placeholder");
  const stv = q("st") && q("st").querySelector(".fl-stat-value");
  check(stv && stv.textContent === "21.5 °C", "the stat shows its formatted value, got " + (stv && stv.textContent));
  const delta = q("st") && q("st").querySelector(".fl-stat-delta");
  check(delta && delta.dataset.tone === "bad" && delta.textContent.startsWith("▼"), "a fall is bad when up is good, got " + (delta && delta.dataset.tone + " " + delta.textContent));
  const spark = q("st") && q("st").querySelector("polyline");
  check(spark && spark.getAttribute("points").split(" ").length === 4, "the spark draws its four points, numbers and {v}");
  const needle = () => (q("g").querySelector(".fl-gauge-needle") || { getAttribute: () => "" }).getAttribute("transform");
  check(needle() === "rotate(-45.00 60 62)", "the needle points at 25 of 100, got " + needle());
  check(q("g").getAttribute("aria-valuenow") === "25", "the gauge reports its value");
  const bar = () => q("gl").querySelector(".fl-gauge-bar").getAttribute("width");
  check(bar() === "70.00", "a numeric string fills the linear gauge, got " + bar());
  const countdown = () => q("c").querySelector(".fl-clock-time").textContent;
  const shown = countdown(), shownBy = Date.now();
  check(counts(shown, boundAt, shownBy), "the countdown counts to at, got " + shown + " with " + (kickAt - shownBy) + " ms left");
  check(/^\d{2}:\d{2}:\d{2}/.test(q("ct").querySelector(".fl-clock-time").textContent), "the clock shows the time");

  // A data frame redraws only the bound nodes: no element is built again or
  // moved, and the person's field keeps its focus and text.
  const before = new Map([...document.querySelectorAll("[data-fl-id]")].map((el) => [el.dataset.flId, el]));
  const input = q("in").querySelector("input");
  input.focus();
  input.value = "typing";
  input.setSelectionRange(2, 4);
  // Any change of the DOM's shape outside a bound node's own element is a
  // rebuild: the card's title and the form's button are made afresh on
  // every build. The clocks tick on their own.
  const boundIds = new Set(["t", "miss", "evil", "obj", "esc", "st", "g", "gl", "c", "ct", "p", "x"]);
  let structural = 0;
  const mo = new MutationObserver((ms) => {
    for (const m of ms) {
      const at = m.target.nodeType === 1 ? m.target : m.target.parentElement;
      const owner = at && at.closest("[data-fl-id]");
      if (!owner || !boundIds.has(owner.dataset.flId)) structural++;
    }
  });
  mo.observe(document.getElementById("fluid-root"), { childList: true, subtree: true });

  const next = Object.assign({}, values, { w: { temp: 30, change: 2, series: [1, 2] }, g: 75 });
  window.__holdFrames();
  const t0 = performance.now();
  window.__emit("data", { rev: 2, values: next });
  if (reduce) {
    check(stv.textContent === "30.0 °C", "under reduced motion the stat lands at once, got " + stv.textContent);
    check(needle() === "rotate(45.00 60 62)", "under reduced motion the needle lands at once, got " + needle());
  } else {
    check(stv.textContent !== "30.0 °C", "the stat counts to its new value rather than jumping");
    check(needle() === "rotate(-45.00 60 62)", "the needle eases rather than jumping, got " + needle());
  }
  if (!reduce) {
    // A frame a quarter of the way through the 400 ms count, then one past
    // its end.
    window.__stepFrames(t0 + 100);
    const mid = parseFloat(stv.textContent);
    check(mid > 21.5 && mid < 30, "mid-count the stat shows a number between, got " + stv.textContent);
    window.__stepFrames(t0 + 1000);
  }
  window.__releaseFrames();
  // The page's clock jumps 30 s ahead, so the countdown's next tick must
  // show 30 s less. One that is frozen, or runs at a wrong rate, is then off
  // by far more than any second the check could blame on the machine.
  const realNow = Date.now;
  Date.now = () => realNow.call(Date) + 30000;
  const clockBefore = countdown(), jumpedAt = Date.now();
  await sleep(1250);
  for (let i = 0; i < 100 && countdown() === clockBefore; i++) await sleep(100);
  const ticked = countdown(), tickedBy = Date.now();
  Date.now = realNow;
  mo.disconnect();
  check(stv.textContent === "30.0 °C", "the stat ends at its new value, got " + stv.textContent);
  check(needle() === "rotate(45.00 60 62)", "the needle ends at 75, got " + needle());
  check(delta.dataset.tone === "good" && delta.textContent.startsWith("▲"), "a rise is good, got " + delta.dataset.tone);
  check(text("t") === "30", "the bound text follows the data, got " + text("t"));
  check(structural === 0, structural + " changes outside the bound nodes: a data frame rebuilt the tree");
  for (const [id, el] of before) check(q(id) === el, "node " + id + " was built again by a data frame");
  check(document.activeElement === input && input.value === "typing" && input.selectionStart === 2 && input.selectionEnd === 4,
    "the field the person types in kept its focus, text and selection");
  check(ticked !== clockBefore, "the countdown ticks each second");
  check(counts(ticked, jumpedAt, tickedBy), "the countdown follows the clock, got " + ticked + " with " + (kickAt - tickedBy) + " ms left");

  // A value the data no longer holds gives the tree's placeholder back.
  window.__emit("data", { rev: 3, values: { w: {} } });
  await sleep(50);
  check(text("t") === "—", "a value removed from the data shows the placeholder again, got " + text("t"));
  check(stv.textContent === "—", "a stat whose value is gone shows its placeholder, got " + stv.textContent);
  check(window.__pwned === undefined, "a value's markup ran");

  // A feed's status (RFC HR §3.2) marks the nodes bound under it stale once
  // its last success is older than its stale_after_s, and only those.
  const fresh = new Date().toISOString(), old = new Date(Date.now() - 600000).toISOString();
  window.__emit("data", { rev: 4, values: Object.assign({}, next, { _feeds: {
    wx: { ok: false, at: fresh, last_ok: old, error: "x", into: ["/w"], stale_after_s: 60 },
    gg: { ok: true, at: fresh, last_ok: fresh, into: ["/g"], stale_after_s: 60 },
    never: { ok: false, at: fresh, error: "y", into: ["/pnum"], stale_after_s: 60 } } }) });
  await sleep(50);
  const stale = (id) => q(id).hasAttribute("data-fl-stale");
  check(stale("t") && stale("st"), "nodes bound under a stale feed are marked");
  check(stale("p"), "a node bound under a feed that never succeeded is marked");
  check(!stale("g") && !stale("gl") && !stale("miss"), "nodes bound under a fresh feed or none are not marked");
  window.__emit("data", { rev: 5, values: Object.assign({}, next, { _feeds: {
    wx: { ok: true, at: fresh, last_ok: fresh, into: ["/w"], stale_after_s: 60 } } }) });
  await sleep(50);
  check(!stale("t") && !stale("st") && !stale("p"), "a fresh success clears the mark");

  // The x- component's frame posts what it was handed; give it time.
  window.__emit("data", { rev: 6, values: next });
  await sleep(1500);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

func TestMissingChromeFails_OnlyWhenCIRequiresIt(t *testing.T) {
	for _, c := range []struct {
		require string
		want    bool
	}{{"", false}, {"1", true}, {"true", true}} {
		if got := missingChromeFails(c.require); got != c.want {
			t.Errorf("missingChromeFails(%q) = %v, want %v", c.require, got, c.want)
		}
	}
}
