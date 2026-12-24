package shell

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RFC HM Amendment 4 in a real browser: the shell draws a surface's design
// from the core's resolved frame. It sets the tokens and component choices
// on the root and draws the theme the frame names (auto: the browser's
// scheme). A theme switch cross-fades the colours, except under reduced
// motion. A value that could load or break out of a declaration is never
// set. A custom component is told the theme and reads the page's tokens. A
// blend keeps the client's colours only where they stay readable. The
// frames are built by fluid.ResolveDesign, so the page draws what the core
// sends.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

// designFrame is the stream's design frame for a selection, at rev.
func designFrame(t *testing.T, sel fluid.DesignSelection, rev int) string {
	t.Helper()
	d, err := fluid.ResolveDesign(sel)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{"rev": rev, "theme": d.Theme, "set_by": d.SetBy, "blend_host": d.BlendHost, "resolved": d.Resolved})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestShell_DrawsADesignAndCrossFadesATheme(t *testing.T) {
	runDesignHarness(t, false)
}

func TestShell_ReducedMotionSwitchesAThemeAtOnce(t *testing.T) {
	runDesignHarness(t, true)
}

func runDesignHarness(t *testing.T, reduce bool) {
	t.Helper()
	frames, _ := json.Marshal(map[string]json.RawMessage{
		"paperLight": json.RawMessage(designFrame(t, fluid.DesignSelection{System: "paper", Theme: "light"}, 1)),
		"paperDark":  json.RawMessage(designFrame(t, fluid.DesignSelection{System: "paper", Theme: "dark"}, 2)),
		"slateAuto":  json.RawMessage(designFrame(t, fluid.DesignSelection{System: "slate"}, 3)),
		"bloom":      json.RawMessage(designFrame(t, fluid.DesignSelection{System: "bloom", Theme: "light"}, 4)),
		"loom":       json.RawMessage(designFrame(t, fluid.DesignSelection{System: "loom", Theme: "light"}, 5)),
	})
	res, events := servePage(t, strings.Replace(designCheckJS, "__FRAMES__", string(frames), 1), reduce)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
	// The custom component was told each theme, and its own document read
	// the page's colour.
	got := events()
	for _, want := range []string{`light|light|#fbf8f2`, `dark|dark|#1a1815`} {
		if !strings.Contains(got, want) {
			t.Errorf("the component was not told %q; it reported:\n%s", want, got)
		}
	}
}

const designCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const reduce = location.search.indexOf("motion=reduce") >= 0;
  const F = __FRAMES__;
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const css = (el, p) => getComputedStyle(el).getPropertyValue(p).trim();
  const docEl = document.documentElement;
  // auto and the page's own look follow the browser's scheme.
  const dark = matchMedia("(prefers-color-scheme: dark)").matches;
  const settle = reduce ? 50 : 450; // a design change's colour transitions

  const tree = { id: "s", type: "screen", children: [
    { id: "h", type: "heading", level: 1, text: "Title" },
    { id: "c", type: "card", title: "Card", children: [{ id: "t", type: "text", text: "Body" }] },
    { id: "go", type: "button", label: "Go", tone: "primary", on: { press: { event: "go" } } },
    { id: "tb", type: "table", columns: [{ key: "n", label: "N" }], rows: [{ n: 1 }, { n: 2 }, { n: 3 }] },
    { id: "ch", type: "chart", series: [{ points: [{ t: 1, v: 1 }, { t: 2, v: 5 }, { t: 3, v: 2 }, { t: 4, v: 4 }] }] },
    { id: "cmp", type: "x-look" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  await window.__settled("s");

  // No design: the page's own look, nothing set.
  check(!docEl.hasAttribute("data-fl-design"), "a page with no design is marked as having one");
  check(css(document.body, "background-color") === (dark ? "rgb(18, 21, 28)" : "rgb(255, 255, 255)"), "the page's own background = " + css(document.body, "background-color"));
  const ownSize = css(document.body, "font-size");

  // paper, light.
  window.__emit("design", F.paperLight);
  await sleep(settle);
  check(docEl.dataset.flDesign === "on" && docEl.dataset.theme === "light", "the design is not marked, or its scheme not set");
  check(css(document.body, "background-color") === "rgb(251, 248, 242)", "paper light background = " + css(document.body, "background-color"));
  check(css(document.body, "font-size") === "17px" && ownSize === "16px", "paper's base size = " + css(document.body, "font-size") + " (own " + ownSize + ")");
  check(/Source Serif 4/.test(css(document.body, "font-family")), "paper's body face = " + css(document.body, "font-family"));
  check(css(q("h"), "border-bottom-style") === "solid", "paper's heading rule is missing");
  check(css(q("c"), "background-color") === "rgba(0, 0, 0, 0)", "paper's outlined card is filled: " + css(q("c"), "background-color"));
  check(docEl.getAttribute("data-fl-button-variant") === "outline", "the button variant is not set");
  check(css(q("go"), "background-color") === "rgba(0, 0, 0, 0)" && css(q("go"), "color") === "rgb(138, 59, 18)", "paper's outline button = " + css(q("go"), "background-color") + " / " + css(q("go"), "color"));
  await sleep(1500); // the component's frame loads and is told the theme

  // A theme switch: a cross-fade, then the dark colours.
  window.__emit("design", F.paperDark);
  if (reduce) check(!docEl.hasAttribute("data-fl-theming"), "under reduced motion a theme switch cross-fades");
  else {
    check(docEl.dataset.flTheming === "on", "a theme switch does not cross-fade");
    // Text takes the body's fade: with one of its own Safari starts it late.
    const fades = (el) => getComputedStyle(el).transitionProperty.split(", ").includes("color");
    check(fades(document.body) && !fades(q("h")), "the text's colour fades on the body alone");
  }
  await sleep(reduce ? 50 : 600);
  check(!docEl.hasAttribute("data-fl-theming"), "the cross-fade did not end");
  check(docEl.dataset.theme === "dark" && css(document.body, "background-color") === "rgb(26, 24, 21)", "paper dark background = " + css(document.body, "background-color"));
  check(css(q("h"), "color") === "rgb(236, 230, 218)", "paper dark text = " + css(q("h"), "color"));

  // slate, auto: the browser asks for light; compact; zebra rows.
  window.__emit("design", F.slateAuto);
  await sleep(settle);
  check(docEl.dataset.theme === (dark ? "dark" : "light") && css(document.body, "background-color") === (dark ? "rgb(15, 23, 42)" : "rgb(247, 248, 250)"),
    "slate auto background = " + css(document.body, "background-color"));
  check(css(document.body, "font-size") === "14px", "slate's base size = " + css(document.body, "font-size"));
  check(docEl.dataset.flDensity === "compact" && css(q("go"), "min-height") === "34px", "slate's compact button = " + css(q("go"), "min-height"));
  const rows = q("tb").querySelectorAll("tbody tr");
  check(rows.length === 3 && css(rows[1], "background-color") === (dark ? "rgb(30, 41, 59)" : "rgb(255, 255, 255)") && css(rows[0], "background-color") === "rgba(0, 0, 0, 0)",
    "slate's zebra rows are not striped: " + css(rows[0], "background-color") + " / " + css(rows[1], "background-color"));
  check(!/C/.test(q("ch").querySelector(".fl-chart-line").getAttribute("d")), "slate's chart is curved");

  // bloom: pill buttons, a smooth chart line.
  window.__emit("design", F.bloom);
  await sleep(settle);
  check(css(q("go"), "border-top-left-radius") === "999px", "bloom's button is not a pill: " + css(q("go"), "border-top-left-radius"));
  check(/C/.test(q("ch").querySelector(".fl-chart-line").getAttribute("d")), "bloom's chart line is not smooth");
  check(docEl.dataset.flElevation === "raised" && css(q("c"), "box-shadow") !== "none", "bloom's card is not raised");

  // A frame whose values could load or break out is drawn without them.
  const evil = JSON.parse(JSON.stringify(F.loom));
  evil.resolved.themes.light.tokens.bg = "url(https://example.invalid/x.png)";
  evil.resolved.tokens["size-base"] = "20px;color:red";
  evil.resolved.tokens["bad name"] = "1px";
  evil.resolved.attrs.evil = "x y";
  evil.resolved.attrs["card-style"] = "flat\"]";
  window.__emit("design", evil);
  await sleep(reduce ? 50 : 500);
  check(docEl.style.getPropertyValue("--fl-bg") === "", "a background that loads was set: " + docEl.style.getPropertyValue("--fl-bg"));
  check(docEl.style.getPropertyValue("--fl-size-base") === "", "a size that breaks out was set");
  check(!docEl.hasAttribute("data-fl-evil") && !docEl.hasAttribute("data-fl-card-style"), "a bad attribute was set");
  check(docEl.style.getPropertyValue("--fl-fg") !== "", "the good tokens of the same frame were not set");

  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`

// Under blend_host the client's colours are drawn where they stay
// readable: a pair that falls below the floor is drawn in the design's own
// colours, and the page reports it on state. Fonts the client sends apply.
func TestShell_BlendKeepsOnlyReadableClientColours(t *testing.T) {
	frame := designFrame(t, fluid.DesignSelection{System: "paper", Theme: "light", BlendHost: true}, 1)
	res, _ := serveHarness(t, strings.Replace(blendCheckJS, "__FRAME__", frame, 1), false, true)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const blendCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const css = (el, p) => getComputedStyle(el).getPropertyValue(p).trim();
  const docEl = document.documentElement;
  let posted = null;
  const realFetch = window.fetch;
  window.fetch = (url, opt) => {
    if (String(url).indexOf("_fluid/state") >= 0) { try { posted = JSON.parse(opt.body); } catch (_) {} return Promise.resolve(new Response(null, { status: 202 })); }
    return realFetch(url, opt);
  };

  check(window.parent !== window, "the page is not framed");
  window.__emit("snapshot", { fluid: 1, rev: 1, tree: { id: "s", type: "screen", children: [{ id: "x", type: "text", text: "Hi" }] }, closed: false });
  window.__emit("data", { rev: 0, values: {} });
  // The client: white, black text, a grey muted that reads, a pink accent
  // that does not read on white, and a font.
  window.parent.postMessage({ harness: "context", context: { color_scheme: "light",
    tokens: { bg: "#ffffff", fg: "#000000", muted: "#666666", accent: "#ff00aa", "font-body": "Courier New, monospace" } } }, "*");
  await sleep(300);
  window.__emit("design", __FRAME__);
  await sleep(1600);

  // accent on bg failed: both go back to the design's (paper light).
  check(css(document.body, "background-color") === "rgb(251, 248, 242)", "the background = " + css(document.body, "background-color"));
  check(css(document.body, "color") === "rgb(0, 0, 0)", "the client's readable text colour was not kept: " + css(document.body, "color"));
  check(docEl.style.getPropertyValue("--fl-accent") === "#8a3b12", "the unreadable accent was drawn: " + docEl.style.getPropertyValue("--fl-accent"));
  check(docEl.style.getPropertyValue("--fl-muted") === "#666666", "the client's readable muted was not kept: " + docEl.style.getPropertyValue("--fl-muted"));
  check(/Courier New/.test(css(document.body, "font-family")), "the client's font was not kept: " + css(document.body, "font-family"));
  check(css(document.body, "font-size") === "17px", "the design's size was not applied under a blend");
  check(posted && posted.host && posted.host.theme === "light" && JSON.stringify(posted.host.blend_rejected) === '["accent/bg"]',
    "state did not report the theme drawn and the rejected pair: " + JSON.stringify(posted && posted.host));
  check(posted && posted.host && !("tokens" in posted.host), "state carries the client's tokens");

  await realFetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
