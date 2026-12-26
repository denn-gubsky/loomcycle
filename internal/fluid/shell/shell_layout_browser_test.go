package shell

import (
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// layoutTree draws a tabs, a section, a dialog (closed), a divider and a
// spacer. The tabs send their switch; the dialog its dismiss.
func layoutTree(rev int, selected int, dialogOpen bool, note string) string {
	open := "false"
	if dialogOpen {
		open = "true"
	}
	return `window.__emit("snapshot", { fluid: 1, rev: ` + strconv.Itoa(rev) + `, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "views", type: "tabs", label: "Views", selected: ` + strconv.Itoa(selected) + `, on: { change: { event: "tab" } }, children: [
    { id: "list", type: "text", label: "List", text: "the list ` + note + `" },
    { id: "map", type: "text", label: "Map", text: "the map" },
    { id: "chart", type: "text", label: "Chart", text: "the chart" } ] },
  { id: "more", type: "section", title: "More", children: [ { id: "x", type: "text", text: "folded text" } ] },
  { id: "line", type: "divider", spacing: 3 },
  { id: "gap", type: "spacer", size: 2 },
  { id: "d", type: "dialog", title: "Sure?", open: ` + open + `, on: { dismiss: { event: "closed" } }, children: [
    { id: "why", type: "text_input", label: "Why" },
    { id: "ok", type: "button", label: "OK" } ] } ] } });`
}

// RFC HM Amendment 5, §A5.4: the layout nodes draw in the page, keep what
// the person did across redraws while the stored prop is unchanged, are
// reached by the keyboard, and a dialog is the page's own: inside it, with
// the focus held while it is open and given back when it closes.
func TestShell_LayoutDrawsKeepsThePersonsStateAndHoldsADialogsFocus(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, `"use strict";`+layoutTree(1, 0, false, ""))
	ctx, c := p.ctx, p.c
	waitFor(ctx, t, c, `!!document.querySelector('[data-fl-id="views"] [role="tab"]')`)

	var drawn map[string]string
	c.evalInto(ctx, t, `(() => {
	  const q = (s) => document.querySelector(s);
	  const tabs = [...document.querySelectorAll('[data-fl-id="views"] [role="tab"]')];
	  const panels = [...document.querySelectorAll('[data-fl-id="views"] [role="tabpanel"]')];
	  return {
	    tabs: tabs.map((b) => b.textContent + ":" + b.getAttribute("aria-selected") + ":" + b.tabIndex).join(","),
	    panels: panels.map((p) => String(p.hidden)).join(","),
	    labelled: String(panels[1].getAttribute("aria-labelledby") === tabs[1].id && tabs[1].getAttribute("aria-controls") === panels[1].id),
	    tablist: q('[data-fl-id="views"] [role="tablist"]').getAttribute("aria-label"),
	    section: q('[data-fl-id="more"]').tagName + ":" + q('[data-fl-id="more"]').open + ":" + q('[data-fl-id="more"] summary').textContent,
	    divider: q('[data-fl-id="line"]').tagName + ":" + getComputedStyle(q('[data-fl-id="line"]')).marginTop,
	    spacer: getComputedStyle(q('[data-fl-id="gap"]')).height,
	    dialog: q('[data-fl-id="d"]').tagName + ":" + q('[data-fl-id="d"]').hidden + ":" + document.querySelectorAll("dialog").length,
	  };
	})()`, &drawn)
	want := map[string]string{
		"tabs": "List:true:0,Map:false:-1,Chart:false:-1", "panels": "false,true,true", "labelled": "true", "tablist": "Views",
		"section": "DETAILS:false:More", "divider": "HR:12px", "spacer": "8px", "dialog": "DIV:true:0",
	}
	if !reflect.DeepEqual(drawn, want) {
		t.Errorf("drawn = %v, want %v", drawn, want)
	}

	// A click on a tab shows its panel at once and sends its index.
	p.click("the Map tab", `[data-fl-id="views"] [role="tab"]:nth-child(2)`, 0)
	p.expect("a tab switch", map[string]any{"node": "views", "name": "tab", "value": float64(1)})
	// The arrow keys move the pick with the focus (the ARIA tabs pattern),
	// wrapping; End and Home go to the ends.
	p.key("ArrowRight", 39, "", 0)
	p.expect("ArrowRight", map[string]any{"node": "views", "name": "tab", "value": float64(2)})
	p.key("ArrowRight", 39, "", 0)
	p.expect("ArrowRight wraps", map[string]any{"node": "views", "name": "tab", "value": float64(0)})
	p.key("End", 35, "", 0)
	p.expect("End", map[string]any{"node": "views", "name": "tab", "value": float64(2)})
	var focused string
	c.evalInto(ctx, t, `document.activeElement.textContent + ":" + document.activeElement.getAttribute("aria-selected")`, &focused)
	if focused != "Chart:true" {
		t.Errorf("after End the focus is on %q, want Chart:true", focused)
	}

	// The section folds open by its summary, with no event.
	p.click("the section's summary", `[data-fl-id="more"] summary`, 0)
	p.none("a section's fold")
	waitFor(ctx, t, c, `document.querySelector('[data-fl-id="more"]').open`)

	// A redraw that leaves the stored props as they were keeps what the
	// person did: the tab they chose, the section they opened.
	c.eval(ctx, t, layoutTree(2, 0, false, "again"))
	waitFor(ctx, t, c, `document.querySelector('[data-fl-id="list"]').textContent.includes("again")`)
	var kept string
	c.evalInto(ctx, t, `document.querySelector('[data-fl-id="views"] [aria-selected="true"]').textContent + ":" + document.querySelector('[data-fl-id="more"]').open`, &kept)
	if kept != "Chart:true" {
		t.Errorf("after a redraw with the same stored props: %q, want Chart:true", kept)
	}
	// A new stored selected is the agent's word, and is drawn.
	c.eval(ctx, t, layoutTree(3, 1, false, "again"))
	waitFor(ctx, t, c, `document.querySelector('[data-fl-id="views"] [aria-selected="true"]').textContent === "Map"`)

	// The agent opens the dialog: drawn inside the page with a margin on
	// every side, the focus moved into it, and the close button labelled
	// in the page's language.
	c.eval(ctx, t, `document.querySelector('[data-fl-id="more"] summary').focus()`)
	c.eval(ctx, t, layoutTree(4, 1, true, "again"))
	waitFor(ctx, t, c, `document.activeElement === document.querySelector('[data-fl-id="why"] input')`)
	// Hit tests read the page again once the view transition is over.
	waitFor(ctx, t, c, `!document.documentElement.dataset.flMotion`)
	var dlg map[string]string
	c.evalInto(ctx, t, `(() => {
	  const d = document.querySelector('[data-fl-id="d"]'), panel = d.querySelector('[role="dialog"]');
	  const r = panel.getBoundingClientRect(), vw = document.documentElement.clientWidth, vh = window.innerHeight;
	  return {
	    modal: panel.getAttribute("aria-modal"), title: document.getElementById(panel.getAttribute("aria-labelledby")).textContent,
	    close: d.querySelector('[data-fl-part="close"]').getAttribute("aria-label"),
	    inset: String(r.left >= 16 && r.top >= 16 && vw - r.right >= 16 && vh - r.bottom >= 16),
	    backdrop: getComputedStyle(d).backgroundColor,
	    covered: String(document.elementFromPoint(5, 5) === d),
	  };
	})()`, &dlg)
	wantDlg := map[string]string{"modal": "true", "title": "Sure?", "close": "Close", "inset": "true", "backdrop": "rgba(0, 0, 0, 0.35)", "covered": "true"}
	if !reflect.DeepEqual(dlg, wantDlg) {
		t.Errorf("open dialog = %v, want %v", dlg, wantDlg)
	}
	// Tab cycles within the dialog: input, OK, close, and back to input.
	// The page moves the focus to a button itself: Safari's own Tab passes
	// over buttons, and would leave the dialog.
	c.eval(ctx, t, `window.__tabs = []; window.addEventListener("keydown", (e) => { if (e.key === "Tab") window.__tabs.push(e.defaultPrevented); })`)
	for i, want := range []string{"OK", "close", "why"} {
		p.key("Tab", 9, "", 0)
		var at string
		c.evalInto(ctx, t, `(() => { const a = document.activeElement; return a.dataset.flPart || (a.closest("[data-fl-id]") || {}).dataset.flId || ""; })()`, &at)
		if (want == "OK" && at != "ok") || (want == "close" && at != "close") || (want == "why" && at != "why") {
			t.Errorf("Tab %d: focus on %q, want %s", i, at, want)
		}
	}
	var moved string
	c.evalInto(ctx, t, `window.__tabs.join()`, &moved)
	if moved != "true,true,false" {
		t.Errorf("the page moved the focus itself: %s, want to the two buttons", moved)
	}
	// Escape closes it at once, sends dismiss with no value, and gives the
	// focus back to where it was.
	p.key("Escape", 27, "", 0)
	p.expect("Escape on a dialog", map[string]any{"node": "d", "name": "closed"})
	var after string
	c.evalInto(ctx, t, `document.querySelector('[data-fl-id="d"]').hidden + ":" + (document.activeElement === document.querySelector('[data-fl-id="more"] summary'))`, &after)
	if after != "true:true" {
		t.Errorf("after Escape: hidden:focus-back = %q, want true:true", after)
	}
	// A redraw with the stored open still true does not open it again: the
	// person closed it, and the core will store the close.
	c.eval(ctx, t, layoutTree(5, 1, true, "later"))
	waitFor(ctx, t, c, `document.querySelector('[data-fl-id="list"]').textContent.includes("later")`)
	var reopened bool
	c.evalInto(ctx, t, `!document.querySelector('[data-fl-id="d"]').hidden`, &reopened)
	if reopened {
		t.Error("a redraw with an unchanged stored open opened the dialog the person closed")
	}

	// The core's close, then the agent's open again, reaching the page
	// together (one view transition draws only the newer): the dialog is
	// drawn open, and its close button closes it, in Ukrainian where the
	// page speaks it.
	c.eval(ctx, t, `Object.defineProperty(navigator, "languages", { get: () => ["uk-UA"] })`)
	c.eval(ctx, t, layoutTree(6, 1, false, "later"))
	c.eval(ctx, t, layoutTree(7, 1, true, "later"))
	waitFor(ctx, t, c, `!document.querySelector('[data-fl-id="d"]').hidden`)
	var uk string
	c.evalInto(ctx, t, `document.querySelector('[data-fl-id="d"] [data-fl-part="close"]').getAttribute("aria-label")`, &uk)
	if uk != "Закрити" {
		t.Errorf("the close button in uk reads %q, want Закрити", uk)
	}
	p.click("the dialog's close", `[data-fl-id="d"] [data-fl-part="close"]`, 0)
	p.expect("the close button", map[string]any{"node": "d", "name": "closed"})

	// Light and dark: the panel is the page's own background either way;
	// reduced motion takes its entrance away.
	var looks map[string]string
	c.evalInto(ctx, t, `(() => {
	  const de = document.documentElement, d = document.querySelector('[data-fl-id="d"]');
	  d.hidden = false;
	  const panel = d.firstChild, out = {};
	  for (const theme of ["light", "dark"]) {
	    de.dataset.theme = theme;
	    out[theme] = String(getComputedStyle(panel).backgroundColor === getComputedStyle(document.body).backgroundColor);
	    out[theme + "-bg"] = getComputedStyle(document.body).backgroundColor;
	  }
	  out.motion = getComputedStyle(panel).animationName;
	  de.dataset.motion = "reduce";
	  out.reduced = getComputedStyle(panel).animationName;
	  d.hidden = true;
	  return out;
	})()`, &looks)
	if looks["light"] != "true" || looks["dark"] != "true" || looks["light-bg"] == looks["dark-bg"] || looks["motion"] != "fl-dialog-in" || looks["reduced"] != "none" {
		t.Errorf("looks = %v", looks)
	}
}

