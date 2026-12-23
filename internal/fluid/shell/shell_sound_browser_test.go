package shell

import (
	"strings"
	"testing"
)

// Sounds as effects (RFC IR §11). AudioContext is a stand-in that records
// what would be heard; the files are decoded for real.

func TestShell_PlaysSoundsAsEffects(t *testing.T) {
	p := openInputsPage(t, strings.ReplaceAll(`"use strict";`+soundRecorder+`
  const D = { id: "d", type: "sound", src: { media: "{{A}}" }, volume: 0.5 };
  const b = (id, effects) => ({ id, type: "button", label: id, on: { press: { event: id, effects } } });
  const nodes = [D, b("b", [{ sound: "d" }]), b("loud", [{ sound: "d" }, { sound: "d", volume: 1 }]),
    { id: "w", type: "text", text: "w", when: [{ path: "/n", on: "change", effects: [{ sound: "d", volume: 0.1 }] }] }];
  let rev = 0;
  window.draw = (children) => window.__emit("snapshot", { fluid: 1, rev: ++rev, closed: false, tree: { id: "s", type: "screen", children } });
  window.first = () => draw(nodes);
  window.data = (n) => window.__emit("data", { rev: ++rev, values: { n } });
  first();`, "{{A}}", harnessSound))
	is := func(what, js string) {
		t.Helper()
		var ok bool
		p.c.evalInto(p.ctx, t, js, &ok)
		if !ok {
			var got string
			p.c.evalInto(p.ctx, t, `JSON.stringify([heard, mute() && mute().textContent])`, &got)
			t.Errorf("%s: %s is false; heard, button = %s", what, js, got)
		}
	}
	do := func(js string) { p.t.Helper(); is(js, `(() => { `+js+`; return true; })()`) }
	press := func(id string) {
		p.t.Helper()
		p.click(id, `[data-fl-id="`+id+`"]`, 0)
		p.expect(id, map[string]any{"node": id, "name": id})
	}

	waitFor(p.ctx, t, p.c, `window.decoded === 1`)
	is("a sound node is drawn as nothing", `document.querySelector('[data-fl-id="d"]').getClientRects().length === 0`)
	is("the page shows its mute button", `!mute().hidden && mute().textContent === "Turn sounds off"`)

	// Nobody has touched the page yet.
	do(`data(1)`)
	do(`data(2)`)
	is("a data change is dropped before the person touches the page", `!navigator.userActivation.hasBeenActive && heard.length === 0`)

	press("b")
	is("a press plays the sound at the node's volume", `heard.length === 1 && heard[0].volume === 0.5 && heard[0].seconds > 0.5`)
	press("loud")
	is("an effect's own volume takes its place, and a sound played again starts over", `heard.length === 3 && heard[2].volume === 1 && heard[1].stopped && !heard[2].stopped`)
	do(`data(3)`)
	waitFor(p.ctx, t, p.c, `heard.length === 4 && heard[3].volume === 0.1`)

	p.click("the mute button", ".fl-mute-button", 0)
	is("muting stops what plays", `heard[3].stopped && mute().textContent === "Turn sounds on"`)
	press("b")
	is("muted, nothing plays", `heard.length === 4`)
	p.click("the mute button", ".fl-mute-button", 0)
	press("b")
	is("turned on, it plays again", `heard.length === 5`)

	do(`document.activeElement.blur(); draw([{ id: "t", type: "text", text: "T" }])`)
	waitFor(p.ctx, t, p.c, `heard[4].stopped && mute().hidden && !("flSounds" in document.documentElement.dataset)`)
}

// A browser that starts the sound late, or never, plays none: a sound is of
// its moment.
func TestShell_ASoundTheBrowserHoldsBackIsDropped(t *testing.T) {
	p := openInputsPage(t, strings.ReplaceAll(`"use strict";`+soundRecorder+`
  window.held = true;
  window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
    { id: "d", type: "sound", src: { media: "{{A}}" } },
    { id: "b", type: "button", label: "B", on: { press: { event: "b", effects: [{ sound: "d" }] } } }] } });`, "{{A}}", harnessSound))
	waitFor(p.ctx, t, p.c, `window.decoded === 1`)
	press := func() {
		p.click("the button", `[data-fl-id="b"]`, 0)
		p.expect("the button", map[string]any{"node": "b", "name": "b"})
	}
	var n int
	press()
	p.c.evalInto(p.ctx, t, `(setTimeout(() => { letGo(); setTimeout(() => { window.after = heard.length; }, 50); }, 600), 0)`, &n)
	waitFor(p.ctx, t, p.c, `"after" in window`)
	p.c.evalInto(p.ctx, t, `window.after`, &n)
	if n != 0 {
		t.Errorf("a sound held back 600 ms played")
	}
	press()
	p.c.evalInto(p.ctx, t, `heard.length`, &n)
	if n != 1 {
		t.Errorf("once the browser lets the page sound, a press played %d", n)
	}
}

