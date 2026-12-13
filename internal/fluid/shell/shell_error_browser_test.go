package shell

import (
	"strings"
	"testing"
)

// RFC IE §4.6: a revision the page cannot draw is reported to the agent on
// ./_fluid/error, once per revision, and the person sees that the page could
// not be drawn. The same revision again (a reconnect) is not reported
// twice; the next revision that fails is.
func TestShell_RenderErrorPostedOncePerRevision(t *testing.T) {
	res, events := servePage(t, renderErrorCheckJS, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	got := events()
	if n := strings.Count(got, "error: "); n != 2 {
		t.Fatalf("the page reported %d render errors, want 2 (revisions 1 and 2):\n%s", n, got)
	}
	if !strings.Contains(got, `"rev":1`) || !strings.Contains(got, `"rev":2`) {
		t.Errorf("the reports do not name revisions 1 and 2:\n%s", got)
	}
}

const renderErrorCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  // children that is no list: no tree the core stores, but the page must
  // not be left half drawn by one.
  const bad = { id: "s", type: "screen", children: 5 };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree: bad, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  await sleep(300);
  check(/could not be drawn/.test(document.body.textContent), "the person was not told the page could not be drawn");
  window.__emit("snapshot", { fluid: 1, rev: 1, tree: bad, closed: false });
  await sleep(300);
  window.__emit("snapshot", { fluid: 1, rev: 2, tree: bad, closed: false });
  await sleep(300);
  window.__emit("snapshot", { fluid: 1, rev: 3, tree: { id: "s", type: "screen", children: [{ id: "t", type: "text", text: "fine" }] }, closed: false });
  await sleep(300);
  check(/fine/.test(document.body.textContent), "a good revision after a bad one was not drawn");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
