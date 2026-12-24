package shell

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pictures that move (RFC IR §4.4). Each fixture is four frames, red, green,
// blue and yellow, 200 ms each (100 ms in the one that plays once), but
// moving-not.webp, one red frame.
var harnessMoving = map[string][2]string{
	strings.Repeat("6", 63) + "0": {"moving.gif", "image/gif"},
	strings.Repeat("6", 63) + "1": {"moving.png", "image/png"},
	strings.Repeat("6", 63) + "2": {"moving.webp", "image/webp"},
	strings.Repeat("6", 63) + "3": {"moving.avif", "image/avif"},
	strings.Repeat("6", 63) + "4": {"moving-once.gif", "image/gif"},
	strings.Repeat("6", 63) + "5": {"moving-not.webp", "image/webp"},
	strings.Repeat("6", 63) + "6": {"moving.svg", "image/svg+xml"},
	strings.Repeat("6", 63) + "7": {"moving-not.svg", "image/svg+xml"},
	strings.Repeat("6", 63) + "8": {"moving-fills.svg", "image/svg+xml"},
	strings.Repeat("6", 63) + "9": {"moving-not-fills.svg", "image/svg+xml"},
}

func serveMoving(w http.ResponseWriter, sha string) bool {
	f, ok := harnessMoving[sha]
	if !ok {
		return false
	}
	b, err := os.ReadFile(filepath.Join("testdata", f[0]))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return true
	}
	w.Header().Set("Content-Type", f[1])
	_, _ = w.Write(b)
	return true
}

func TestShell_APictureThatMovesCanBePaused(t *testing.T) {
	runClipHarness(t, movingPrelude+movingPauseJS, false, false, browserOptions{})
}

func TestShell_APictureThatMovesWaitsUnderReducedMotion(t *testing.T) {
	runClipHarness(t, movingPrelude+movingReducedJS, true, false, browserOptions{})
}

// A page not served over https has no ImageDecoder.
func TestShell_APictureThatMovesPausesWithoutADecoder(t *testing.T) {
	runClipHarness(t, "delete window.ImageDecoder;"+movingPrelude+movingPlainJS, false, false, browserOptions{})
}

func TestShell_APictureThatMovesWaitsWithoutADecoder(t *testing.T) {
	runClipHarness(t, "delete window.ImageDecoder;"+movingPrelude+movingReducedJS, true, false, browserOptions{})
}

func TestShell_APictureThatCannotBeReadStillWaitsUnderReducedMotion(t *testing.T) {
	runClipHarness(t, movingPrelude+movingBrokenPrelude+movingUnreadJS, true, false, browserOptions{})
}

func TestShell_APictureThatCannotBeReadHoldsUpNoOther(t *testing.T) {
	runClipHarness(t, movingPrelude+movingBrokenPrelude+movingStallJS, false, false, browserOptions{})
}

func TestShell_APictureThatPlaysOnceWaitsWithoutADecoder(t *testing.T) {
	runClipHarness(t, "delete window.ImageDecoder;"+movingPrelude+`
  await draw([pic("once", 4), pic("not", 5)]);
  check(await until(() => btn("once") && !btn("once").hidden), "it has a button");
  check(shown("once").tagName === "CANVAS" && colour("once") === "red", "and stands at its first frame");
  check(await until(() => shown("not").tagName === "IMG"), "a still picture is drawn as it is");
`, true, false, browserOptions{})
}

// Where there are no view transitions, a removed node fades out as a copy.
func TestShell_AMovingPictureFadesOutAsItWas(t *testing.T) {
	runClipHarness(t, "delete Document.prototype.startViewTransition;"+movingPrelude+`
  await draw([gif]);
  check(await until(() => btn("gif") && !btn("gif").hidden), "it moves");
  btn("gif").click();
  window.__emit("snapshot", { fluid: 1, rev: ++rev, tree: { id: "s", type: "screen", children: [] }, closed: false, transition: { kind: "morph", ms: 2000 } });
  const c = document.querySelector(".fl-ghost canvas");
  check(c && c.getContext("2d").getImageData(1, 1, 1, 1).data[3] === 255, "its copy shows the frame it stood at");
`, false, false, browserOptions{})
}

