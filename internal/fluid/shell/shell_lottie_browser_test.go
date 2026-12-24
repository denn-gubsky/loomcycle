package shell

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
)

// Lottie animations (RFC IR §4.9), drawn by the real library. ball.json is a
// square that goes from x 10 to 90 in 60 frames, 30 a second, on a 100 x 50
// canvas; its marker "jump" is frames 30 to 45.
var (
	harnessLottie       = strings.Repeat("4", 63) + "0"
	harnessLottieBroken = strings.Repeat("4", 63) + "1"
)

func serveLottie(w http.ResponseWriter, r *http.Request, rest string) bool {
	if name, ok := strings.CutPrefix(rest, "/_fluid/lottie/"); ok {
		b, ct, ok := Lottie(name)
		if !ok {
			http.NotFound(w, r)
			return true
		}
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write(b)
		return true
	}
	var body []byte
	switch rest {
	case "/_fluid/media/" + harnessLottie:
		b, err := os.ReadFile("../media/testdata/ball.json")
		if err == nil {
			_, body, err = media.CheckLottie(b)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
	case "/_fluid/media/" + harnessLottieBroken:
		body = []byte(`{"v":"5.7.0","fr":30,"ip":0,"op":60,"w":100,"h":50,"assets":[],"layers":[{"ty":4,"ip":0,"op":60,"st":0,"ks":{},"shapes":[{"ty":"sh","ks":{"a":0,"k":7}},{"ty":"gf"}]}]}`)
	default:
		return false
	}
	w.Header().Set("Content-Type", media.TypeLottie)
	_, _ = w.Write(body)
	return true
}

const lottiePrelude = `
  const L = { media: "{{L}}" }, button = (id) => q(id).querySelector("button"), svg = (id) => q(id).querySelector("svg");
  // at is the frame shown, read off the square's place.
  const at = (id) => { const s = svg(id).getBoundingClientRect(), p = svg(id).querySelector("path[fill]").getBoundingClientRect(); return ((p.left + p.width / 2 - s.left) / s.width * 100 - 10) / 80 * 60; };
  const near = (x, y) => Math.abs(x - y) < 1.5;
  const drawn = (id) => until(() => svg(id) && svg(id).querySelector("path[fill]"));
  const scripts = () => document.querySelectorAll('script[src*="/lottie/"]').length;
  const play = (e, more) => window.__emit("effect", Object.assign({ effects: [e] }, more || {}));
`

// runLottieHarness frames the page in a client when reduce is set, which can
// then say otherwise.
func runLottieHarness(t *testing.T, js string, reduce bool, o browserOptions) {
	t.Helper()
	runClipHarness(t, strings.NewReplacer("{{L}}", harnessLottie, "{{BROKEN}}", harnessLottieBroken).Replace(lottiePrelude+js), reduce, reduce, o)
}

func TestShell_ALottiePlaysAndCanBePaused(t *testing.T) {
	runLottieHarness(t, `
  await draw([{ id: "t", type: "text", text: "T" }]);
  check(scripts() === 0 && !window.lottie, "a tree with no lottie loads no player");
  await draw([{ id: "l", type: "lottie", src: L, label: "Ball", width: "sm", speed: 4 }, { id: "far", type: "lottie", src: L }]);
  check(await drawn("l"), "it is drawn");
  check(scripts() === 1, "the player is loaded once, not " + scripts());
  const box = svg("l").getBoundingClientRect();
  check(Math.round(box.width) === 160 && Math.round(box.height) === 80, "at the file's own proportions, " + box.width + " x " + box.height);
  check(q("l").firstElementChild.getAttribute("role") === "img" && q("l").firstElementChild.getAttribute("aria-label") === "Ball", "it is named by its label");
  check(q("far").firstElementChild.getAttribute("aria-hidden") === "true", "one with no label is decoration");
  check(!document.getElementById("root") || !q("l").contains(document.getElementById("root")), "no id comes from the file");
  let last = at("l"), wraps = 0, moved = 0;
  check(await until(() => { const n = at("l"); if (n < last - 5) wraps++; if (n !== last) moved++; last = n; return wraps > 1 && moved > 4; }), "it moves and starts over");
  check(button("l").getAttribute("aria-label") === "Pause animation", "the button pauses it");
  button("l").click();
  const held = at("l");
  await sleep(150);
  check(at("l") === held && button("l").getAttribute("aria-label") === "Play animation", "paused, it stands");
  button("l").click();
  check(await until(() => at("l") !== held), "and goes on");
  const was = svg("l");
  await draw([{ id: "l", type: "lottie", src: L, label: "Ball", width: "sm", speed: 1, fit: "cover" }]);
  check(svg("l") === was && was.getAttribute("preserveAspectRatio") === "xMidYMid slice", "a patch keeps the drawing");
  await draw([{ id: "t", type: "text", text: "T" }]);
  check(window.lottie.getRegisteredAnimations().length === 0, "one that is gone is let go of");
`, false, browserOptions{})
}

func TestShell_ALottiePlaysPartsAsEffects(t *testing.T) {
	runLottieHarness(t, `
  const rest = { id: "l", type: "lottie", src: L, autoplay: false, on: { complete: { event: "over", effects: [{ lottie: "l", segment: [0, 11], speed: 9 }] } } };
  await draw([rest, { id: "once", type: "lottie", src: L, loop: false, speed: 9, on: { complete: { event: "ended" } } },
    { id: "idle", type: "lottie", src: L, speed: 0.1 }]);
  check(await drawn("l") && await drawn("once") && await drawn("idle"), "they are drawn");
  check(near(at("l"), 0) && button("l").hidden, "one that does not play by itself shows its first frame and no button");
  check(await until(() => names("once").length), "one played once says it is complete");
  check(near(at("once"), 59) && button("once").getAttribute("aria-label") === "Play animation", "and stands at its last frame, " + at("once"));
  check(sent.find((e) => e.node === "once").value === undefined || sent.find((e) => e.node === "once").value === null, "with no value");

  play({ lottie: "l", segment: "nowhere" });
  await sleep(100);
  check(near(at("l"), 0), "a marker the file does not have plays nothing");
  let low = 99, high = 0;
  play({ lottie: "l", segment: "jump", speed: 5 });
  check(await until(() => { const n = at("l"); if (n > 25) { low = Math.min(low, n); high = Math.max(high, n); } return names("l").length; }), "a marker's part plays to its end");
  check(low > 28.5 && high < 45.5, "only that part, " + low + " to " + high);
  check(await until(() => near(at("l"), 10)), "complete's own effect plays, to " + at("l"));
  await sleep(300);
  check(names("l").length === 1, "and sends no complete of its own, " + names("l").length);

  // What another person's complete started here sends none either.
  play({ lottie: "l", segment: [20, 25], speed: 9 }, { chained: true });
  await sleep(300);
  check(near(at("l"), 24) && names("l").length === 1, "a complete shared from another page is not answered with one, " + names("l").length + " at " + at("l"));

  play({ lottie: "l", segment: [50, 20], speed: 1 });
  check(await until(() => near(at("l"), 50)) && await until(() => near(at("l"), 20) || at("l") < 20), "a range from high to low plays backwards");
  await until(() => near(at("l"), 10)); // complete's effect again
  play({ lottie: "l", loop: true });
  check(await until(() => !button("l").hidden && at("l") > 12), "an effect that loops can be paused");
  button("l").focus();
  button("l").click();
  check(button("l").getAttribute("aria-label") === "Play animation", "the button pauses it");
  play({ lottie: "l", stop: true });
  const held = at("l");
  await sleep(150);
  check(at("l") === held, "stop stops it where it is");
  play({ lottie: "l", loop: true });
  check(await until(() => at("l") !== held), "and a pause of what was stopped holds nothing back");

  play({ lottie: "idle", segment: [40, 50], speed: 1 });
  check(await until(() => at("idle") > 45), "an effect plays over one that loops");
  check(await until(() => at("idle") < 5), "which then goes on by itself");

  // Of what loops by itself, a short effect starts again only what it stopped.
  await draw([{ id: "o", type: "lottie", src: L }]);
  check(await drawn("o") && await until(() => at("o") > 1), "one loops by itself");
  play({ lottie: "o", segment: [20, 25], speed: 9 });
  check(await until(() => at("o") > 0 && at("o") < 15), "an effect over it lets it go on");
  play({ lottie: "o", stop: true });
  play({ lottie: "o", segment: [20, 25], speed: 9 });
  await sleep(400);
  check(near(at("o"), 24), "one that was stopped stays where the effect ends, at " + at("o"));
`, false, browserOptions{})
}

func TestShell_UnderReducedMotionALottieWaits(t *testing.T) {
	runLottieHarness(t, `
  await draw([{ id: "l", type: "lottie", src: L, speed: 3, on: { complete: { event: "over" } } }]);
  check(await drawn("l"), "it is drawn");
  play({ lottie: "l", segment: "jump" });
  await sleep(200);
  check(near(at("l"), 0) && button("l").getAttribute("aria-label") === "Play animation" && !button("l").hidden, "at its first frame, with a button");
  button("l").click();
  check(await until(() => at("l") > 5), "which plays it");

  // The client turns the person's choice off: what waited for it plays.
  await draw([{ id: "still", type: "lottie", src: L, autoplay: false }]);
  check(await drawn("still"), "another is drawn");
  play({ lottie: "still", segment: "jump" });
  await sleep(100);
  check(near(at("still"), 0) && button("still").hidden, "it does not play");
  window.parent.postMessage({ harness: "context", context: { reduced_motion: false } }, "*");
  await sleep(200);
  play({ lottie: "still", segment: "jump" });
  check(await until(() => at("still") > 29), "it plays once less motion is no longer asked for");
  play({ lottie: "still", segment: [30, 50], loop: true });
  window.parent.postMessage({ harness: "context", context: { reduced_motion: true } }, "*");
  check(await until(() => near(at("still"), 0)) && button("still").hidden, "asked for again, it stands at its first frame, not at " + at("still"));
`, true, browserOptions{})
}

func TestShell_UnderReducedMotionALottieThatPlaysOnceStandsAtItsEnd(t *testing.T) {
	runLottieHarness(t, `
  await draw([{ id: "o", type: "lottie", src: L, loop: false, speed: 4, on: { complete: { event: "over" } } }]);
  check(await drawn("o") && await until(() => near(at("o"), 59)), "it stands at its last frame, not at " + at("o"));
  await sleep(200);
  check(near(at("o"), 59) && !button("o").hidden && button("o").getAttribute("aria-label") === "Play animation", "and stays there, with a button");
  button("o").click();
  check(await until(() => at("o") < 40), "which plays it from its start");
  check(await until(() => near(at("o"), 59) && button("o").getAttribute("aria-label") === "Play animation"), "to its end");
  button("o").click();
  check(await until(() => at("o") < 40), "and again");

  await draw([{ id: "w", type: "lottie", src: L }]);
  check(await drawn("w") && await until(() => near(at("w"), 0)), "one that loops stands at its first");
  await draw([{ id: "w", type: "lottie", src: L, loop: false }]);
  check(await until(() => near(at("w"), 59)), "told to play once, at its last");
  await draw([{ id: "w", type: "lottie", src: L }]);
  check(await until(() => near(at("w"), 0)), "and told to loop again, at its first");

  // The client asks for less motion halfway through, and then no longer.
  await draw([{ id: "w", type: "lottie", src: L, loop: false }]);
  await until(() => near(at("w"), 59));
  window.parent.postMessage({ harness: "context", context: { reduced_motion: false } }, "*");
  await sleep(200);
  check(near(at("w"), 59), "what stood at its end does not start by itself later");
  await draw([{ id: "h", type: "lottie", src: L, loop: false, speed: .5 }]);
  check(await drawn("h") && await until(() => at("h") > 3), "a new one plays");
  window.parent.postMessage({ harness: "context", context: { reduced_motion: true } }, "*");
  check(await until(() => near(at("h"), 59)), "and goes to its end when less motion is asked for");
`, true, browserOptions{})
}

func TestShell_ALottieThatCannotBeDrawnIsMarked(t *testing.T) {
	runLottieHarness(t, `
  await draw([{ id: "bad", type: "lottie", src: { media: "{{BROKEN}}" } }, { id: "gone", type: "lottie", src: { media: "0".repeat(64) } },
    { id: "unpinned", type: "lottie", src: { volume: { name: "v", path: "a.json" } } }, { id: "l", type: "lottie", src: L }]);
  for (const id of ["bad", "gone", "unpinned"]) check(await until(() => "missing" in q(id).dataset), id + " is marked missing");
  check(!svg("bad"), "nothing half drawn stays");
  check(await drawn("l") && await until(() => at("l") > 2), "and the one beside them plays");

  // A file replaced while its failure is still to come: the new one stays.
  await draw([{ id: "x", type: "lottie", src: { media: "{{BROKEN}}" } }]);
  await sleep(300);
  await draw([{ id: "x", type: "lottie", src: L }]);
  check(await drawn("x"), "the file that replaced it is drawn");
  await sleep(1300);
  check(svg("x") && !("missing" in q("x").dataset), "and outlives the old one's failure");
`, false, browserOptions{})
}

func TestShell_ASnapshotDrawsALottiesFirstFrame(t *testing.T) {
	state := `{"tree":{"rev":1,"closed":false,"tree":{"id":"s","type":"screen","children":[{"id":"l","type":"lottie","src":{"media":"` + harnessLottie +
		`"}},{"id":"bad","type":"lottie","src":{"media":"` + harnessLottieBroken + `"}}]}}}`
	runLottieHarness(t, `
  check(await until(() => window.__fluidSnapshot && window.__fluidSnapshot.done), "the snapshot is done");
  const s = window.__fluidSnapshot;
  check(svg("l") && near(at("l"), 0) && button("l").hidden, "it is drawn when the shot is taken");
  check(JSON.stringify(s.notices) === '[{"node":"bad","kind":"image_failed"}]' && !s.errors.length, "notices: " + JSON.stringify(s));
`, false, browserOptions{snapshot: state})
}
