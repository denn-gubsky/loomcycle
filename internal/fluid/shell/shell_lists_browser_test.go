package shell

import (
	"reflect"
	"testing"
)

// listsTree draws a list (its items bound, a placeholder in the tree), a
// multi-select table that does not sort, a single-select one, a rating
// with halves, a whole rating and a stepper.
const listsTree = `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "inbox", type: "list", label: "Inbox", from: { items: "/inbox" }, on: { action: { event: "act" } },
    items: [ { key: "loading", title: "Loading" } ] },
  { id: "many", type: "table", columns: [ { key: "id", label: "Id" }, { key: "n", label: "N" } ], row_key: "id",
    selectable: "multi", sortable: false, sort: { key: "n", dir: "desc" }, on: { select: { event: "picks" } },
    rows: [ { id: "a", n: 1 }, { id: "b", n: 2 }, { n: 3 } ] },
  { id: "one", type: "table", columns: [ { key: "id", label: "Id" } ], row_key: "id", selectable: "single",
    on: { select: { event: "pick" } }, rows: [ { id: 7 }, { id: "x" } ] },
  { id: "stars", type: "rating", label: "How was it?", max: 4, allow_half: true, on: { change: { event: "rate" } } },
  { id: "whole", type: "rating", value: 2, on: { change: { event: "rate_whole" } } },
  { id: "flow", type: "stepper", label: "Checkout", steps: [ "Cart", "Pay", "Done" ], current: 1 } ] } });
window.__emit("data", { rev: 1, values: { inbox: [
  { key: "m1", title: "Invoice 12", subtitle: "From Ann", badge: "new", actions: [ { name: "open", label: "Open" }, { name: "archive", label: "Archive", variant: "danger" } ] },
  { key: "bad key", title: "Left out", actions: [ { name: "open", label: "Open" } ] },
  { key: "m2", title: "Lunch?" },
  { key: "m1", title: "A second m1" } ] } });
`