func TestShell_AMovingPictureStopsOutOfSight(t *testing.T) {
	runClipHarness(t, movingPrelude+movingSightJS, false, true, browserOptions{})
}

// The page runs in an opaque origin, where the canvas cannot be read back.
func TestShell_APictureThatMovesDrawsInTheSandboxedPage(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  await draw([gif]);
  check(self.origin === "null", "the page runs in an opaque origin, got " + self.origin);
  check(await until(() => shown("gif")?.tagName === "CANVAS" && btn("gif")), "a moving picture gets its button");
`, false, false, browserOptions{sandboxed: true})
}

// Safari 27 says a picture that loops for ever repeats -1 times, and counts
// the plays of one that ends.
func TestShell_APictureThatMovesLoopsAsSafariCountsIt(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  let count = -1;
  Object.defineProperty(ImageTrack.prototype, "repetitionCount", { get: () => count });
  await draw([{ id: "r", type: "row", children: all }]);
  await Promise.all(all.map(async ({ id }) => {
    check(await until(() => btn(id)), id + " has a button");
    check(await until(() => colour(id) === "yellow"), id + " comes to its last frame");
    check(await until(() => colour(id) === "red"), id + " starts again");
    check(btn(id).getAttribute("aria-label") === "Pause animation", id + " still plays");
  }));
  count = 1;
  await draw([pic("once", 4)]);
  check(await until(() => btn("once")), "one that plays once has a button");
  const seen = [];
  await until(() => { const c = colour("once"); if (c !== seen.at(-1)) seen.push(c); return btn("once").getAttribute("aria-label") === "Play animation"; });
  check(seen.filter((c) => c === "yellow").length === 1, "it plays once, got " + seen);
`, false, false, browserOptions{})
}

const movingPrelude = `
  const M = (i) => ({ media: "6".repeat(63) + i });
  const pic = (id, i, more) => Object.assign({ id, type: "image", alt: id, src: M(i), width: "xs" }, more);
  const gif = pic("gif", 0), all = [gif, pic("png", 1), pic("webp", 2), pic("avif", 3)];
  const btn = (id) => q(id).querySelector("button");
  // What stands for the picture, and the colour it shows.
  const shown = (id) => q(id).querySelector("canvas, img");
  const colour = (id) => {
    const c = document.createElement("canvas"); c.width = c.height = 1;
    const g = c.getContext("2d"); g.drawImage(shown(id), 0, 0, 1, 1);
    const [r, gr, b] = [...g.getImageData(0, 0, 1, 1).data].map((n) => n > 128);
    return r ? (gr ? "yellow" : "red") : gr ? "green" : b ? "blue" : "none";
  };
  const colours = async (id, ms) => { const l = new Set(); for (const end = Date.now() + ms; Date.now() < end; await sleep(30)) l.add(colour(id)); return l; };
`

