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
