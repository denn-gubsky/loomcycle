package shell

import "testing"

// A node's own motion (RFC IR §4.8).

func TestShell_ANodeEntersAsItAsks(t *testing.T) {
	runClipHarness(t, motionPrelude+motionEnterJS, false, false, browserOptions{})
}

func TestShell_ANodeEntersAsItAsksWithoutViewTransitions(t *testing.T) {
	runClipHarness(t, "delete Document.prototype.startViewTransition;"+motionPrelude+motionEnterJS, false, false, browserOptions{})
}

func TestShell_ACueDrawsTheEyeOnce(t *testing.T) {
	runClipHarness(t, motionPrelude+motionCueJS, false, false, browserOptions{})
}

func TestShell_LoopsArePausedByOneButton(t *testing.T) {
	runClipHarness(t, motionPrelude+motionLoopJS, false, false, browserOptions{})
}

func TestShell_ReducedMotionStopsANodesOwnMotion(t *testing.T) {
	runClipHarness(t, motionPrelude+motionReducedJS, true, true, browserOptions{})
}

func TestShell_ASnapshotDrawsLoopsStill(t *testing.T) {
	runClipHarness(t, motionPrelude+`
  check(await until(() => q("l")), "the snapshot is drawn");
  check(!loops(q("l")).length && getComputedStyle(pause()).display === "none", "with nothing moving and no button");
`, false, false, browserOptions{snapshot: `{"tree":{"fluid":1,"rev":1,"closed":false,"tree":{"id":"s","type":"screen","children":[{"id":"l","type":"text","text":"x","motion":{"loop":"spin"}}]}}}`})
}

func TestShell_MotionFollowsTheNodeItIsOn(t *testing.T) {
	runClipHarness(t, motionPrelude+motionEdgesJS, false, false, browserOptions{})
}

func TestShell_AReconnectDrawsNoEye(t *testing.T) {
	runClipHarness(t, motionPrelude+motionReconnectJS, false, false, browserOptions{})
}

func TestShell_ALoopingNodeMovesStraight(t *testing.T) {
	runClipHarness(t, "delete Document.prototype.startViewTransition;"+motionPrelude+motionLoopMovesJS, false, false, browserOptions{})
}

// A person who uses the keyboard can stop the loops while a dialog holds
// the focus.
func TestShell_TheLoopsButtonIsInADialogsTabCycle(t *testing.T) {
	p := openInputsPage(t, `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "under", type: "button", text: "Under", on: { press: { event: "under" } } },
  { id: "l", type: "text", text: "L", motion: { loop: "bob" } },
  { id: "d", type: "dialog", title: "D", open: true, children: [{ id: "ok", type: "button", text: "OK", on: { press: { event: "ok" } } }] } ] } });`)
	waitFor(p.ctx, p.t, p.c, `!!document.querySelector(".fl-loops-button") && document.activeElement.closest('[data-fl-id="d"]') !== null`)
	at := func() string {
		var cls string
		p.c.evalInto(p.ctx, t, `document.activeElement.className.split(" ")[0]`, &cls)
		return cls
	}
	for _, c := range []struct {
		modifiers int
		want      string
	}{{0, "fl-loops-button"}, {0, "fl-dialog-close"}, {0, "fl-button"}, {0, "fl-loops-button"}, {8, "fl-button"}, {8, "fl-dialog-close"}, {8, "fl-loops-button"}} {
		p.key("Tab", 9, "", c.modifiers)
		if got := at(); got != c.want {
			t.Fatalf("Tab with modifiers %d: the focus is on %q, want %q", c.modifiers, got, c.want)
		}
	}
}

const motionPrelude = `
  // Every animation the page starts from script, by what it moves.
  const started = [];
  const realAnimate = Element.prototype.animate;
  Element.prototype.animate = function (frames, o) {
    started.push({ on: o.pseudoElement || (this.dataset.flId ? "fl-" + this.dataset.flId : ""), frames: JSON.stringify(frames), o });
    return realAnimate.call(this, frames, o);
  };
  const of = (id) => started.filter((a) => a.on === "fl-" + id || a.on === "::view-transition-new(fl-" + id + ")");
  const eye = (id) => of(id).filter((a) => a.o.id === "fl-attention").length;
  const text = (id, motion) => ({ id, type: "text", text: id, motion });
  const loops = (el) => el.getAnimations().filter((a) => /^fl-loop-/.test(a.animationName || ""));
  const pause = () => document.querySelector(".fl-loops-button");
`

