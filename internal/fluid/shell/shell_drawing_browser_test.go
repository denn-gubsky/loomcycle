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
  check(at("bar") === stood && btn("bar").getAttribute("aria-label") === "Play animation", "paused, it stands where it was");

  // Taken elsewhere in the page, it still stands.
  await draw([{ id: "c", type: "card", children: [bar("bar")] }]);
  const moved = at("bar");
  await sleep(300);
  check(at("bar") === moved, "paused, it stands after the page moved it: " + moved + " then " + at("bar"));
  btn("bar").click();
  check(await until(() => at("bar") !== moved), "it plays on");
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

func TestShell_ADrawingFadesOutAsItWas(t *testing.T) {
	runClipHarness(t, "delete Document.prototype.startViewTransition;"+movingPrelude+drawingPrelude+`
  await draw([bar("bar")]);
  await until(() => at("bar") > 0.2);
  btn("bar").click();
  const stood = at("bar");
  window.__emit("snapshot", { fluid: 1, rev: ++rev, tree: { id: "s", type: "screen", children: [] }, closed: false, transition: { kind: "morph", ms: 2000 } });
  await sleep(100);
  const c = document.querySelector(".fl-ghost svg");
  check(c && Math.abs(c.getCurrentTime() - stood) < 0.01, "its copy stands where it stood: " + stood + ", " + c?.getCurrentTime());
`, false, false, browserOptions{})
}

func TestShell_ADrawingFileThatMovesCanBePaused(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  await draw([pic("svg", 6), pic("own", 6, { width: undefined }), pic("not", 7)]);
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
`, false, false, browserOptions{})
}

func TestShell_ADrawingFileThatMovesWaitsUnderReducedMotion(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  await draw([pic("svg", 6), pic("not", 7)]);
  check(await until(() => btn("svg") && !btn("svg").hidden), "it has a button");
  check(await until(() => shown("not").tagName === "IMG" && !btn("not")), "a still one shows as it is");
  const still = await colours("svg", 500);
  check(still.size === 1 && shown("svg").tagName === "CANVAS", "it waits for the person, got " + [...still]);
  btn("svg").click();
  check(shown("svg").tagName === "IMG", "the person plays it");
`, true, false, browserOptions{})
}

const drawingPrelude = `
  const bar = (id) => ({ id, type: "image", alt: id, svg: "<svg viewBox='0 0 100 10'><rect width='1' height='10'><animate attributeName='width' from='0' to='100' dur='4s' repeatCount='indefinite'/></rect></svg>" });
  const at = (id) => q(id).querySelector("svg").getCurrentTime();
`
