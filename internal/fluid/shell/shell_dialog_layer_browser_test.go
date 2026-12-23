package shell

import (
	"strconv"
	"testing"
)

// An open dialog is over the whole page wherever its node stands in the
// tree: what follows a card that holds one neither covers it nor takes a
// click meant for its backdrop.
func TestShell_ADialogInACardIsOverWhatFollowsTheCard(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	draw := func(rev int, open bool) string {
		return `window.__emit("snapshot", { fluid: 1, rev: ` + strconv.Itoa(rev) + `, closed: false, transition: { kind: "morph", ms: 2000 }, tree: { id: "s", type: "screen", children: [
  { id: "c", type: "card", children: [ { id: "d", type: "dialog", title: "Sure?", open: ` + strconv.FormatBool(open) + `, children: [ { id: "x", type: "text", text: "hello" } ] } ] },
  { id: "c2", type: "card", children: [ { id: "pay", type: "button", label: "Pay now" } ] } ] } });`
	}
	p := openInputsPage(t, `"use strict";`+draw(1, true))
	waitFor(p.ctx, t, p.c, `!!document.querySelector('[data-fl-id="pay"]') && !document.documentElement.dataset.flMotion`)
	var under bool
	p.c.evalInto(p.ctx, t, `(() => { const r = document.querySelector('[data-fl-id="pay"]').getBoundingClientRect();
	  return !!document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2).closest(".fl-dialog"); })()`, &under)
	if !under {
		t.Error("a button after the card is drawn over the open dialog")
	}

	// A revision that closes it morphs the page: the card is the card that
	// was there, not one that comes in anew over its own contents.
	p.c.eval(p.ctx, t, draw(2, false))
	const entering = `document.getAnimations().filter((a) => a.animationName === "fl-enter").map((a) => a.effect.pseudoElement).join(" ")`
	waitFor(p.ctx, t, p.c, `document.getAnimations().some((a) => String(a.effect.pseudoElement).startsWith("::view-transition"))`)
	var anew string
	p.c.evalInto(p.ctx, t, entering, &anew)
	if anew != "" {
		t.Errorf("closing the dialog draws as new: %s", anew)
	}
}