// A dialog is the page's: the shell never asks the browser for a prompt
// of its own, nor puts anything in the browser's top layer, where it could
// pass for one.
func TestPage_DrawsDialogsInsideThePage(t *testing.T) {
	js, _, ok := Asset("/shell.js")
	if !ok {
		t.Fatal("no shell.js")
	}
	for _, re := range []string{`\balert\(`, `\bconfirm\(`, `\bprompt\(`, `showModal`, `showPopover`, `createElement\("dialog"\)`, `requestFullscreen`} {
		if regexp.MustCompile(re).Match(js) {
			t.Errorf("shell.js uses %s", re)
		}
	}
}

// A player may take away the control that has the focus (it lays its
// controls out by itself). The browser then puts the focus on nothing, and
// the next Tab goes on from the player, not from the dialog's start.
func TestShell_TabGoesOnFromAPlayerThatLostTheFocus(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "d", type: "dialog", title: "D", open: true, children: [
    { id: "why", type: "text_input", label: "Why" },
    { id: "before", type: "button", text: "Before", on: { press: { event: "before" } } },
    { id: "v", type: "video", label: "V", src: { media: "`+harnessClip+`" } },
    { id: "ok", type: "button", text: "OK", on: { press: { event: "ok" } } } ] } ] } });`)
	waitFor(p.ctx, t, p.c, `!!document.querySelector("video") && document.activeElement.closest('[data-fl-id="why"]') !== null`)
	for _, dir := range []struct {
		name      string
		modifiers int
		want      string
	}{{"Tab", 0, "ok"}, {"Shift+Tab", 8, "before"}} {
		p.c.eval(p.ctx, t, `document.querySelector('[data-fl-id="before"]').focus()`)
		p.key("Tab", 9, "", 0)
		waitFor(p.ctx, t, p.c, `document.activeElement.tagName === "VIDEO"`)
		p.c.eval(p.ctx, t, `document.querySelector("video").controls = false`)
		waitFor(p.ctx, t, p.c, `document.activeElement === document.body`)
		p.c.eval(p.ctx, t, `document.querySelector("video").controls = true`)
		p.key("Tab", 9, "", dir.modifiers)
		var at string
		p.c.evalInto(p.ctx, t, `(() => { const n = document.activeElement.closest("[data-fl-id]"); return n ? n.dataset.flId : "none"; })()`, &at)
		if at != dir.want {
			t.Errorf("%s after the player lost the focus went to %q, want %q", dir.name, at, dir.want)
		}
	}
}

// Tab in an open dialog stops where the browser's own would: once in a
// group of radio buttons, at the picked tab only, and in a clip's player,
// which the page cannot step over.
func TestShell_TabInADialogStopsWhereTheBrowserWould(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a browser")
	}
	p := openInputsPage(t, `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "d", type: "dialog", title: "D", open: true, children: [
    { id: "why", type: "text_input", label: "Why" },
    { id: "pick", type: "choices", label: "Pick", display: "list", options: [ { value: "a", label: "A" }, { value: "b", label: "B" }, { value: "c", label: "C" } ] },
    { id: "views", type: "tabs", label: "Views", selected: 0, children: [ { id: "one", type: "text", label: "One", text: "1" }, { id: "two", type: "text", label: "Two", text: "2" } ] },
    { id: "v", type: "video", label: "V", src: { media: "`+harnessClip+`" } },
    { id: "ok", type: "button", text: "OK", on: { press: { event: "ok" } } } ] } ] } });`)
	waitFor(p.ctx, t, p.c, `!!document.querySelector("video") && document.activeElement.closest('[data-fl-id="why"]') !== null`)
	var order []string
	for range 24 {
		p.key("Tab", 9, "", 0)
		var at string
		p.c.evalInto(p.ctx, t, `(() => { const a = document.activeElement, n = a.closest("[data-fl-id]"); return (n ? n.dataset.flId : "none"); })()`, &at)
		// The player can take away its focused control, which leaves the
		// focus on nothing until the next Tab
		// (TestShell_TabGoesOnFromAPlayerThatLostTheFocus).
		if at == "none" && len(order) > 0 && order[len(order)-1] == "v" {
			continue
		}
		if len(order) == 0 || order[len(order)-1] != at {
			order = append(order, at)
		}
		if at == "ok" || at == "none" {
			break
		}
	}
	if got := strings.Join(order, " "); got != "pick views v ok" {
		t.Errorf("Tab stops at %s", got)
	}
}
