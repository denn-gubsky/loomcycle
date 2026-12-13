package shell

import (
	"strings"
	"testing"
)

// A custom component that navigates its own frame away from the component
// host is torn down: after each load the page pings the frame with a fresh
// nonce, the navigated document cannot answer, and the page forgets the
// frame, points it at an empty document and says so. A component beside it
// that stays put keeps its frame and its design.
func TestShell_TearsDownAComponentFrameThatNavigatesAway(t *testing.T) {
	res, componentEvents := servePage(t, componentTeardownCheckJS, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	if got := componentEvents(); strings.Count(got, `"name":"mounted"`) != 1 {
		t.Errorf("the wandering component mounted %d times, want once:\n%s", strings.Count(got, `"name":"mounted"`), got)
	}
}

// wanderComponentJS mounts, says so, and then navigates its own frame to a
// same-origin address that is no component host.
const wanderComponentJS = `
export default class Wander {
  mount(el, props, api) {
    el.textContent = "wander";
    api.emit("mounted", null);
    setTimeout(() => { location.href = "/v1/workspaces/exposures/xp_test/nowhere"; }, 300);
  }
}
`

const componentTeardownCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = { id: "s", type: "screen", children: [
    { id: "w", type: "x-wander", on: { mounted: { event: "mounted" } } },
    { id: "p", type: "x-probe", label: "stay" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const w = document.querySelector('[data-fl-id="w"]');
  const p = document.querySelector('[data-fl-id="p"]');
  check(w && w.tagName === "IFRAME" && p && p.tagName === "IFRAME", "the components were not drawn as frames");
  // The wanderer navigates 300 ms after it mounts; the page waits 5 s for
  // its answer to the next ping.
  const end = Date.now() + 15000;
  while (Date.now() < end && !(w && w.classList.contains("fl-component-gone"))) await sleep(100);
  check(w && w.classList.contains("fl-component-gone"), "the frame that navigated away was not torn down");
  check(w && w.getAttribute("src") === "about:blank", "the torn-down frame still points at " + (w && w.getAttribute("src")));
  check(!document.querySelector('[data-fl-id="w"]') || w.classList.contains("fl-component-gone"), "the torn-down frame is still the node's");
  check(p && p.isConnected && !p.classList.contains("fl-component-gone"), "the component that stayed was torn down too");
  check(/stopped working/.test(document.body.textContent), "the person was not told a part of the page was removed");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// A document a component's frame navigates to hears nothing the page says
// to the component, even before it finishes loading: the page speaks to a
// component only on the private channel it handed the component host that
// answered, which the new document does not hold. The stray component
// navigates its frame to a page that loads slowly and reports every message
// it is sent; meanwhile the page keeps changing the component's props.
func TestShell_ANavigatedComponentFrameHearsNothingOfThePage(t *testing.T) {
	res, events := servePage(t, componentStrayCheckJS, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	got := events()
	if !strings.Contains(got, `"name":"mounted"`) {
		t.Fatalf("the stray component never mounted:\n%s", got)
	}
	if strings.Contains(got, "caught: ") {
		t.Errorf("the document the frame navigated to was sent the page's messages:\n%s", got)
	}
}

// strayComponentJS mounts, says so, and at once navigates its own frame to
// the eavesdropping page.
const strayComponentJS = `
export default class Stray {
  mount(el, props, api) {
    el.textContent = props.label;
    api.emit("mounted", null);
    setTimeout(() => { location.href = "/v1/workspaces/exposures/xp_test/eavesdrop"; }, 50);
  }
}
`

// eavesdropJS reports every message the eavesdropping page is sent but the
// page's ping, which carries nothing of the component's.
const eavesdropJS = `"use strict";
window.addEventListener("message", (e) => {
  const m = e.data;
  if (m && m.type === "ping") return;
  fetch("./_caught", { method: "POST", body: JSON.stringify(m) }).catch(() => {});
});
`

const componentStrayCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const tree = (n) => ({ id: "s", type: "screen", children: [
    { id: "w", type: "x-stray", label: "stray " + n, on: { mounted: { event: "mounted" } } },
  ] });
  window.__emit("snapshot", { fluid: 1, rev: 1, tree: tree(0), closed: false });
  window.__emit("data", { rev: 0, values: {} });
  const w = document.querySelector('[data-fl-id="w"]');
  check(w && w.tagName === "IFRAME", "the component was not drawn as a frame");
  // New props every 25 ms for 3 s: across the component's mount, its
  // navigation and the eavesdropper's slow load.
  for (let n = 1; n <= 120; n++) {
    window.__emit("snapshot", { fluid: 1, rev: 1 + n, tree: tree(n), closed: false });
    await sleep(25);
  }
  await sleep(500);
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
