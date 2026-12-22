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

// The page runs in an opaque origin, where the canvas cannot be read back.
func TestShell_APictureThatMovesDrawsInTheSandboxedPage(t *testing.T) {
	runClipHarness(t, movingPrelude+`
  await draw([gif]);
  check(self.origin === "null", "the page runs in an opaque origin, got " + self.origin);
  check(await until(() => shown("gif")?.tagName === "CANVAS" && btn("gif")), "a moving picture gets its button");
`, false, false, browserOptions{sandboxed: true})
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
  check(await until(() => !shown("not").style.visibility), "a still picture shows");
  check(!btn("not"), "with no button");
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
