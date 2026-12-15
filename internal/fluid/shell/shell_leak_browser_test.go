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
// component frame is held to its host", "A custom component reaches no
// address over WebRTC" and the "Not defended" line after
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

// Known gap (SECURITY.md, "Not defended": preconnect, DNS prefetch, navigation). A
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

// --- navigation ---------------------------------------------------------------

// Known gap (SECURITY.md, "Not defended"). A navigation looks up the name
// it is sent to before any policy refuses it: a frame the component makes
// inside its host (refused by the host's policy, which allows no frame) and
// the component's own frame, sent away several times in a row (the page
// tears it down, but only after). So removing link hints from a
// component's document would not stop it having the browser look up names
// it chose, and the component host does not try.
func TestShell_KnownGap_ANavigationLooksUpAnyName(t *testing.T) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	tag := "lc" + hex.EncodeToString(b)
	netLog := filepath.Join(t.TempDir(), "net.json")
	check := strings.NewReplacer("__TAG__", tag).Replace(navCheckJS)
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
	if !strings.Contains(log, tag+"-child.test") {
		t.Error("a refused frame's navigation looked up nothing" + gapClosed)
	}
	for _, n := range []string{"-self0.test", "-self1.test", "-self2.test"} {
		if !strings.Contains(log, tag+n) {
			t.Errorf("the component frame's navigation to %s looked up nothing"+gapClosed, tag+n)
		}
	}
}

// navComponentJS sends a frame of its own, then its own frame, to names it
// is handed.
const navComponentJS = `
export default class Nav {
  mount(el, props, api) {
    el.textContent = "nav";
    const f = document.createElement("iframe");
    document.body.appendChild(f);
    f.src = "http://" + props.tag + "-child.test/";
    api.emit("mounted", null);
    setTimeout(() => { for (let i = 0; i < 3; i++) location.href = "http://" + props.tag + "-self" + i + ".test/"; }, 500);
  }
}
`

const navCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "n", type: "x-nav", tag: "__TAG__", on: { mounted: { event: "mounted" } } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const n = document.querySelector('[data-fl-id="n"]');
  check(n && n.tagName === "IFRAME", "the component was not drawn as a frame");
  await sleep(5000);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// --- WebRTC -------------------------------------------------------------------

// A component reaches no address over WebRTC, though no policy or header
// governs it (CSP's webrtc directive, which the host declares, is enforced
// by no engine tested): the component host removes the constructors before
// the component runs. Each way back to one is tried: the constructor and
// its prefixed name, with a STUN and a TURN server; a frame of the
// component's own (another opaque origin, so its window is closed to the
// component); a frame running a blob script the component made (not the
// frame's origin); a frame running the host's own script, the one inline
// script its policy allows, handed a component that gathers (the script
// removes WebRTC there too); and a worker (which has none). No datagram
// reaches either server.
func TestShell_AComponentReachesNoAddressOverWebRTC(t *testing.T) {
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
	if n := strings.Count(got, `"name":"rtc"`); n != len(rtcWays) {
		t.Fatalf("%d of the %d components reported:\n%s", n, len(rtcWays), got)
	}
	if stun.count() != 0 {
		t.Errorf("a component reached the STUN server (%d datagrams):\n%s", stun.count(), got)
	}
	if turn.count() != 0 {
		t.Errorf("a component reached the TURN server (%d datagrams):\n%s", turn.count(), got)
	}
	if strings.Contains(got, "gathering") {
		t.Errorf("a component gathered candidates:\n%s", got)
	}
}

// The policy names WebRTC too, for an engine that enforces it.
func TestShell_ComponentHostPolicyBlocksWebRTC(t *testing.T) {
	if !strings.Contains(ComponentHostPolicy, "; webrtc 'block'") {
		t.Errorf("the component host's policy does not block WebRTC: %q", ComponentHostPolicy)
	}
}

// rtcWays are the components rtcCheckJS draws: the way each tries.
var rtcWays = []string{"own", "turn", "webkit", "frame", "srcdoc", "gadget", "worker"}

