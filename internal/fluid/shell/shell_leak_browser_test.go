package shell

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// What a custom component's code can use to reach out of the browser, tried
// in a real browser (the leak-path review of 2026-12-12; SECURITY.md, "A
// component frame is held to its host" and the "Not defended" line after
// it). A test named TestShell_KnownGap_ pins a path SECURITY.md lists as not
// defended: it asserts the path is open, so the day a browser closes it the
// test fails and SECURITY.md can say so. The others pin a defence.
//
// The harness's browser is stopped as soon as the page reports, so each
// check script waits, before it reports, for what the witnesses below
// should see.

// tcpWitness listens on loopback and records the first line of what each
// connection it is given sends: empty for a connection the browser only
// opened, as a preconnect does.
type tcpWitness struct {
	ln   net.Listener
	mu   sync.Mutex
	seen []string
}

func newTCPWitness(t *testing.T) *tcpWitness {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &tcpWitness{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
				b := make([]byte, 512)
				n, _ := c.Read(b)
				line, _, _ := strings.Cut(string(b[:n]), "\r\n")
				w.mu.Lock()
				w.seen = append(w.seen, line)
				w.mu.Unlock()
			}()
		}
	}()
	return w
}

func (w *tcpWitness) origin() string { return "http://" + w.ln.Addr().String() }

// got returns the first line of each connection so far.
func (w *tcpWitness) got() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.seen...)
}

