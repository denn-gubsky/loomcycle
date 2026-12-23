package shell

import (
	"strings"
	"testing"
)

// The pinned pictures the harness serves (RFC IR): by their hash, one slow.
var (
	harnessMedia       = strings.Repeat("a", 64)
	harnessMediaPoster = strings.Repeat("b", 64)
	harnessMediaSlow   = strings.Repeat("c", 64)
)

// RFC IR §4.3 in a real browser: an image with a pinned src loads it from the
// media route, lazily and decoded off the main thread; its layout choices
// reserve the box before the picture arrives; its poster shows behind it until
// it does, and alone under reduced motion; its caption is text; a picture that
// cannot load draws missing, and one the runtime did not pin is never fetched.
//
// It needs a Chrome or Chromium (findChrome); without one it is skipped.

func TestShell_DrawsPinnedPictures(t *testing.T) {
	runMediaHarness(t, false)
}

func TestShell_ReducedMotionShowsThePosterAlone(t *testing.T) {
	runMediaHarness(t, true)
}

func runMediaHarness(t *testing.T, reduce bool) {
	t.Helper()
	js := strings.NewReplacer("{{A}}", harnessMedia, "{{P}}", harnessMediaPoster, "{{S}}", harnessMediaSlow).Replace(mediaCheckJS)
	res, _ := servePage(t, js, reduce)
	if res.Checks == 0 {
		t.Fatalf("the harness ran no checks: %v", res.Failures)
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

const mediaCheckJS = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const reduce = location.search.indexOf("motion=reduce") >= 0;
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const img = (id) => q(id).querySelector("img");
  // Under reduced motion a canvas stands for a picture until the page knows
  // that it does not move. An <img> is complete a moment before its load
  // event, which brings the canvas; it is hidden until then.
  const looked = async (...ids) => {
    const drawn = (id) => { const p = q(id).querySelector("img"); return p && p.complete && p.style.visibility !== "hidden" && !q(id).querySelector(".fl-moving"); };
    for (const end = Date.now() + 20000; reduce && !ids.every(drawn) && Date.now() < end;) await sleep(20);
  };
  const evil = '<img src=x onerror="window.__pwned=1">';
  const A = "{{A}}", P = "{{P}}", S = "{{S}}";
  const tree = { id: "s", type: "screen", children: [
    { id: "a", type: "image", alt: "A", src: { document: { scope: "user", chunk_id: "c1" }, media: A }, fit: "cover", aspect: "16:9", width: "md", shape: "rounded", caption: evil },
    { id: "slow", type: "image", alt: "Slow", src: { media: S }, poster: { media: P }, aspect: "1:1", width: "sm" },
    { id: "gone", type: "image", alt: "Gone", src: { media: "d".repeat(64) }, width: "xs" },
    { id: "unpinned", type: "image", alt: "Unpinned", src: { volume: { name: "docs", path: "x.png" } } },
    { id: "odd", type: "image", alt: "Odd", src: { media: A }, fit: "stretch", aspect: "2:1", width: 320, shape: "star" },
    { id: "climb", type: "image", alt: "Climb", src: { file: "../../../v1/x.png" }, poster: { file: "pics/.secret.png" } },
    { id: "legacy", type: "image", alt: "Legacy", file: "a/../../b.png" },
    { id: "round", type: "image", alt: "Round", src: { media: A }, shape: "circle" },
    { id: "tall", type: "image", alt: "Tall", src: { media: A }, aspect: "9:16", width: "xl" },
  ] };
  window.__emit("snapshot", { fluid: 1, rev: 1, tree, closed: false });
  await window.__settled("s");
  // It looks at the slow one too, behind its poster.
  if (reduce) await fetch("./release-slow");
  await looked("a", "round", "tall");

  // The pinned src, from the media route by its hash, lazy and async.
  const a = img("a");
  check(a && a.getAttribute("src") === "./_fluid/media/" + A, "a pinned src loads from the media route, got " + (a && a.getAttribute("src")));
  check(a && a.loading === "lazy" && a.decoding === "async", "a picture loads lazily and decodes async");
  check(a && a.alt === "A", "the alt text is kept");
  // Its layout choices, and its box reserved before the picture arrives.
  const fa = q("a");
  check(fa.dataset.fit === "cover" && fa.dataset.aspect === "16:9" && fa.dataset.width === "md" && fa.dataset.shape === "rounded", "the layout choices are set: " + JSON.stringify(fa.dataset));
  const ra = a.getBoundingClientRect();
  check(Math.abs(ra.width - 320) < 1 && Math.abs(ra.height - 180) < 1, "a 16:9 md picture is a 320x180 box, got " + ra.width + "x" + ra.height);
  check(getComputedStyle(a).objectFit === "cover", "fit cover covers the box");
  check(parseFloat(getComputedStyle(a).borderTopLeftRadius) > 0, "a rounded picture has rounded corners");
  // The caption is text, never markup.
  const cap = fa.querySelector("figcaption");
  check(cap && cap.textContent === evil && !cap.querySelector("img"), "the caption is shown as text");
  check(fa.lastElementChild === cap, "the caption sits under the picture");

  // A slow picture: its box is reserved at once; its poster shows behind it
  // until it arrives (or alone, under reduced motion).
  const s = img("slow");
  const rs = s.getBoundingClientRect();
  check(Math.abs(rs.width - 160) < 1 && Math.abs(rs.height - 160) < 1, "a 1:1 sm picture reserves 160x160 before it loads, got " + rs.width + "x" + rs.height);
  if (reduce) {
    check(s.getAttribute("src") === "./_fluid/media/" + P, "under reduced motion the poster stands alone, got " + s.getAttribute("src"));
  } else {
    check(s.getAttribute("src") === "./_fluid/media/" + S, "the slow picture is asked for, got " + s.getAttribute("src"));
    check(s.style.backgroundImage.indexOf(P) >= 0, "its poster shows behind it while it loads");
    await fetch("./release-slow");
    for (const end = Date.now() + 20000; !(s.complete && s.naturalWidth) && Date.now() < end;) await sleep(20);
    await sleep(0);
    check(s.naturalWidth === 1 && !s.style.backgroundImage, "once it loads the poster goes, bg=" + s.style.backgroundImage);
  }

  // A hash the route does not serve draws missing.
  const g = img("gone");
  for (const end = Date.now() + 5000; !("missing" in g.dataset) && Date.now() < end;) await sleep(20);
  check("missing" in g.dataset, "a picture that cannot load is marked missing");
  check(g.getBoundingClientRect().width >= 96, "a missing picture keeps its box");
  // A store source the runtime did not pin has no address: it is never fetched.
  const u = img("unpinned");
  check(!u.getAttribute("src") && "missing" in u.dataset, "an unpinned source fetches nothing and draws missing");
  // A file path the core would refuse never leaves the page as a request:
  // the browser would resolve its ".." to another path of the origin.
  for (const id of ["climb", "legacy"]) {
    const c = img(id);
    check(c && !c.getAttribute("src") && !c.style.backgroundImage && "missing" in c.dataset, id + ": a climbing or dot path fetches nothing, got " + (c && c.getAttribute("src")));
  }
  // A circle is round, and a tall aspect keeps its ratio, past the page's
  // usual height cap.
  const rr = img("round").getBoundingClientRect();
  check(Math.abs(rr.width - rr.height) < 1 && rr.width > 0 && rr.width <= 320, "a circle is a square box, got " + rr.width + "x" + rr.height);
  const rt = img("tall").getBoundingClientRect();
  check(rt.width > 0 && Math.abs(rt.height / rt.width - 16 / 9) < 0.02, "a 9:16 picture keeps its ratio, got " + rt.width + "x" + rt.height);
  // Values off the lists draw as if absent.
  const fo = q("odd");
  check(!fo.dataset.fit && !fo.dataset.aspect && !fo.dataset.width && !fo.dataset.shape && !fo.style.getPropertyValue("--fl-aspect"), "values off the lists are dropped: " + JSON.stringify(fo.dataset));

  // A caption-only change keeps the picture's element (no blank, no
  // poster flash).
  const before = img("a");
  const capOnly = JSON.parse(JSON.stringify(tree));
  capOnly.children[0].caption = "plain";
  window.__emit("snapshot", { fluid: 1, rev: 2, tree: capOnly, closed: false });
  await window.__settled("s");
  check(img("a") === before && q("a").querySelector("figcaption").textContent === "plain" && q("a").querySelectorAll("figcaption").length === 1, "a caption change keeps the picture and shows one new caption");

  // An update to the picture and its layout redraws them.
  const next = JSON.parse(JSON.stringify(tree));
  Object.assign(next.children[0], { aspect: "1:1", width: "xs", src: { media: P } });
  delete next.children[0].caption;
  window.__emit("snapshot", { fluid: 1, rev: 3, tree: next, closed: false });
  await window.__settled("s");
  await looked("a");
  const a2 = img("a"), r2 = a2.getBoundingClientRect();
  check(a2.getAttribute("src") === "./_fluid/media/" + P && Math.abs(r2.width - 96) < 1 && Math.abs(r2.height - 96) < 1, "an update redraws the picture and its box, got " + a2.getAttribute("src") + " " + r2.width + "x" + r2.height);
  check(!q("a").querySelector("figcaption"), "a caption taken away goes");
  check(!window.__pwned, "nothing in a caption ran");

  await fetch("./result", { method: "POST", body: JSON.stringify({ checks, failures }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ checks: 0, failures: ["threw: " + e] }) }));
`
