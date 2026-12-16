package shell

import "testing"

// RFC HR P5 in a real browser: the shell draws a chart and a table from the
// surface's data model. A data frame that appends slides the chart's lines
// in rather than redrawing them, a point is read by pointing at it or
// arrowing to it, and a table keeps its rows by row_key, flashing a row
// whose values changed and sliding a new one in; under reduced motion,
// nothing moves. Values only ever become geometry or text.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_DrawsChartsAndTablesFromLiveData(t *testing.T) {
	runChartHarness(t, false)
}

func TestShell_ReducedMotionDrawsChartsAndTablesAtOnce(t *testing.T) {
	runChartHarness(t, true)
}

func runChartHarness(t *testing.T, reduce bool) {
	t.Helper()
	res, _ := servePage(t, chartCheckJS, reduce)
	if res.Checks == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const chartCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const reduce = location.search.indexOf("motion=reduce") >= 0;
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const evil = '<img src=x onerror="window.__pwned=1"><script>window.__pwned=2</script>';
  const t0 = Date.parse("2026-12-09T10:00:00Z");
  const at = (i) => new Date(t0 + i * 60000).toISOString();
  const pts = (n, f) => Array.from({ length: n }, (_, i) => ({ t: at(i), v: f(i) }));

  const tree = { id: "s", type: "screen", children: [
    { id: "c", type: "chart", kind: "line", label: "Temps", x: { key: "t", type: "time" }, y: { key: "v", unit: "°C" },
      series: [{ label: "Kyiv", points: "/s/kyiv", tone: "accent" }, { label: "Lviv", points: "/s/lviv" }], window: 5 },
    { id: "bar", type: "chart", kind: "bar", x: { key: "team" }, y: { key: "goals" },
      series: [{ points: [{ team: "A", goals: 2 }, { team: "B", goals: 4 }] }] },
    { id: "sp", type: "chart", kind: "sparkline", series: [{ points: "/spark" }] },
    { id: "area", type: "chart", kind: "area", series: [{ points: "/nope" }] },
    { id: "tb", type: "table", label: "Board", row_key: "id", sort: { key: "score", dir: "desc" }, max_rows: 3,
      columns: [{ key: "name", label: "Name" }, { key: "score", label: "Score", format: { decimals: 1 } }, { key: "at", label: "At", format: { style: "time" } }],
      rows: [], from: { rows: "/rows" } },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  const rows1 = [
    { id: "a", name: "Alpha", score: 2.5, at: at(0) },
    { id: "b", name: evil, score: 10, at: at(1) },
  ];
  const values = { s: { kyiv: pts(3, (i) => 20 + i), lviv: pts(3, (i) => 15 - i).concat([{ t: at(3), v: evil }]) }, spark: [1, 4, 2, 8], rows: rows1 };
  window.__emit("data", { rev: 1, values });
  await window.__settled("s");

  // The line chart: one path per series, each through its points; a value
  // that is not a number is no point.
  const lines = () => [...q("c").querySelectorAll(".fl-chart-line")];
  const segs = (p) => (p.getAttribute("d").match(/[ML]/g) || []).length;
  check(lines().length === 2, "the chart draws its two series, got " + lines().length);
  check(lines().length === 2 && segs(lines()[0]) === 3 && segs(lines()[1]) === 3, "each line runs through its three numeric points");
  const keys = [...q("c").querySelectorAll(".fl-chart-legend .fl-chart-key")].map((k) => k.textContent);
  check(keys.join("|") === "Kyiv|Lviv", "the legend names the series, got " + keys.join("|"));
  check(/°C/.test(q("c").querySelector(".fl-chart-y-hi").textContent), "the y axis carries its unit, got " + q("c").querySelector(".fl-chart-y-hi").textContent);
  check(q("c").querySelector(".fl-chart-x span").textContent !== "", "the x axis names its first time");
  const label = q("c").querySelector(".fl-chart-plot").getAttribute("aria-label");
  check(/Temps/.test(label) && /Kyiv 22/.test(label), "the plot tells a screen reader each series' last value, got " + label);
  check(!document.querySelector("#fluid-root img, #fluid-root script"), "a markup value made an element");

  // The bar chart: a bar per category from the tree's own points.
  const bars = [...q("bar").querySelectorAll(".fl-chart-bar")];
  check(bars.length === 2, "the bar chart draws a bar per category, got " + bars.length);
  check(bars.length === 2 && Number(bars[1].getAttribute("height")) > Number(bars[0].getAttribute("height")), "a larger value is a taller bar");
  check(q("sp").dataset.kind === "sparkline" && q("sp").querySelectorAll(".fl-chart-line").length === 1, "the sparkline draws one line");
  check(q("area").querySelectorAll("path").length === 0, "a series whose pointer holds nothing draws nothing");

  // The table: sorted by the tree's sort, formatted by its columns, a
  // markup value shown as text.
  const cells = () => [...q("tb").querySelectorAll("tbody tr")].map((tr) => [...tr.children].map((td) => td.textContent));
  let got = cells();
  check(got.length === 2 && got[0][0] === evil && got[1][0] === "Alpha", "the table sorts by score, descending, got " + JSON.stringify(got));
  check(got.length === 2 && got[0][1] === "10.0" && got[1][1] === "2.5", "a column's format writes its numbers, got " + JSON.stringify(got));
  check(got.length === 2 && /^\d{2}:\d{2}/.test(got[1][2]), "a time column writes a time, got " + (got[1] || [])[2]);
  check(q("tb").querySelector("caption").textContent === "Board", "the table's label is its caption");
  const scoreTh = q("tb").querySelectorAll("th")[1];
  check(scoreTh.getAttribute("aria-sort") === "descending", "the sorted column says so");
  check(q("tb").querySelector("td[data-align='end']") !== null, "a number aligns to the end");

  // A data frame redraws in place: no element is built again.
  const before = new Map([...document.querySelectorAll("[data-fl-id]")].map((el) => [el.dataset.flId, el]));
  const rowA = [...q("tb").querySelectorAll("tbody tr")].find((tr) => tr.firstChild.textContent === "Alpha");
  const rowB = [...q("tb").querySelectorAll("tbody tr")].find((tr) => tr.firstChild.textContent === evil);

  // An append moves the x axis on: the lines slide in (not under reduced
  // motion), and the window keeps the last five points.
  const next = { s: { kyiv: pts(7, (i) => 20 + i), lviv: pts(4, (i) => 15 - i) }, spark: [1, 4, 2, 8, 3],
    rows: [{ id: "a", name: "Alpha", score: 3, at: at(0) }, rows1[1], { id: "c", name: "Gamma", score: 1, at: at(2) }] };
  window.__emit("data", { rev: 2, values: next });
  const move = q("c").querySelector(".fl-chart-lines").getAttribute("transform");
  if (reduce) check(!move, "under reduced motion the lines land at once, got " + move);
  else check(/^translate\((\d+(\.\d+)?) 0\)$/.test(move || "") && parseFloat(move.slice(10)) > 0, "an append slides the lines in from the right, got " + move);
  check(segs(lines()[0]) === 5, "the window keeps the last five points, got " + segs(lines()[0]));
  const rowA2 = [...q("tb").querySelectorAll("tbody tr")].find((tr) => tr.firstChild.textContent === "Alpha");
  const rowC = [...q("tb").querySelectorAll("tbody tr")].find((tr) => tr.firstChild.textContent === "Gamma");
  check(rowA2 === rowA, "a row keeps its element by row_key");
  check(rowA2 && rowA2.children[1].textContent === "3.0", "a changed row shows its new value");
  if (reduce) {
    check(!rowA2.classList.contains("fl-tr-flash") && rowC && !rowC.classList.contains("fl-tr-enter"), "under reduced motion no row flashes or slides");
  } else {
    check(rowA2.classList.contains("fl-tr-flash"), "a row whose values changed flashes");
    check(rowC && rowC.classList.contains("fl-tr-enter"), "a new row slides in");
    check(!rowB.classList.contains("fl-tr-flash"), "an unchanged row does not flash");
  }
  check(cells().length === 3, "max_rows bounds the rows shown, got " + cells().length);
  await sleep(500);
  check(!q("c").querySelector(".fl-chart-lines").getAttribute("transform"), "the slide ends where the points belong");
  for (const [id, el] of before) check(q(id) === el, "node " + id + " was built again by a data frame");

  // The person points at the plot: a rule and each series' value there,
  // as text; arrows step through the points; leaving hides it.
  const plot = q("c").querySelector(".fl-chart-plot");
  const r = plot.getBoundingClientRect();
  plot.dispatchEvent(new PointerEvent("pointermove", { bubbles: true, clientX: r.right - 1, clientY: r.top + r.height / 2, pointerType: "mouse" }));
  const ro = q("c").querySelector(".fl-chart-readout");
  check(!ro.hidden && /Kyiv: 26/.test(ro.textContent), "pointing at the last point reads it, got " + ro.textContent);
  check(q("c").querySelector(".fl-chart-rule").getAttribute("visibility") === "visible", "a rule marks the point read");
  check(q("c").querySelectorAll(".fl-chart-mark").length >= 1, "a mark sits on the line read");
  plot.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true }));
  check(/Kyiv: 25/.test(ro.textContent), "an arrow steps to the point before, got " + ro.textContent);
  window.__emit("data", { rev: 3, values: Object.assign({}, next, { spark: [9, 9] }) });
  check(!ro.hidden && /Kyiv: 25/.test(ro.textContent), "a data frame keeps the readout where it was, got " + ro.textContent);
  plot.dispatchEvent(new PointerEvent("pointerleave", { pointerType: "mouse" }));
  check(ro.hidden, "leaving the plot hides the readout");

  // A header sorts on the page, once nothing moves under the click.
  await window.__settled();
  q("tb").querySelector("th button").click();
  got = cells();
  // In the page's collation punctuation sorts before letters, so the
  // markup row is first by name.
  check(got.map((r) => r[0]).join("|") === [evil, "Alpha", "Gamma"].join("|") && q("tb").querySelector("th").getAttribute("aria-sort") === "ascending",
    "a header sorts by its column, got " + JSON.stringify(got));
  q("tb").querySelector("th button").click();
  check(cells().map((r) => r[0]).join("|") === ["Gamma", "Alpha", evil].join("|"), "a second click sorts the other way, got " + JSON.stringify(cells()));

  // A feed's stale status marks a chart bound under it.
  const fresh = new Date().toISOString(), old = new Date(Date.now() - 600000).toISOString();
  window.__emit("data", { rev: 4, values: Object.assign({}, next, { _feeds: {
    wx: { ok: false, at: fresh, last_ok: old, error: "x", into: ["/s"], stale_after_s: 60 } } }) });
  await sleep(50);
  check(q("c").hasAttribute("data-fl-stale"), "a chart whose series a stale feed writes is marked");
  check(!q("bar").hasAttribute("data-fl-stale") && !q("tb").hasAttribute("data-fl-stale"), "nodes bound under no stale feed are not marked");
  check(window.__pwned === undefined, "a value's markup ran");

  await fetch("./result", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ failures, checks }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ failures: ["the harness threw: " + e], checks: 1 }) }));
`
