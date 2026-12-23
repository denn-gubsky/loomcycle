package shell

import "testing"

// An open dialog is over the whole page wherever its node stands in the
// tree: what follows a card that holds one neither covers it nor takes a
// click meant for its backdrop.
func TestShell_ADialogInACardIsOverWhatFollowsTheCard(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, `"use strict";window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "c", type: "card", children: [ { id: "d", type: "dialog", title: "Sure?", open: true, children: [ { id: "x", type: "text", text: "hello" } ] } ] },
  { id: "c2", type: "card", children: [ { id: "pay", type: "button", label: "Pay now" } ] } ] } });`)
	waitFor(p.ctx, t, p.c, `!!document.querySelector('[data-fl-id="pay"]') && !document.documentElement.dataset.flMotion`)
	var under bool
	p.c.evalInto(p.ctx, t, `(() => { const r = document.querySelector('[data-fl-id="pay"]').getBoundingClientRect();
	  return !!document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2).closest(".fl-dialog"); })()`, &under)
	if !under {
		t.Error("a button after the card is drawn over the open dialog")
	}
}
