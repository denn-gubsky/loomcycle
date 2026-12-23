package shell

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// galleryTree draws a gallery of the pictures named in ids; m is one that
// moves.
func galleryTree(rev int, ids ...string) string {
	var kids []string
	for _, id := range ids {
		pic := `svg: '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 40 10"><rect width="40" height="10"/></svg>'`
		if id == "m" {
			pic = `src: { media: "` + strings.Repeat("6", 63) + `0" }`
		}
		kids = append(kids, `{ id: "`+id+`", type: "image", alt: "Picture `+id+`$host.locale", caption: "About `+id+`", width: "xs", `+pic+` }`)
	}
	return `window.__emit("snapshot", { fluid: 1, rev: ` + strconv.Itoa(rev) + `, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "g", type: "gallery", label: "Trip", columns: 2, aspect: "4:3", children: [` + strings.Join(kids, ",") + `] },
  { id: "after", type: "card", children: [ { id: "pay", type: "button", label: "Pay now" } ] } ] } });`
}

// RFC IR §4.3: a gallery's tiles share one shape; one opens large over the
// page, the person steps through by button and key, and the page keeps what
// they look at across a redraw. None of it is an event.
func TestShell_AGalleryEnlargesAndStepsThroughItsPictures(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, `"use strict";`+galleryTree(1, "a", "m", "c"))
	ctx, c := p.ctx, p.c
	waitFor(ctx, t, c, `!!document.querySelector('[data-fl-id="m"] .fl-moving-button:not([hidden])')`)

	var drawn map[string]string
	c.evalInto(ctx, t, `(() => {
	  const g = document.querySelector('[data-fl-id="g"]'), box = (s) => { const r = g.querySelector(s).getBoundingClientRect(); return (r.width / r.height).toFixed(2); };
	  return {
	    tiles: [...g.querySelectorAll(".fl-gallery-open")].map((b) => b.getAttribute("aria-label")).join(","),
	    columns: String(getComputedStyle(g.firstChild).gridTemplateColumns.split(" ").length),
	    label: g.firstChild.getAttribute("aria-label"),
	    svg: box('[data-fl-id="a"] svg'), moving: box('[data-fl-id="m"] .fl-moving canvas'),
	    viewer: String(g.querySelector(".fl-gallery-viewer").hidden),
	  };
	})()`, &drawn)
	want := map[string]string{"tiles": "Enlarge Picture a,Enlarge Picture m,Enlarge Picture c", "columns": "2", "label": "Trip", "svg": "1.33", "moving": "1.33", "viewer": "true"}
	if !reflect.DeepEqual(drawn, want) {
		t.Errorf("drawn = %v, want %v", drawn, want)
	}

	// what is on show: the picture, its place, and where the focus is.
	shows := func(when, want string) {
		t.Helper()
		waitFor(ctx, t, c, `!!document.querySelector(".fl-gallery-viewer")`)
		var got string
		c.evalInto(ctx, t, `(() => { const v = document.querySelector(".fl-gallery-viewer"); if (v.hidden) return "closed";
		  return v.querySelector("figcaption").textContent + ", " + v.querySelector(".fl-gallery-at").firstChild.textContent; })()`, &got)
		if got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	// The moving picture's own button pauses it, and enlarges nothing.
	p.click("the pause button in a tile", `[data-fl-id="m"] .fl-moving-button`, 0)
	shows("after the pause button", "closed")

	p.click("a tile", `.fl-gallery-tile:nth-child(1) .fl-gallery-open`, 0)
	shows("a tile", "About a, 1 of 3")
	waitFor(ctx, t, c, `document.querySelector(".fl-gallery-viewer").contains(document.activeElement)`)
	p.key("ArrowRight", 39, "", 0)
	shows("ArrowRight", "About m, 2 of 3")
	waitFor(ctx, t, c, `!!document.querySelector(".fl-gallery-stage .fl-moving-button:not([hidden])")`)

	// Nothing that follows the gallery is drawn over it, nor takes a click.
	var over string
	c.evalInto(ctx, t, `(() => { const r = document.querySelector('[data-fl-id="pay"]').getBoundingClientRect();
	  return String(!!document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2).closest(".fl-gallery-viewer")); })()`, &over)
	if over != "true" {
		t.Error("the button after the gallery is over the enlarged picture")
	}

	// A redraw keeps it open, its moving picture still in hand.
	c.eval(ctx, t, galleryTree(2, "a", "m", "c", "d"))
	waitFor(ctx, t, c, `document.querySelectorAll(".fl-gallery-tile").length === 4 && !document.documentElement.dataset.flMotion`)
	shows("after a redraw", "About m, 2 of 4")
	p.click("the enlarged picture's pause button", `.fl-gallery-stage .fl-moving-button`, 0)
	waitFor(ctx, t, c, `document.querySelector(".fl-gallery-stage .fl-moving-button").getAttribute("aria-label") === "Play animation"`)

	// That button goes with the picture; the keys still work, from there and
	// after a click on nothing.
	p.key("ArrowRight", 39, "", 0)
	shows("a step off the paused picture", "About c, 3 of 4")
	c.eval(ctx, t, `document.activeElement.blur()`)
	p.key("ArrowLeft", 37, "", 0)
	shows("a key with the focus nowhere", "About m, 2 of 4")
	p.click("next", `.fl-gallery-step:last-child`, 0)
	p.click("next", `.fl-gallery-step:last-child`, 0)
	shows("two steps on", "About d, 4 of 4")
	p.key("ArrowRight", 39, "", 0)
	shows("past the last", "About a, 1 of 4")
	p.key("ArrowLeft", 37, "", 0)
	shows("back", "About d, 4 of 4")

	// Escape closes it; the focus is on the picture they stopped at.
	p.key("Escape", 27, "", 0)
	shows("Escape", "closed")
	var focus string
	c.evalInto(ctx, t, `document.activeElement.getAttribute("aria-label") || ""`, &focus)
	if focus != "Enlarge Picture d" {
		t.Errorf("after Escape the focus is on %q", focus)
	}

	// A picture the agent takes away closes with it.
	p.key("Enter", 13, "\r", 0)
	shows("Enter on a tile", "About d, 4 of 4")
	c.eval(ctx, t, galleryTree(3, "a"))
	waitFor(ctx, t, c, `document.querySelectorAll(".fl-gallery-tile").length === 1`)
	shows("its picture removed", "closed")
	p.none("a gallery")
}