// RFC HM Amendment 5, §A5.5 and §A5.6: a list draws the items the core
// would hold (a bound one's from the data model) and sends {key, action};
// a table sorts only where it may and sends the person's selection by row
// key; a rating sends a value on its grid; a stepper shows where the flow
// is, in the page's words.
func TestShell_ListsTablesRatingsAndSteppersSendWhatTheCoreTakes(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, listsTree)
	ctx, c := p.ctx, p.c
	waitFor(ctx, t, c, `document.querySelectorAll('[data-fl-id="inbox"] li').length === 2`)
	// No click lands while a revision's motion runs: the page may be
	// between its old and new screen.
	waitFor(ctx, t, c, `!document.documentElement.dataset.flMotion`)

	var drawn map[string]string
	c.evalInto(ctx, t, `(() => {
	  const q = (s) => document.querySelector(s), qa = (s) => [...document.querySelectorAll(s)];
	  return {
	    items: qa('[data-fl-id="inbox"] li').map((li) => li.querySelector(".fl-list-title").textContent).join(","),
	    actions: qa('[data-fl-id="inbox"] [data-fl-part="action"]').map((b) => b.dataset.flKey + ":" + (b.dataset.variant || "")).join(","),
	    badge: q('[data-fl-id="inbox"] .fl-badge').textContent,
	    headers: qa('[data-fl-id="many"] th button').length + ":" + qa('[data-fl-id="one"] th button').length,
	    sortLabel: q('[data-fl-id="one"] th button').getAttribute("aria-label"),
	    manyRows: qa('[data-fl-id="many"] tbody tr').map((tr) => tr.children[1].textContent + "=" + (tr.querySelector("input") ? tr.querySelector("input").type : "none")).join(","),
	    oneKeys: qa('[data-fl-id="one"] [data-fl-part="row"]').map((i) => i.type + ":" + i.dataset.flKey).join(","),
	    stars: qa('[data-fl-id="stars"] [data-fl-part="star"]').length + ":" + q('[data-fl-id="stars"] [data-fl-part="star"]').getAttribute("aria-label"),
	    whole: qa('[data-fl-id="whole"] .fl-star').map((s) => s.dataset.fill).join(","),
	    steps: qa('[data-fl-id="flow"] li').map((li) => li.dataset.state + ":" + li.textContent).join(","),
	    status: q('[data-fl-id="flow"] .fl-stepper-status').textContent,
	    current: q('[data-fl-id="flow"] [aria-current="step"]').textContent,
	  };
	})()`, &drawn)
	want := map[string]string{
		"items":     "Invoice 12,Lunch?",
		"actions":   `["m1","open"]:,["m1","archive"]:danger`,
		"badge":     "new",
		"headers":   "0:1",
		"sortLabel": "Sort by Id",
		// Sorted by n descending; the row without a key has no control.
		"manyRows": "=none,b=checkbox,a=checkbox",
		"oneKeys":  `radio:7,radio:"x"`,
		"stars":    "8:0.5 of 4",
		"whole":    "full,full,none,none,none",
		"steps":    "done:✓Cart,current:2Pay,todo:3Done",
		"status":   "Step 2 of 3",
		"current":  "2Pay",
	}
	if !reflect.DeepEqual(drawn, want) {
		t.Errorf("drawn = %v\nwant    %v", drawn, want)
	}

	// An item's action sends its key and the action's name.
	p.click("Archive", `[data-fl-id="inbox"] [data-fl-key='["m1","archive"]']`, 0)
	p.expect("a list action", map[string]any{"node": "inbox", "name": "act", "value": map[string]any{"key": "m1", "action": "archive"}})

	// A multi-select sends every selected key, in the rows' order; the
	// page's sort (here the tree's, by n descending) does not reorder it.
	p.click("row b", `[data-fl-id="many"] [data-fl-key='"b"']`, 0)
	p.expect("select b", map[string]any{"node": "many", "name": "picks", "value": []any{"b"}})
	p.click("row a", `[data-fl-id="many"] [data-fl-key='"a"']`, 0)
	p.expect("select a too", map[string]any{"node": "many", "name": "picks", "value": []any{"a", "b"}})
	p.click("row b again", `[data-fl-id="many"] [data-fl-key='"b"']`, 0)
	p.expect("unselect b", map[string]any{"node": "many", "name": "picks", "value": []any{"a"}})
	// A single select sends the row's key as the row holds it.
	p.click("row 7", `[data-fl-id="one"] [data-fl-key="7"]`, 0)
	p.expect("select 7", map[string]any{"node": "one", "name": "pick", "value": float64(7)})

	// A half star; the same value again clears the rating; the arrow keys
	// move by the rating's step.
	p.click("star 2's first half", `[data-fl-id="stars"] [data-fl-key="1.5"]`, 0)
	p.expect("a half rating", map[string]any{"node": "stars", "name": "rate", "value": 1.5})
	p.key("ArrowRight", 39, "", 0)
	p.expect("ArrowRight", map[string]any{"node": "stars", "name": "rate", "value": float64(2)})
	p.key("End", 35, "", 0)
	p.expect("End", map[string]any{"node": "stars", "name": "rate", "value": float64(4)})
	p.click("the whole rating's second star", `[data-fl-id="whole"] [data-fl-key="2"]`, 0)
	p.expect("the held value again clears it", map[string]any{"node": "whole", "name": "rate_whole", "value": float64(0)})
	var fills string
	c.evalInto(ctx, t, `[...document.querySelectorAll('[data-fl-id="stars"] .fl-star')].map((s) => s.dataset.fill).join(",")`, &fills)
	if fills != "full,full,full,full" {
		t.Errorf("after End the stars are %s", fills)
	}

	// The data model moves on: a new item comes and a gone one goes, with
	// no event.
	c.eval(ctx, t, `window.__emit("data", { rev: 2, values: { inbox: [ { key: "m2", title: "Lunch?" }, { key: "m3", title: "New" } ] } })`)
	waitFor(ctx, t, c, `[...document.querySelectorAll('[data-fl-id="inbox"] .fl-list-title')].map((e) => e.textContent).join() === "Lunch?,New"`)
	p.none("a data frame")

	// The shell's own words follow the page's locale.
	c.eval(ctx, t, `Object.defineProperty(navigator, "languages", { get: () => ["ru-RU"] })`)
	c.eval(ctx, t, `window.__emit("snapshot", { fluid: 1, rev: 2, closed: false, tree: { id: "s", type: "screen", children: [
	  { id: "stars", type: "rating", max: 4, on: { change: { event: "rate" } } },
	  { id: "flow", type: "stepper", steps: [ "Cart", "Pay", "Done" ], current: 2 } ] } })`)
	waitFor(ctx, t, c, `!document.querySelector('[data-fl-id="inbox"]')`)
	var ru map[string]string
	c.evalInto(ctx, t, `({ status: document.querySelector('[data-fl-id="flow"] .fl-stepper-status').textContent,
	  star: document.querySelector('[data-fl-id="stars"] [data-fl-part="star"]').getAttribute("aria-label") })`, &ru)
	if want := map[string]string{"status": "Шаг 3 из 3", "star": "1 из 4"}; !reflect.DeepEqual(ru, want) {
		t.Errorf("in ru: %v, want %v", ru, want)
	}
}