// A sound whose file comes later is asked for again, but not at every turn.
func TestShell_ASoundThatIsNotThereYetIsAskedForAgain(t *testing.T) {
	runClipHarness(t, soundRecorder+`
  const now = performance.now.bind(performance), timer = window.setTimeout.bind(window), real = window.fetch;
  let tries = 0, there = false, ahead = 0;
  performance.now = () => now() + ahead;
  // The one retry the page makes by itself is let go.
  window.setTimeout = (f, ms, ...a) => (ms === 5050 ? 0 : timer(f, ms, ...a));
  window.fetch = (u, o) => (String(u).includes("as=sound") ? (tries++, there ? real(u, o) : Promise.resolve(new Response("", { status: 404 }))) : real(u, o));
  const D = { id: "d", type: "sound", src: A };
  await draw([D]);
  check(await until(() => tries === 1), "it is asked for");
  await draw([D, { id: "t", type: "text", text: "T" }]);
  await sleep(100);
  check(tries === 1, "a redraw at once does not ask again, tries " + tries);
  there = true;
  ahead = 6000;
  await draw([D]);
  check(await until(() => window.decoded === 1), "a later redraw does, and it loads; tries " + tries);
  ahead = 60000;
  await draw([D, { id: "t", type: "text", text: "T" }]);
  await sleep(100);
  check(tries === 2, "one that is held is not asked for again, tries " + tries);
`, false, false, browserOptions{})
}

// What ends by itself is a gesture's event too, but no act of the person's.
func TestShell_AClipThatEndsSoundsNothingOnAnUntouchedPage(t *testing.T) {
	runClipHarness(t, soundRecorder+`
  await draw([{ id: "d", type: "sound", src: A }, { id: "t", type: "text", text: "T" },
    { id: "v", type: "video", label: "V", src: V, autoplay: true, muted: true, on: { ended: { event: "e", effects: [{ sound: "d" }, { motion: "t", attention: "glow" }] } } }]);
  let ended = false;
  const animate = Element.prototype.animate;
  Element.prototype.animate = function (f, o) { ended = ended || o?.id === "fl-attention"; return animate.call(this, f, o); };
  check(await until(() => window.decoded === 1), "the sound is held");
  check(await until(() => ended, 15000), "the clip ends, and its other effect plays");
  check(heard.length === 0 && !navigator.userActivation.hasBeenActive, "with no sound before the person touches the page");
`, false, false, browserOptions{})
}

func TestShell_BothPageButtonsAreInADialogsTabCycle(t *testing.T) {
	p := openInputsPage(t, `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "l", type: "text", text: "L", motion: { loop: "bob" } }, { id: "n", type: "sound", src: { media: "`+harnessSound+`" } },
  { id: "d", type: "dialog", title: "D", open: true, children: [{ id: "ok", type: "button", text: "OK", on: { press: { event: "ok" } } }] } ] } });`)
	waitFor(p.ctx, p.t, p.c, `!!document.querySelector(".fl-loops-button") && !!document.querySelector(".fl-mute-button") && document.activeElement.closest('[data-fl-id="d"]') !== null`)
	seen := map[string]bool{}
	var order []string
	for i := range 8 {
		p.key("Tab", 9, "", 0)
		var cls string
		p.c.evalInto(p.ctx, t, `document.activeElement.className.split(" ")[0]`, &cls)
		order = append(order, cls)
		seen[cls] = true
		if i >= 4 && order[i-4] != cls {
			t.Errorf("the cycle does not repeat: %q", order)
		}
	}
	if len(seen) != 4 || !seen["fl-loops-button"] || !seen["fl-mute-button"] || !seen["fl-dialog-close"] || !seen["fl-button"] {
		t.Errorf("Tab goes through %q", order)
	}
}

func TestShell_AHostKeepsTheMute(t *testing.T) {
	runClipHarness(t, soundRecorder+soundHostJS, false, true, browserOptions{})
}

func TestShell_ASnapshotLoadsNoSound(t *testing.T) {
	state := `{"tree":{"fluid":1,"rev":1,"tree":{"id":"s","type":"screen","children":[` +
		`{"id":"t","type":"text","text":"T"},{"id":"d","type":"sound","src":{"media":"` + harnessSound + `"}}]}}}`
	runClipHarness(t, soundRecorder+`
  check(await until(() => q("t")), "the snapshot draws");
  await sleep(300);
  check((await asked()).length === 0, "a snapshot asks for no sound");
  check(!mute(), "and shows no button for them");
`, false, false, browserOptions{snapshot: state})
}

const soundRecorder = `
  window.heard = []; // { volume, seconds, stopped }
  window.decoded = 0;
  const decode = OfflineAudioContext.prototype.decodeAudioData;
  OfflineAudioContext.prototype.decodeAudioData = async function (b) { const got = await decode.call(this, b); setTimeout(() => window.decoded++); return got; };
  window.AudioContext = class {
    constructor() { this.state = window.held ? "suspended" : "running"; this.destination = {}; }
    resume() { return new Promise((r) => { window.letGo = () => { this.state = "running"; r(); }; }); }
    createGain() { return { gain: { value: 1 }, connect(x) { return x; }, disconnect() {} }; }
    createBufferSource() {
      const h = { stopped: false };
      let gain = null;
      return {
        connect(g) { gain = g; return g; },
        start() { h.volume = gain.gain.value; h.seconds = this.buffer.duration; window.heard.push(h); },
        stop() { h.stopped = true; },
      };
    }
  };
  window.mute = () => document.querySelector(".fl-mute-button");
`

const soundHostJS = `
  const tell = (context) => window.parent.postMessage({ harness: "context", context }, "*");
  await draw([{ id: "d", type: "sound", src: A }]);
  tell({ muted: true, locale: "uk" });
  check(await until(() => mute().textContent === "Увімкнути звуки"), "the client's choice is taken, in its language: " + mute().textContent);
  mute().click();
  check(mute().textContent === "Вимкнути звуки", "the person turns them on");
  tell({ muted: true, locale: "ru" });
  check(await until(() => mute().textContent === "Выключить звуки"), "the client saying it again does not undo that: " + mute().textContent);
  tell({ muted: false });
  tell({ muted: true });
  check(await until(() => mute().textContent === "Turn sounds on"), "a new choice of the client's is taken: " + mute().textContent);
`