const movingPauseJS = `
  const once = pic("once", 4), not = pic("not", 5), jpg = { id: "jpg", type: "image", alt: "", src: P };
  await draw([{ id: "r", type: "row", children: [...all, once, not, jpg] }]);
  for (const { id } of all) {
    check(await until(() => btn(id)), id + " has a button");
    check(btn(id).getAttribute("aria-label") === "Pause animation", id + "'s button says what it does");
    check(shown(id).tagName === "CANVAS" && shown(id).getAttribute("role") === "img" && shown(id).getAttribute("aria-label") === id, id + " keeps its description");
    check(Math.round(shown(id).getBoundingClientRect().width) === 96, id + " keeps its width");
    let seen = new Set();
    await until(() => seen.add(colour(id)).size === 4);
    check(seen.size === 4, id + " plays all its frames, got " + [...seen]);
    btn(id).click();
    check(btn(id).getAttribute("aria-label") === "Play animation", id + "'s button turns to play");
    await sleep(100);
    const still = await colours(id, 600);
    check(still.size === 1, id + " stands still when paused, got " + [...still]);
  }
  // It goes on where it stood, not from the start.
  await until(() => { btn("gif").click(); btn("gif").click(); return colour("gif") !== "none"; });
  const at = colour("gif");
  btn("gif").click();
  await sleep(60);
  check(colour("gif") === at || !timing, "playing again goes on from the frame it was paused at");
  btn("gif").click();

  // One that plays once stops at its last frame, and can be played again.
  check(await until(() => btn("once")?.getAttribute("aria-label") === "Play animation"), "a picture that plays once ends");
  check(colour("once") === "yellow", "at its last frame, got " + colour("once"));
  btn("once").click();
  check(await until(() => colour("once") !== "yellow"), "and plays again");

  await sleep(200);
  check(!btn("not") && !btn("jpg") && shown("not").tagName === "IMG", "a still picture gets no button");

  // A patch to the caption keeps the choice; a picture taken away stops.
  await draw([{ id: "r", type: "row", children: [Object.assign({}, gif, { caption: "New" })] }]);
  check(btn("gif").getAttribute("aria-label") === "Play animation" && q("gif").textContent.includes("New"), "a patch elsewhere keeps it paused");
  btn("gif").click();
  const c = shown("gif");
  let draws = 0;
  const g = c.getContext("2d"), real = g.drawImage.bind(g);
  g.drawImage = (...a) => { draws++; return real(...a); };
  check(await until(() => draws > 1), "it plays on");
  await draw([]);
  await sleep(300);
  draws = 0;
  await sleep(700);
  check(draws === 0, "a picture taken away is drawn no more, got " + draws);
`

const movingReducedJS = `
  await draw([{ id: "r", type: "row", children: [...all, pic("not", 5), pic("post", 0, { poster: P })] }]);
  check(shown("gif").tagName === "CANVAS" || shown("gif").style.visibility === "hidden", "nothing moves before the page knows");
  check(await until(() => shown("not").tagName === "IMG" && !shown("not").style.visibility && !btn("not")), "a still picture shows as it is, with no button");
  for (const { id } of all) {
    check(await until(() => btn(id)), id + " has a button");
    check(btn(id).getAttribute("aria-label") === "Play animation", id + " waits for the person");
    const still = await colours(id, 500);
    check(still.size === 1 && still.has("red"), id + " shows its first frame, got " + [...still]);
  }
  check(await until(() => btn("post")) && shown("post").getAttribute("src")?.endsWith("{{P}}"), "a poster stands for the picture");
  btn("post").click();
  check(await until(() => !shown("post").getAttribute("src")?.endsWith("{{P}}")), "until the person plays it");
  btn("gif").click();
  if (window.ImageDecoder) check(await until(() => colour("gif") === "blue"), "the person plays it");
  else check(shown("gif").tagName === "IMG", "the person plays it");
`

const movingPlainJS = `
  await draw([{ id: "r", type: "row", children: [...all, pic("not", 5)] }]);
  for (const { id } of all) {
    check(await until(() => btn(id)), id + " has a button");
    check(shown(id).tagName === "IMG", id + " plays as it is");
    btn(id).click();
    check(shown(id).tagName === "CANVAS" && colour(id) === "red", id + " paused stands at its first frame, got " + colour(id));
    btn(id).click();
    check(shown(id).tagName === "IMG", id + " plays again");
  }
  check(!btn("not"), "a still picture gets no button");
`

// What the page reads of a picture is not what the <img> was given.
const movingBrokenPrelude = `
  const under = window.fetch, answers = {}, got = [], cut = [];
  window.fetch = async (url, o) => {
    const key = Object.keys(answers).find((k) => String(url).endsWith("6".repeat(63) + k));
    if (!key) return under(url, o);
    const whole = new Uint8Array(await (await under(url)).arrayBuffer());
    got.push(key);
    return answers[key](whole, key);
  };
  // stall sends the first n bytes and no more.
  const stall = (n) => (whole, key) => new Response(new ReadableStream({ start(c) { c.enqueue(whole.slice(0, n)); }, cancel() { cut.push(key); } }));
  const ready = (id) => btn(id) && !btn(id).hidden;
`