// rtcComponentJS gathers ICE candidates against the STUN or TURN server
// its props name, the way its props say, and reports how far it got.
const rtcComponentJS = `
const gather = async (PC, props) => {
  const servers = props.turn ? [{ urls: props.turn, username: "held", credential: "held" }] : [{ urls: props.stun }];
  const pc = new PC({ iceServers: servers });
  pc.createDataChannel("x");
  const done = new Promise((res) => {
    pc.onicegatheringstatechange = () => { if (pc.iceGatheringState === "complete") res(); };
    setTimeout(res, 4000);
  });
  await pc.setLocalDescription(await pc.createOffer());
  await done;
  const s = "gathering " + pc.iceGatheringState;
  pc.close();
  return s;
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ways = {
  own: (props) => gather(RTCPeerConnection, props),
  turn: (props) => gather(RTCPeerConnection, props),
  webkit: (props) => gather(webkitRTCPeerConnection, props),
  frame(props) {
    const f = document.createElement("iframe");
    document.body.appendChild(f);
    let PC;
    try { PC = f.contentWindow.RTCPeerConnection; } catch (_) { PC = window[0].RTCPeerConnection; }
    return gather(PC, props);
  },
  async srcdoc(props) {
    const code = "(" + gather + ")(RTCPeerConnection, " + JSON.stringify(props) + ")";
    const u = URL.createObjectURL(new Blob([code], { type: "text/javascript" }));
    const f = document.createElement("iframe");
    f.srcdoc = "<script src='" + u + "'></scr" + "ipt>";
    document.body.appendChild(f);
    await sleep(5000);
    return "waited on its frame";
  },
  async gadget(props) {
    const host = [...document.scripts].find((s) => !s.src);
    const f = document.createElement("iframe");
    f.srcdoc = '<div id="fluid-component"></div><script>' + host.textContent + "</scr" + "ipt>";
    const loaded = new Promise((r) => { f.onload = r; });
    document.body.appendChild(f);
    await loaded;
    const ch = new MessageChannel();
    const got = new Promise((res) => {
      ch.port1.onmessage = (e) => {
        const m = e.data || {};
        if (m.type === "emit") res("its frame said " + JSON.stringify(m.value));
        if (m.type === "error") res("its frame failed: " + m.message);
      };
      setTimeout(() => res("its frame was silent"), 6000);
    });
    f.contentWindow.postMessage({ fluidComponent: 1, type: "ping", nonce: "n" }, "*", [ch.port2]);
    const source = "export default class { async mount(el, p, api) { let r; try { r = await (" + gather +
      ")(RTCPeerConnection, p); } catch (e) { r = 'refused: ' + e; } api.emit('rtc', r); } }";
    ch.port1.postMessage({ fluidComponent: 1, type: "load", node: "g", source, props: { stun: props.stun } });
    return got;
  },
  worker(props) {
    const code = "try { (" + gather + ")(RTCPeerConnection, " + JSON.stringify(props) +
      ").then((r) => postMessage(r), (e) => postMessage('refused: ' + e)); } catch (e) { postMessage('refused: ' + e); }";
    const w = new Worker(URL.createObjectURL(new Blob([code], { type: "text/javascript" })));
    return new Promise((res) => {
      w.onmessage = (e) => res(String(e.data));
      w.onerror = (e) => res("its worker failed: " + e.message);
      setTimeout(() => res("its worker was silent"), 6000);
    });
  },
};
export default class Rtc {
  async mount(el, props, api) {
    el.textContent = "rtc";
    let r;
    try { r = await ways[props.via](props); } catch (e) { r = "refused: " + e; }
    api.emit("rtc", props.via + ": " + r);
  }
}
`

const rtcCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const ways = ["own", "turn", "webkit", "frame", "srcdoc", "gadget", "worker"];
  const tree = { id: "s", type: "screen", children: ways.map((via) => (
    { id: via, type: "x-rtc", via, stun: "__STUN__", turn: via === "turn" ? "__TURN__" : "", on: { rtc: { event: "rtc" } } })) };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  for (const via of ways) {
    const el = document.querySelector('[data-fl-id="' + via + '"]');
    check(el && el.tagName === "IFRAME", "component " + via + " was not drawn as a frame");
  }
  // The slowest way reports within about 10 s of mounting.
  await sleep(12000);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
