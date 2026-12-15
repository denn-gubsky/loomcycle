package shell

import (
	"encoding/base64"
	"os"
	"strconv"
	"strings"
	"testing"
)

// onePixelPNG is the tile the harness serves for every ./_fluid/tiles/ path.
var onePixelPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")

// RFC HR P7 in a real browser: the shell draws a map from the surface's data
// model. Its tiles come from the page's own origin and load under the page's
// policy; a marker keeps its element by id and glides to a new place (at
// once under reduced motion); a trail is a line through a feed's appended
// points; the person pans and zooms on the page only, and a data frame does
// not take the view back. Values only ever become positions or text.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_DrawsMapsFromLiveData(t *testing.T) {
	runMapHarness(t, false)
}

func TestShell_ReducedMotionMovesMarkersAtOnce(t *testing.T) {
	runMapHarness(t, true)
}

func runMapHarness(t *testing.T, reduce bool) {
	t.Helper()
	// The glide is checked by sampling a marker mid-move, a wall-clock bound a
	// loaded runner can miss: under LOOMCYCLE_TEST_SKIP_TIMING=1 (pull-request
	// CI) only where it lands is checked, and the nightly run checks the glide.
	skip := os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1"
	js := strings.Replace(mapCheckJS, "const reduce =", "const skipTiming = "+strconv.FormatBool(skip)+";\n  const reduce =", 1)
	res, _ := servePage(t, js, reduce)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const mapCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const reduce = location.search.indexOf("motion=reduce") >= 0;
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const evil = '<img src=x onerror="window.__pwned=1"><script>window.__pwned=2</script>';
  const at = (i) => new Date(Date.parse("2026-12-09T10:00:00Z") + i * 60000).toISOString();
  const xy = (el) => { const m = /translate\(([-\d.]+)px, ([-\d.]+)px\)/.exec(el.style.transform); return m ? [Number(m[1]), Number(m[2])] : null; };
  const marker = (map, id) => q(map).querySelector('.fl-map-marker[data-marker-id="' + id + '"]');

  const tree = { id: "s", type: "screen", children: [
    { id: "m", type: "map", label: "Buses", center: { lat: 50.45, lon: 30.52 }, zoom: 5, from: { markers: "/buses" }, trail: "/track" },
    { id: "f", type: "map", markers: [{ id: "w", lat: 51.5, lon: -0.12, label: "London" }, { id: "e", lat: 50.45, lon: 30.52, label: "Kyiv" }] },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  const buses = [
    { id: "b1", lat: 50.45, lon: 30.52, label: evil, tone: "good" },
    { id: "b2", lat: 50.40, lon: 30.60, label: "Bus 2", tone: "nope" },
    { id: "bad", lat: "north", lon: 30 },
    { id: "b1", lat: 0, lon: 0, label: "the same id again" },
  ];
  const track = [0, 1, 2].map((i) => ({ t: at(i), v: { lat: 50.40 + i * 0.02, lon: 30.50 + i * 0.02 } }));
  window.__emit("data", { rev: 1, values: { buses, track } });
  await window.__settled("s");
  // The tiles come by fetch (./_fluid/map, then the pictures): wait for one.
  const tileIn = () => [...q("m").querySelectorAll(".fl-map-tile")].some((i) => i.complete && i.naturalWidth === 1);
  for (const end = Date.now() + 5000; !tileIn() && Date.now() < end;) await sleep(20);

  // Markers: one per placeable id, a label as text, a tone only from the list.
  check(q("m").querySelectorAll(".fl-map-marker").length === 2, "the map draws its two placeable markers, got " + q("m").querySelectorAll(".fl-map-marker").length);
  const b1 = marker("m", "b1");
  check(b1 && b1.textContent === evil, "a marker's label is text");
  check(b1 && b1.dataset.tone === "good" && !marker("m", "b2").dataset.tone, "a tone is kept only from the list");
  check(window.__pwned === undefined && !document.querySelector("#fluid-root script") &&
    [...document.querySelectorAll("#fluid-root img")].every((i) => i.classList.contains("fl-map-tile")), "a value's markup made an element");
  const view = q("m").querySelector(".fl-map-view");
  const W = view.clientWidth, H = view.clientHeight;
  const p1 = xy(b1);
  check(p1 && Math.abs(p1[0] - W / 2) < 1 && Math.abs(p1[1] - H / 2) < 1, "a marker at the center sits in the middle, got " + JSON.stringify(p1) + " of " + W + "x" + H);
  check(/Buses/.test(view.getAttribute("aria-label")) && /Bus 2/.test(view.getAttribute("aria-label")), "the view tells a screen reader its markers, got " + view.getAttribute("aria-label"));

  // Tiles: from the page's own origin, at the tree's zoom, loaded under the
  // page's policy, with the operator's attribution.
  const tiles = () => [...q("m").querySelectorAll(".fl-map-tile")];
  check(tiles().length > 0 && tiles().every((i) => /\/_fluid\/tiles\/5\/\d+\/\d+$/.test(i.src) && new URL(i.src).origin === location.origin),
    "tiles come from ./_fluid/tiles at zoom 5, got " + tiles().map((i) => i.src).slice(0, 2).join(" "));
  check(tiles().some((i) => i.complete && i.naturalWidth === 1), "a tile loaded under the page's policy");
  check(q("m").dataset.tiles === "on" && q("m").querySelector(".fl-map-attr").textContent === "© Test tiles", "the attribution is shown");

  // The trail runs through a feed's appended points.
  const d = q("m").querySelector(".fl-map-trail path").getAttribute("d");
  check((d.match(/[ML]/g) || []).length === 3, "the trail runs through its three points, got " + d);

  // A map without a center fits its markers in its box.
  const fv = q("f").querySelector(".fl-map-view");
  for (const id of ["w", "e"]) {
    const p = xy(marker("f", id));
    check(p && p[0] >= 0 && p[0] <= fv.clientWidth && p[1] >= 0 && p[1] <= fv.clientHeight, "the fitted map holds marker " + id + ", got " + JSON.stringify(p));
  }

  // A marker that moves keeps its element and glides there; one gone goes.
  const before = new Map([...document.querySelectorAll("[data-fl-id]")].map((el) => [el.dataset.flId, el]));
  const moved = [{ id: "b1", lat: 50.47, lon: 30.56, label: "Bus 1", tone: "good" }];
  window.__emit("data", { rev: 2, values: { buses: moved, track } });
  const sync = xy(b1);
  await sleep(80);
  const mid = xy(b1);
  await sleep(800);
  const end = xy(b1);
  check(marker("m", "b1") === b1, "a marker keeps its element by id");
  check(!marker("m", "b2"), "a marker gone from the data is removed");
  check(end && (end[0] !== p1[0] || end[1] !== p1[1]), "the marker moved to its new place");
  if (reduce) check(sync && end && sync[0] === end[0] && sync[1] === end[1], "under reduced motion the marker lands at once, got " + JSON.stringify([sync, end]));
  else if (!skipTiming) check(mid && end && (mid[0] !== end[0] || mid[1] !== end[1]) && (mid[0] !== p1[0] || mid[1] !== p1[1]), "the marker glides, got " + JSON.stringify([p1, mid, end]));
  for (const [id, el] of before) check(q(id) === el, "node " + id + " was built again by a data frame");

  // The person zooms and pans, on the page only; the operator's max_zoom
  // bounds the zoom, and a data frame does not take the view back.
  const zin = q("m").querySelector(".fl-map-zoom button");
  zin.click();
  check(tiles().length > 0 && tiles().every((i) => /\/_fluid\/tiles\/6\//.test(i.src)), "zooming in asks tiles of zoom 6");
  zin.click();
  check(tiles().every((i) => /\/_fluid\/tiles\/6\//.test(i.src)), "the zoom stops at the operator's max_zoom");
  const z6 = xy(b1);
  view.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }));
  const panned = xy(b1);
  check(panned && Math.abs(panned[0] - (z6[0] - 64)) < 0.5 && panned[1] === z6[1], "an arrow pans the view, got " + JSON.stringify([z6, panned]));
  window.__emit("data", { rev: 3, values: { buses: moved, track } });
  check(JSON.stringify(xy(b1)) === JSON.stringify(panned) && tiles().every((i) => /\/_fluid\/tiles\/6\//.test(i.src)), "a data frame keeps the person's view");

  // A feed's stale status marks a map whose trail it writes.
  const fresh = new Date().toISOString(), old = new Date(Date.now() - 600000).toISOString();
  window.__emit("data", { rev: 4, values: { buses: moved, track, _feeds: {
    gps: { ok: false, at: fresh, last_ok: old, error: "x", into: ["/track"], stale_after_s: 60 } } } });
  await sleep(50);
  check(q("m").hasAttribute("data-fl-stale"), "a map whose trail a stale feed writes is marked");
  check(!q("f").hasAttribute("data-fl-stale"), "a map bound under no stale feed is not marked");
  check(window.__pwned === undefined, "a value's markup ran");

  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