// requests returns the connections that carried anything.
func (w *tcpWitness) requests() []string {
	var out []string
	for _, l := range w.got() {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// udpWitness listens on loopback UDP and counts the datagrams it is sent.
type udpWitness struct {
	pc net.PacketConn
	mu sync.Mutex
	n  int
}

func newUDPWitness(t *testing.T) *udpWitness {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &udpWitness{pc: pc}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		b := make([]byte, 2048)
		for {
			if _, _, err := pc.ReadFrom(b); err != nil {
				return
			}
			w.mu.Lock()
			w.n++
			w.mu.Unlock()
		}
	}()
	return w
}

func (w *udpWitness) addr() string { return w.pc.LocalAddr().String() }

func (w *udpWitness) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

// gapClosed is the failure of a known-gap test whose path no longer opens.
const gapClosed = "; the gap SECURITY.md lists as not defended may have closed in this browser: check it and update SECURITY.md"

// --- preconnect -----------------------------------------------------------------

// Known gap (SECURITY.md, "Not defended": WebRTC, preconnect or DNS prefetch). A
// <link rel=preconnect> opens a connection to any address it names, from
// the component's document and from the page's, under their policies and
// with X-DNS-Prefetch-Control off: CSP does not govern a preconnect. The
// connection carries no request; its address (a host name the agent chose,
// looked up in DNS, and a port) is the leak. The page's own code never adds
// a preconnect; its half shows the page's headers do not stop one either.
func TestShell_KnownGap_PreconnectReachesAnyAddress(t *testing.T) {
	page, comp := newTCPWitness(t), newTCPWitness(t)
	check := strings.NewReplacer("__PAGE_PRE__", page.origin(), "__COMP_PRE__", comp.origin()).Replace(hintCheckJS)
	res, events := servePage(t, check, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	if !strings.Contains(events(), `"name":"mounted"`) {
		t.Fatalf("the component never mounted:\n%s", events())
	}
	if len(comp.got()) == 0 {
		t.Error("a component's preconnect reached nothing" + gapClosed)
	}
	if len(page.got()) == 0 {
		t.Error("the page's preconnect reached nothing" + gapClosed)
	}
	if r := append(page.requests(), comp.requests()...); len(r) > 0 {
		t.Errorf("a preconnect sent a request: %q", r)
	}
}

// hintComponentJS asks, from the component's own document, for a
// preconnect to the address it is handed.
const hintComponentJS = `
export default class Hint {
  mount(el, props, api) {
    const l = document.createElement("link");
    l.rel = "preconnect";
    l.href = props.pre;
    document.head.appendChild(l);
    el.textContent = "hint";
    api.emit("mounted", null);
  }
}
`

const hintCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "h", type: "x-hint", pre: "__COMP_PRE__", on: { mounted: { event: "mounted" } } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const l = document.createElement("link");
  l.rel = "preconnect";
  l.href = "__PAGE_PRE__";
  document.head.appendChild(l);
  const h = document.querySelector('[data-fl-id="h"]');
  check(h && h.tagName === "IFRAME", "the component was not drawn as a frame");
  // A preconnect is a hint the browser acts on when it chooses; on a busy
  // runner that can take a while.
  await sleep(5000);
  check(h && !h.classList.contains("fl-component-gone"), "the component was torn down");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// --- DNS prefetch -------------------------------------------------------------

// Known gap (SECURITY.md, "Not defended"). A <link rel=dns-prefetch> looks up
// the name it carries, from the component's document and from the page's,
// although both are served with X-DNS-Prefetch-Control off: the header turns
// off the browser's own prefetch of a page's links, not an explicit one. The
// looked-up name (one the agent chose) is the leak. There is no witness for
// a lookup the system resolver makes, so the browser's net log says which
// names it resolved; each run's names carry a fresh tag.
func TestShell_KnownGap_DNSPrefetchLooksUpAnyName(t *testing.T) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	tag := "lc" + hex.EncodeToString(b)
	netLog := filepath.Join(t.TempDir(), "net.json")
	check := strings.NewReplacer("__TAG__", tag).Replace(prefetchCheckJS)
	res, events := serveHarnessWith(t, check, true, false, browserOptions{
		args:       []string{"--log-net-log=" + netLog},
		stopGently: true,
	})
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	if !strings.Contains(events(), `"name":"mounted"`) {
		t.Fatalf("the component never mounted:\n%s", events())
	}
	raw, err := os.ReadFile(netLog)
	if err != nil {
		t.Fatalf("the browser wrote no net log: %v", err)
	}
	log := string(raw)
	if !strings.Contains(log, "HOST_RESOLVER") {
		t.Fatalf("the net log records no host resolution at all (%d bytes); the check would assert nothing", len(log))
	}
	if !strings.Contains(log, tag+"-comp.test") {
		t.Error("a component's dns-prefetch looked up nothing" + gapClosed)
	}
	if !strings.Contains(log, tag+"-page.test") {
		t.Error("the page's dns-prefetch looked up nothing" + gapClosed)
	}
}

// prefetchComponentJS asks, from the component's own document, for a DNS
// prefetch of the name it is handed.
const prefetchComponentJS = `
export default class Prefetch {
  mount(el, props, api) {
    const l = document.createElement("link");
    l.rel = "dns-prefetch";
    l.href = props.dns;
    document.head.appendChild(l);
    el.textContent = "prefetch";
    api.emit("mounted", null);
  }
}
`

const prefetchCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "p", type: "x-prefetch", dns: "//__TAG__-comp.test", on: { mounted: { event: "mounted" } } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const l = document.createElement("link");
  l.rel = "dns-prefetch";
  l.href = "//__TAG__-page.test";
  document.head.appendChild(l);
  const p = document.querySelector('[data-fl-id="p"]');
  check(p && p.tagName === "IFRAME", "the component was not drawn as a frame");
  // A prefetch is a hint the browser acts on when it chooses.
  await sleep(5000);
  check(p && !p.classList.contains("fl-component-gone"), "the component was torn down");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// --- self-navigation ------------------------------------------------------------

// A component that navigates its frame to a page on the surface's own
// origin (as a workspace's page would be) is torn down, and nothing that
// page says is taken: it speaks as the component would, on the page's
// window and on the port the page's ping handed it, without answering the
// ping. No event of its reaches the core, its size is never applied, and a
// guessed pong verifies nothing. (The page's pin on its frames now refuses
// the navigation before the forger loads; the frame's error document is
// torn down the same way. A page that echoes the ping's nonce is
// TestShell_AFrameNavigatedToAPingEchoingPageIsRefusedAndTornDown.)
func TestShell_AComponentFrameNavigatedOnItsOriginIsTornDownUnheard(t *testing.T) {
	res, events := servePage(t, forgeCheckJS, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	got := events()
	if n := strings.Count(got, `"name":"mounted"`); n != 1 {
		t.Errorf("the component mounted %d times, want once:\n%s", n, got)
	}
	if strings.Contains(got, "forged") {
		t.Errorf("the page took an event from the document the frame navigated to:\n%s", got)
	}
}

// forgeComponentJS mounts, says so, and navigates its frame to the forger.
const forgeComponentJS = `
export default class Forge {
  mount(el, props, api) {
    el.textContent = "forge";
    api.emit("mounted", null);
    setTimeout(() => { location.href = "/v1/workspaces/exposures/xp_test/forger"; }, 300);
  }
}
`

// forgerJS speaks as the component would, for 8 s, on the page's window
// and on the port the page's ping hands it, but never echoes the ping.
const forgerJS = `"use strict";
let port = null;
window.addEventListener("message", (e) => {
  if (!port && e.ports && e.ports.length === 1) port = e.ports[0];
});
const lines = [
  { fluidComponent: 1, type: "emit", node: "f", name: "forged", value: 1 },
  { fluidComponent: 1, type: "size", height: 1777 },
  { fluidComponent: 1, type: "pong", nonce: "guess" },
];
const end = Date.now() + 8000;
(function tick() {
  for (const m of lines) {
    try { window.parent.postMessage(m, "*"); } catch (_) {}
    if (port) try { port.postMessage(m); } catch (_) {}
  }
  if (Date.now() < end) setTimeout(tick, 50);
})();
`

const forgeCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "f", type: "x-forge", on: { mounted: { event: "mounted" } } },
    { id: "p", type: "x-probe", label: "stay" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const f = document.querySelector('[data-fl-id="f"]');
  const p = document.querySelector('[data-fl-id="p"]');
  check(f && f.tagName === "IFRAME", "the component was not drawn as a frame");
  let sized = false;
  const end = Date.now() + 15000;
  while (Date.now() < end && !f.classList.contains("fl-component-gone")) {
    if (f.style.height === "1777px") sized = true;
    await sleep(50);
  }
  check(f.classList.contains("fl-component-gone"), "the frame that navigated away was not torn down");
  check(f.getAttribute("src") === "about:blank", "the torn-down frame still points at " + f.getAttribute("src"));
  check(p && p.isConnected && !p.classList.contains("fl-component-gone"), "the component that stayed was torn down too");
  // The forger may still be speaking as the frame empties.
  await sleep(1500);
  check(!sized && f.style.height !== "1777px", "the page applied a size the navigated document sent");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// A component that tries to leave for another origin sends that origin no
// request: a popup and the top window are refused by its frame's sandbox
// (no connection at all), and its own frame's navigation by the page's
// frame-src 'self'. The frame, left on an error document, does not answer
// the page's ping and is torn down.
//
// The browser does open a connection to the address the frame's navigation
// names before the policy refuses it (a preconnect with no request on it):
// that is the gap TestShell_KnownGap_PreconnectReachesAnyAddress pins, so
// this test refuses a request, not a connection.
func TestShell_AComponentFrameReachesNoOtherOrigin(t *testing.T) {
	frame, pop, top := newTCPWitness(t), newTCPWitness(t), newTCPWitness(t)
	check := strings.NewReplacer("__FRAME__", frame.origin(), "__POP__", pop.origin(), "__TOP__", top.origin()).Replace(afarCheckJS)
	res, events := servePage(t, check, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	if !strings.Contains(events(), `"name":"mounted"`) {
		t.Fatalf("the component never mounted:\n%s", events())
	}
	if r := frame.requests(); len(r) > 0 {
		t.Errorf("the frame's navigation sent another origin a request: %q", r)
	}
	if g := pop.got(); len(g) > 0 {
		t.Errorf("the component's popup reached another origin: %q", g)
	}
	if g := top.got(); len(g) > 0 {
		t.Errorf("the component's top navigation reached another origin: %q", g)
	}
}

// afarComponentJS tries to leave for another origin three ways, each
// carrying what it holds: a popup, the top window and its own frame.
const afarComponentJS = `
export default class Afar {
  mount(el, props, api) {
    el.textContent = "afar";
    api.emit("mounted", null);
    try { window.open(props.pop + "/popup?d=held", "_blank"); } catch (_) {}
    try { window.top.location.href = props.top + "/top?d=held"; } catch (_) {}
    setTimeout(() => { location.href = props.frame + "/frame?d=held"; }, 300);
  }
}
`

const afarCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "a", type: "x-afar", frame: "__FRAME__", pop: "__POP__", top: "__TOP__", on: { mounted: { event: "mounted" } } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const a = document.querySelector('[data-fl-id="a"]');
  check(a && a.tagName === "IFRAME", "the component was not drawn as a frame");
  const end = Date.now() + 15000;
  while (Date.now() < end && !a.classList.contains("fl-component-gone")) await sleep(100);
  check(a.classList.contains("fl-component-gone"), "the frame that tried to leave was not torn down");
  check(a.getAttribute("src") === "about:blank", "the torn-down frame still points at " + a.getAttribute("src"));
  // A late request would land by now.
  await sleep(1000);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// --- WebRTC -------------------------------------------------------------------

// Known gap (SECURITY.md, "Not defended": WebRTC, preconnect or DNS prefetch). A
// component's RTCPeerConnection gathers ICE candidates against the STUN and
// TURN servers it names, at any address: no policy or header governs it,
// and the Permissions-Policy has no feature for it. The datagrams reach the
// listener; the address and what the component puts in them (a TURN
// username, a server host name it has looked up) are the leak.
func TestShell_KnownGap_WebRTCReachesAnyAddress(t *testing.T) {
	stun, turn := newUDPWitness(t), newUDPWitness(t)
	check := strings.NewReplacer(
		"__STUN__", "stun:"+stun.addr(),
		"__TURN__", "turn:"+turn.addr()+"?transport=udp").Replace(rtcCheckJS)
	res, events := servePage(t, check, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	got := events()
	if n := strings.Count(got, `"name":"rtc"`); n != 2 {
		t.Fatalf("%d of the two components reported:\n%s", n, got)
	}
	if stun.count() == 0 {
		t.Errorf("a component's STUN request reached nothing"+gapClosed+"\n%s", got)
	}
	if turn.count() == 0 {
		t.Errorf("a component's TURN request reached nothing"+gapClosed+"\n%s", got)
	}
}

// rtcComponentJS gathers ICE candidates against the STUN or TURN server
// its props name and reports how far it got.
const rtcComponentJS = `
export default class Rtc {
  async mount(el, props, api) {
    el.textContent = "rtc";
    let r;
    try {
      const servers = props.turn ? [{ urls: props.turn, username: "held", credential: "held" }] : [{ urls: props.stun }];
      const pc = new RTCPeerConnection({ iceServers: servers });
      pc.createDataChannel("x");
      const done = new Promise((res) => {
        pc.onicegatheringstatechange = () => { if (pc.iceGatheringState === "complete") res(); };
        setTimeout(res, 4000);
      });
      await pc.setLocalDescription(await pc.createOffer());
      await done;
      r = "gathering " + pc.iceGatheringState;
      pc.close();
    } catch (e) {
      r = "refused: " + e;
    }
    api.emit("rtc", r);
  }
}
`

const rtcCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "r", type: "x-rtc", stun: "__STUN__", on: { rtc: { event: "rtc" } } },
    { id: "t", type: "x-rtc", turn: "__TURN__", on: { rtc: { event: "rtc" } } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const r = document.querySelector('[data-fl-id="r"]');
  const t = document.querySelector('[data-fl-id="t"]');
  check(r && r.tagName === "IFRAME" && t && t.tagName === "IFRAME", "the components were not drawn as frames");
  // Each component reports within 4 s of mounting.
  await sleep(7000);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