const motionEnterJS = `
  await draw([text("first")]);
  started.length = 0;
  document.documentElement.style.setProperty("--fl-easing", "linear");
  await draw([text("first"), text("up", { enter: "rise" }), text("down", { enter: "drop" }), text("big", { enter: "scale" }), text("in", { enter: "fade" }),
    text("still", { enter: "none" }), text("odd", { enter: "constructor" }), text("plain"),
    { id: "box", type: "card", children: [text("inner", { enter: "rise" })] }], { transition: { kind: "morph", ms: 200 } });
  check(await until(() => of("inner").length), "a node inside an entering one has its own entrance");
  const frames = (id) => of(id).map((a) => a.frames).join();
  check(frames("up").includes("translateY(24px)"), "rise comes from below, got " + frames("up"));
  check(frames("down").includes("translateY(-24px)"), "drop comes from above, got " + frames("down"));
  check(frames("big").includes("scale(.6)"), "scale grows, got " + frames("big"));
  check(frames("in").includes('"opacity":0') && !/translate|scale/.test(frames("in")), "fade only fades, got " + frames("in"));
  check(frames("still") && !frames("still").includes('"opacity":0'), "none stands still, got " + frames("still"));
  check(frames("odd") === frames("plain") && frames("plain").includes("scale(.92)"), "a node that asks for nothing known enters as before");
  check(of("up")[0].o.duration === 200 && of("up")[0].o.easing === "linear", "with the revision's time and the design's easing, got " + JSON.stringify(of("up")[0].o));
  await sleep(900);
  started.length = 0;
  await draw([text("first"), Object.assign(text("up", { enter: "rise" }), { text: "changed" })]);
  await sleep(300);
  check(!frames("up").includes("translateY(24px)"), "a node that stays does not enter again");
`

const motionCueJS = `
  const data = (values) => window.__emit("data", { rev: ++rev, values });
  const tree = (cue, more) => [text("a", { attention: "pulse", cue }), text("b", { attention: "glow", cue: "/score/home" }), text("c", { attention: "shake", cue: "x" }), ...(more || [])];
  await draw(tree(1));
  await sleep(100);
  check(eye("a") + eye("b") + eye("c") === 0, "nothing plays on the first draw");
  data({ score: { home: 0 } });
  check(eye("b") === 0, "nor when the data first arrives");
  await draw(tree(2));
  check(eye("a") === 1 && eye("c") === 0, "a new cue plays once, on its own node, got " + eye("a") + " and " + eye("c"));
  check(of("a").find((a) => a.o.id === "fl-attention").frames.includes('"scale":0.93'), "as it asks");
  await draw(tree(2, [text("d")]));
  check(eye("a") === 1, "the same cue plays nothing");
  data({ score: { home: 1 } });
  check(eye("b") === 1, "a value of the data is a cue, got " + eye("b"));
  data({ score: { home: 1 }, other: 5 });
  check(eye("b") === 1, "other data is not");
  for (let i = 2; i < 12; i++) data({ score: { home: i } });
  check(eye("b") === 1, "a cue that keeps changing does not flash, got " + eye("b"));
  await until(() => !q("b").getAnimations().some((a) => a.id === "fl-attention"));
  data({ score: { home: 99 } });
  check(eye("b") === 2, "and plays again once it has ended");
  // The snapshot a reconnect brings.
  const n = started.length;
  window.__emit("snapshot", { fluid: 1, rev, tree: { id: "s", type: "screen", children: tree(2) }, closed: false });
  await sleep(100);
  check(eye("a") === 1, "a reconnect plays nothing");
  // A dialog inside a moved box would be held in it.
  const box = (cue) => ({ id: "box", type: "card", motion: { attention: "shake", cue }, children: [{ id: "dlg", type: "dialog", title: "T", children: [text("t")] }] });
  await draw([box(1)]);
  await draw([box(2)]);
  check(eye("box") === 0, "a box around a dialog is not moved");
`

const motionLoopJS = `
  await draw([text("t")]);
  check(!pause(), "no button without a loop");
  const pic = { id: "pic", type: "image", emoji: "🎈", caption: "Up", motion: { loop: "bob" } };
  const card = { id: "card", type: "card", motion: { loop: "breathe" }, children: [text("in")] };
  await draw([pic, card, text("sp", { loop: "spin" }), text("n", { loop: "none" }), text("odd", { loop: "constructor" })]);
  const face = () => q("pic").firstElementChild;
  check(loops(face()).length === 1 && !loops(q("pic")).length, "a picture moves without its caption");
  check(loops(q("card")).length === 1 && loops(q("sp")).length === 1, "a card and a text move");
  check(!loops(q("in")).length && !loops(q("n")).length && !loops(q("odd")).length, "and nothing else");
  check(pause() && !pause().hidden && pause().textContent === "Pause motion", "a button pauses them");
  pause().click();
  check([face(), q("card"), q("sp")].every((el) => loops(el)[0].playState === "paused"), "all of them");
  check(pause().textContent === "Play motion", "and says how to go on");
  await draw([pic, card, text("late", { loop: "spin" })]);
  check(loops(q("late"))[0].playState === "paused", "one that comes later is paused too");
  pause().click();
  check(loops(face())[0].playState === "running" && loops(q("late"))[0].playState === "running", "and they go on");
  await draw([text("t")]);
  check(pause().hidden, "the button goes with the last loop");
`

