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

// A viewer's own page is theirs to use (RFC IH §6.5): a tab switch and a
// dialog's close happen on the page and post nothing, with no toast; tabs
// and sections inside a form stay usable while the form's submit is off; a
// button they tap is refused on the page with a toast. A revision their
// page cannot draw is not reported: the core would refuse it (403 viewer).
// Real input through the DevTools protocol (the shell acts only on trusted
// events).
func TestShell_ViewerOwnPageQuietAndPostsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, viewerTreeJS)
	ctx, c := p.ctx, p.c
	waitFor(ctx, t, c, `!!document.querySelector('[data-fl-id="views"] [role="tab"]')`)
	toastHidden := func(what string) {
		t.Helper()
		var hidden bool
		c.evalInto(ctx, t, `document.getElementById("fluid-toast").hidden`, &hidden)
		if !hidden {
			var text string
			c.evalInto(ctx, t, `document.getElementById("fluid-toast").textContent`, &text)
			t.Errorf("%s: the page toasted %q", what, text)
		}
	}

	// The form's section stays open to the viewer; its submit is off.
	var form map[string]bool
	c.evalInto(ctx, t, `(() => { const f = document.querySelector('[data-fl-id="f"]');
	  const sec = document.querySelector('[data-fl-id="more"]');
	  const submit = f.querySelector(".fl-form-submit");
	  return { formInert: f.inert, sectionInert: sec.inert || !!sec.closest("[inert]"), submitInert: submit.inert }; })()`, &form)
	if form["formInert"] || form["sectionInert"] || !form["submitInert"] {
		t.Errorf("a viewer's form = %v; want the form and its section usable, its submit off", form)
	}

	// The dialog is drawn over the page: closed first.
	p.click("the dialog's close", `[data-fl-id="d"] .fl-dialog-close`, 0)
	toastHidden("a dialog's close")
	p.none("a viewer's dialog close")

	p.click("the second tab", `[data-fl-id="views"] [role="tab"]:nth-child(2)`, 0)
	var selected string
	c.evalInto(ctx, t, `document.querySelector('[data-fl-id="views"] [role="tab"][aria-selected="true"]').textContent`, &selected)
	if selected != "Two" {
		t.Errorf("the viewer's tab switch did not switch: %q selected", selected)
	}
	toastHidden("a tab switch")
	p.none("a viewer's tab switch")

	// A revision the page cannot draw: drawn as failed, never reported.
	c.evalInto(ctx, t, `(() => { window.__emit("snapshot", { fluid: 1, rev: 2, closed: false, role: "viewer",
	  tree: { id: "s", type: "screen", children: [{ id: "x", type: "stack", children: 7 }] } }); return true; })()`, new(bool))
	waitFor(ctx, t, c, `/could not be drawn/.test(document.body.textContent)`)
	p.none("a viewer's render error")
}

const viewerTreeJS = `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, role: "viewer", tree: { id: "s", type: "screen", children: [
  { id: "views", type: "tabs", on: { change: { event: "tab" } }, children: [
    { id: "one", type: "section", label: "One", children: [
      { id: "f", type: "form", on: { submit: { event: "send", wake: true } }, children: [
        { id: "more", type: "section", label: "More", children: [{ id: "note", type: "text", text: "inside" }] },
        { id: "name", type: "text_input", label: "Name", bind: "name" } ] } ] },
    { id: "two", type: "section", label: "Two", children: [{ id: "t2", type: "text", text: "two" }] } ] },
  { id: "d", type: "dialog", title: "Hello", open: true, on: { dismiss: { event: "closed" } }, children: [{ id: "dt", type: "text", text: "hi" }] }
] } });
window.__emit("data", { rev: 0, values: {} });
`