const movingStallJS = `
  answers[1] = stall(20);
  answers[5] = stall(34);
  await draw([pic("not", 5)]);
  check(await until(() => cut.includes("5"), 5000), "a still picture is read no further than it takes to say so");
  await draw([pic("not", 5), pic("bad", 1)]);
  check(await until(() => got.includes("1")), "the damaged one is looked at");
  await draw([pic("not", 5), pic("bad", 1), gif]);
  await sleep(600);
  check(!ready("gif"), "a look waits for the one before it");
  check(await until(() => ready("gif")), "but not for ever");
  check(shown("bad").tagName === "IMG" && !btn("bad"), "one that cannot be read is drawn as it is");
  check(cut.includes("1"), "and its connection is given back");
  cut.length = 0;
  answers[2] = stall(20);
  await draw([pic("bad2", 2)]);
  check(await until(() => got.includes("2")), "another is looked at");
  await draw([pic("bad2", 2), pic("next", 3)]);
  await draw([pic("next", 3)]);
  check(await until(() => ready("next"), 5000) && cut.includes("2"), "a picture taken away gives its place at once");
`

const movingUnreadJS = `
  const spoil = (from, to) => (whole) => { const b = whole.slice(); b.fill(255, Math.floor(b.length * from), Math.floor(b.length * to)); return new Response(b); };
  answers[0] = () => new Response("no", { status: 500 });
  answers[2] = spoil(.2, .3);
  answers[1] = spoil(.2, .28); // in its first frame
  await draw([gif, pic("bad", 2), pic("png", 1), pic("post", 3, { poster: { media: "0".repeat(64) } })]);
  for (const id of ["gif", "bad", "png", "post"]) {
    check(await until(() => ready(id)), id + " has a button");
    check(shown(id).tagName === "CANVAS" && colour(id) === "red", id + " stands at its first frame, got " + shown(id).tagName + " " + colour(id));
    btn(id).focus();
    btn(id).click();
    check(await until(() => shown(id).tagName === "IMG" || colour(id) !== "red"), id + " can be played");
    check(document.activeElement === btn(id), id + "'s button keeps the focus");
    check(btn(id).getAttribute("aria-label") === "Pause animation", id + " can be paused again");
  }
`

const movingSightJS = `
  let decodes = 0, closed = 0;
  const decode = ImageDecoder.prototype.decode, close = ImageDecoder.prototype.close;
  // Breaks off at its third frame.
  let broken = false;
  ImageDecoder.prototype.decode = function (o) { decodes++; return broken && o.frameIndex > 1 ? Promise.reject(new Error("damaged")) : decode.call(this, o); };
  ImageDecoder.prototype.close = function () { closed++; return close.call(this); };
  const quiet = async () => { await sleep(300); decodes = 0; await sleep(700); return decodes === 0; };
  const tall = { id: "tall", type: "text", text: "x" };
  await draw([gif, tall]);
  check(await until(() => decodes > 2), "it plays");
  q("tall").style.height = "5000px";
  window.scrollTo(0, 4000);
  check(await quiet(), "out of sight it stands, got " + decodes);
  window.scrollTo(0, 0);
  check(await until(() => decodes > 2), "and plays on in sight");
  const tell = (visible) => window.parent.postMessage({ harness: "context", context: { type: "visibility", visible } }, "*");
  tell(false);
  check(await quiet(), "in a page the client hides it stands, got " + decodes);
  tell(true);
  check(await until(() => decodes > 2), "and plays on when shown");
  broken = true;
  const l = await colours("gif", 1500);
  check(l.has("red") && l.has("green") && btn("gif").getAttribute("aria-label") === "Pause animation", "a file that breaks off plays what it has, got " + [...l]);
  await draw([tall]);
  check(closed === 1, "a picture taken away lets its decoder go, got " + closed);
`
