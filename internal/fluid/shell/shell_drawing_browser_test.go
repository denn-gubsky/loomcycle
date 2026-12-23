package shell

import "testing"

// Drawings that move (RFC IR §4.4): one written in the tree is in the page and
// stands still where it is paused; a file is shown as a picture is.

func TestShell_ADrawingThatMovesCanBePaused(t *testing.T) {
	runClipHarness(t, movingPrelude+drawingPrelude+`
  await draw([bar("bar"), { id: "still", type: "image", svg: "<svg viewBox='0 0 9 9'><rect width='9' height='9'/></svg>" }]);
  check(!btn("still"), "a still drawing has no button");
  check(btn("bar")?.getAttribute("aria-label") === "Pause animation" && !btn("bar").hidden, "one that moves has its button");
  check(Math.round(q("bar").querySelector("svg").getBoundingClientRect().width) === 320, "and keeps its size");
  check(await until(() => at("bar") > 0), "it moves");
  btn("bar").click();
  const stood = at("bar");
  await sleep(300);
  check(stood > 0 && at("bar") === stood && btn("bar").getAttribute("aria-label") === "Play animation", "paused, it stands where it was");

  // Taken elsewhere in the page, it still stands.
  await draw([{ id: "c", type: "card", children: [bar("bar")] }]);
  await sleep(100);
  const moved = at("bar");
  await sleep(300);
  const near = (a, b) => Math.abs(a - b) < 0.1;
  check(near(moved, stood) && near(at("bar"), stood), "paused, it stands after the page moved it: " + [stood, moved, at("bar")]);
  btn("bar").click();
  check(await until(() => at("bar") > stood), "it plays on");
  check(at("bar") < stood + 30, "from where it stood, not from later: " + [stood, at("bar")]);
`, false, false, browserOptions{})
}

func TestShell_ADrawingThatMovesWaitsUnderReducedMotion(t *testing.T) {
	runClipHarness(t, movingPrelude+drawingPrelude+`
  await draw([bar("bar")]);
  await sleep(300);
  check(at("bar") === 0, "it stands at its first moment, at " + at("bar"));
  btn("bar").click();
  check(await until(() => at("bar") > 0), "the person plays it");
`, true, false, browserOptions{})
}

func TestShell_ADrawingStandsOutOfSight(t *testing.T) {
	runClipHarness(t, movingPrelude+drawingPrelude+`
  await draw([bar("bar"), { id: "tall", type: "text", text: "x" }]);
  await sleep(500);
  const stands = async () => { await sleep(300); const a = at("bar"); await sleep(300); return a === at("bar"); };
  q("tall").style.height = "5000px";
  window.scrollTo(0, 4000);
  check(await stands(), "out of sight it stands");
  window.scrollTo(0, 0);
  await sleep(200);
  check(!(await stands()), "and plays on in sight");
  window.parent.postMessage({ harness: "context", context: { type: "visibility", visible: false } }, "*");
  check(await stands(), "in a page the client hides it stands");
`, false, true, browserOptions{})
}

// The layout props are a picture's, and a drawing in the tree has none, moving
// or not.
func TestShell_ADrawingThatMovesIsAsLargeAsAStillOne(t *testing.T) {
	runClipHarness(t, movingPrelude+drawingPrelude+`
  const still = (id) => ({ ...bar(id), svg: "<svg viewBox='0 0 100 10'><rect width='1' height='10'/></svg>" });
  for (const more of [{}, { width: "full" }, { width: "xs" }, { aspect: "1:1" }, { shape: "circle" }, { caption: "C" }]) {
    await draw([{ ...bar("a"), ...more }, { ...still("b"), ...more }]);
    const [a, b] = ["a", "b"].map((id) => { const r = q(id).querySelector("svg").getBoundingClientRect(); return Math.round(r.width) + "x" + Math.round(r.height); });
    check(a === b, JSON.stringify(more) + ": moving " + a + ", still " + b);
  }
`, false, false, browserOptions{})
}

func TestShell_ADrawingFadesOutAsItWas(t *testing.T) {
	runClipHarness(t, "delete Document.prototype.startViewTransition;"+movingPrelude+drawingPrelude+`
  await draw([bar("bar")]);
  await until(() => at("bar") > 5);
  btn("bar").click();
  const stood = q("bar").querySelector("svg").getCurrentTime();
  window.__emit("snapshot", { fluid: 1, rev: ++rev, tree: { id: "s", type: "screen", children: [] }, closed: false, transition: { kind: "morph", ms: 2000 } });
  await sleep(100);
  const c = document.querySelector(".fl-ghost svg");
  check(c && Math.abs(c.getCurrentTime() - stood) < 0.01, "its copy stands where it stood: " + stood + ", " + c?.getCurrentTime());
`, false, false, browserOptions{})
}

func TestShell_ADrawingFileThatMovesCanBePaused(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  const own = { width: undefined };
  await draw([pic("svg", 6), pic("own", 6, own), pic("not", 7), pic("fills", 8, own), pic("still", 9, own)]);
  check(await until(() => btn("svg") && !btn("svg").hidden && btn("own")), "it has a button");
  check(shown("svg").tagName === "IMG" && !btn("not"), "it plays as a picture, and a still one has no button");
  check(await until(() => colour("svg") !== "red"), "it moves");
  for (const [id, wide] of [["svg", 96], ["own", 24]]) {
    btn(id).click();
    const w = Math.round(shown(id).getBoundingClientRect().width);
    check(shown(id).tagName === "CANVAS" && w === wide, id + " keeps its size when paused, got " + w);
    check(shown(id).width >= 1000, id + " is drawn sharp, got " + shown(id).width);
  }
  check((await colours("svg", 500)).size === 1, "paused, it stands");
  // One without its own size takes the place a still one does.
  const box = (id) => { const r = shown(id).getBoundingClientRect(); return [r.width, r.height].map(Math.round).join("x"); };
  check(await until(() => btn("fills")), "one without a size has a button");
  const [still, plays] = [box("still"), box("fills")];
  btn("fills").click();
  check(still === plays && plays === box("fills") && !still.startsWith("0"), "still, playing and paused are of one size: " + [still, plays, box("fills")]);
`, false, false, browserOptions{})
}

func TestShell_ADrawingFileThatMovesWaitsUnderReducedMotion(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  await draw([pic("svg", 6), pic("not", 7)]);
  check(await until(() => btn("svg") && !btn("svg").hidden), "it has a button");
  check(await until(() => shown("not").tagName === "IMG" && !btn("not")), "a still one shows as it is");
  const still = await colours("svg", 500);
  check(still.size === 1 && still.has("red") && shown("svg").tagName === "CANVAS", "it waits for the person, got " + [...still]);
  btn("svg").click();
  check(shown("svg").tagName === "IMG", "the person plays it");
`, true, false, browserOptions{})
}

const drawingPrelude = `
  const bar = (id) => ({ id, type: "image", alt: id, svg: "<svg viewBox='0 0 100 10'><rect width='1' height='10'><animate attributeName='width' from='0' to='100' dur='4s' repeatCount='indefinite'/></rect></svg>" });
  // How far it is drawn, not what its clock says.
  const at = (id) => q(id).querySelector("rect").width.animVal.value;
`