const motionReducedJS = `
  const tree = (cue) => [text("l", { loop: "spin" }), text("a", { attention: "pulse", cue, enter: "rise" }), { id: "p", type: "image", emoji: "x", motion: { loop: "bob" } }];
  await draw(tree(1));
  await draw(tree(2));
  check(started.length === 0, "nothing enters or draws the eye, got " + JSON.stringify(started));
  check(!loops(q("l")).length && !loops(q("p").firstElementChild).length, "nothing loops");
  check(getComputedStyle(pause()).display === "none", "so there is nothing to pause");
  // The client's word wins over the system's.
  window.parent.postMessage({ harness: "context", context: { reduced_motion: false } }, "*");
  check(await until(() => loops(q("l")).length && getComputedStyle(pause()).display !== "none"), "until the client says otherwise");
  await draw(tree(3));
  check(eye("a") === 1, "and a cue plays");
  window.parent.postMessage({ harness: "context", context: { reduced_motion: false, locale: "uk-UA" } }, "*");
  check(await until(() => pause().textContent === "Призупинити рух"), "the button speaks the page's language, got " + pause().textContent);
`

const motionEdgesJS = `
  const data = (values) => window.__emit("data", { rev: ++rev, values });
  const m = { loop: "spin", attention: "pulse", cue: "/v" };
  const ms = (id) => of(id).filter((a) => a.o.id === "fl-attention").map((a) => a.o.duration).join();
  // A dialog lies over the page: paused loops must not hold its entrance.
  const dialog = (open) => [text("l", { loop: "bob" }), { id: "d", type: "dialog", title: "D", open, motion: { loop: "breathe" }, children: [text("in")] }];
  await draw(dialog(false));
  pause().click();
  await draw(dialog(true));
  const panel = () => q("d").querySelector(".fl-dialog-panel");
  check(!("flLoop" in q("d").dataset), "a dialog does not loop");
  check(await until(() => getComputedStyle(panel()).opacity === "1"), "and is seen while the loops are paused");
  pause().click();
  // A node that becomes a component leaves its motion behind.
  await draw([text("a", m)]);
  data({ v: 1 });
  await draw([{ id: "a", type: "x-look", motion: m }]);
  check(pause().hidden, "nothing loops, so there is no button");
  data({ v: 2 });
  check(eye("a") === 0, "a component is not moved");
  // The eye is drawn in the design's time, whatever a revision took.
  window.__emit("design", { system: "x", theme: "auto", resolved: { tokens: { duration: "400ms", easing: "linear" }, themes: { light: { scheme: "light", tokens: { bg: "#ffffff", fg: "#000000" } } }, theme_order: ["light"], attrs: {} } });
  const glow = { attention: "glow", cue: "/w" };
  data({ w: 1 });
  await draw([text("g", glow)], { transition: { kind: "morph", ms: 0 } });
  data({ w: 2 });
  check(ms("g") === "800", "after a revision without motion, got " + ms("g"));
  await draw([text("g2", glow)]);
  check(getComputedStyle(document.documentElement).getPropertyValue("--fl-duration").trim() === "400ms", "a revision without ms takes the design's");
  // The room for the button, and its focus.
  const pad = () => parseFloat(getComputedStyle(document.body).paddingBottom);
  check(pad() === 0, "no room without a loop");
  await draw([text("b", { loop: "bob" })]);
  check(pad() >= 40, "the page leaves the button room, got " + pad());
  pause().focus();
  await draw([text("b")]);
  check(document.activeElement === pause(), "the button keeps the focus it has");
  pause().blur();
  check(pause().hidden && pad() === 0, "and goes once that is elsewhere");
`

const motionReconnectJS = `
  const data = (values) => window.__emit("data", { rev: ++rev, values });
  const open = () => { for (const s of window.__streams) for (const f of s.l.open || []) f({}); };
  const tree = (cue) => [text("c", { attention: "pulse", cue }), text("d", { attention: "pulse", cue: "/n" })];
  open();
  await draw(tree(1));
  data({ n: 1 });
  open();
  await draw(tree(2));
  data({ n: 2 });
  check(eye("c") === 0 && eye("d") === 0, "what changed while the page was away plays nothing, got " + eye("c") + eye("d"));
  await draw(tree(3));
  data({ n: 3 });
  check(eye("c") === 1 && eye("d") === 1, "the next change plays, got " + eye("c") + eye("d"));
`

const motionLoopMovesJS = `
  // Where scrollbars take room, one that comes or goes as the card turns
  // would move its middle between the two looks.
  document.documentElement.style.overflow = "hidden";
  const mid = () => { const r = q("c").getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2].map(Math.round).join(); };
  const card = { id: "c", type: "card", title: "C", motion: { loop: "spin" }, children: [text("in")] };
  await draw([card]);
  const spin = loops(q("c"))[0];
  spin.pause();
  spin.currentTime = 600;
  const before = mid();
  rev++;
  window.__emit("snapshot", { fluid: 1, rev, closed: false, transition: { kind: "morph", ms: 5000 }, tree: { id: "s", type: "screen", children: [{ id: "sp", type: "spacer", size: 12 }, { id: "sq", type: "spacer", size: 12 }, card] } });
  for (const a of q("c").getAnimations()) if (a !== spin) { a.pause(); a.currentTime = 0; }
  check(mid() === before, "a turned node starts its move where it was, at " + before + ", got " + mid());
  for (const a of q("c").getAnimations()) if (a !== spin) a.finish();
  check(mid() !== before, "and goes to its new place");
`
