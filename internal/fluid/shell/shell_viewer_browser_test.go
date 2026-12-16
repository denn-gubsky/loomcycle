package shell

import "testing"

// A viewer of a shared surface (RFC IH §8): the snapshot's role draws the
// controls that post a gesture off (inert, aria-disabled), leaves the tabs
// the person's own, and a role taken back to participant draws them on
// again. An owner's snapshot, with no role, draws them on.
func TestShell_ViewerDrawsGestureControlsOff(t *testing.T) {
	res, _ := servePage(t, viewerCheckJS, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const viewerCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const tree = { id: "s", type: "screen", children: [
    { id: "go", type: "button", label: "Go", on: { press: { event: "go", wake: true } } },
    { id: "sw", type: "toggle", label: "On", bind: "on" },
    { id: "t", type: "tabs", children: [
      { id: "a", type: "section", label: "A", children: [{ id: "ta", type: "text", text: "a" }] },
      { id: "b", type: "section", label: "B", children: [{ id: "tb", type: "text", text: "b" }] },
    ] },
  ] };
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const off = (id) => { const el = q(id); return !!el && el.inert && el.getAttribute("aria-disabled") === "true"; };

  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  await window.__settled("go", "sw", "t");
  check(!off("go") && !off("sw"), "the owner's controls were drawn off");
  check(!document.body.classList.contains("fl-viewer"), "the owner's page is marked a viewer's");

  window.__emit("snapshot", { fluid: 1, rev: 2, tree, closed: false, role: "viewer" });
  await window.__settled("go", "sw", "t");
  check(off("go"), "a viewer's button was not drawn off");
  check(off("sw"), "a viewer's toggle was not drawn off");
  check(!q("t").inert, "a viewer's tabs were drawn off: they are the person's own");
  check(document.body.classList.contains("fl-viewer"), "the viewer's page is not marked");

  window.__emit("snapshot", { fluid: 1, rev: 2, tree, closed: false, role: "participant" });
  await window.__settled("go", "sw", "t");
  check(!off("go") && !off("sw"), "a participant's controls stayed off");
  check(!q("go").hasAttribute("aria-disabled"), "a participant's button kept aria-disabled");
  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
