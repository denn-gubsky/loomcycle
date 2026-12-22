package shell

import "testing"

// Effects (RFC IR Amendment 2, §11).

func TestShell_AGesturePlaysItsEffects(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+effectsGestureJS, false, false, browserOptions{})
}

func TestShell_ADataChangePlaysItsEffects(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+effectsDataJS, false, false, browserOptions{})
}

func TestShell_AReconnectPlaysNothing(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+effectsReconnectJS, false, false, browserOptions{})
}

func TestShell_EffectsAreOffUnderReducedMotion(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+`
  await draw([text("t"), when("n", "/a", "change")]);
  data({ a: 1 });
  data({ a: 2 });
  await sleep(100);
  check(started.length === 0, "nothing plays, got " + JSON.stringify(started));
`, true, false, browserOptions{})
}

// The runtime sends a tree and the data after it at once, while the page
// draws the tree a little later, in its transition.
func TestShell_ADataChangeWaitsForItsTree(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+effectsOrderJS, false, false, browserOptions{})
}

// What the stream sends plays once, on a node that came just before it too.
func TestShell_ASentEffectPlays(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+`
  await draw([text("t")]);
  const send = (effects) => window.__emit("effect", { effects });
  send([fx("t", "shake"), fx("gone", "pulse")]);
  check(eye("t") === 1 && started.length === 1, "it plays, got " + JSON.stringify(started));
  send([fx("t", "nope")]); send("x"); window.__emit("effect", null);
  window.__emit("snapshot", { rev: ++rev, closed: false, tree: { id: "s", type: "screen", children: [text("t"), text("fresh")] } });
  send([fx("fresh", "glow")]);
  check(await until(() => eye("fresh") === 1), "one on a node that is not drawn yet waits for it");
  check(eye("t") === 1, "and nothing plays twice");
`, false, false, browserOptions{})
}

// A feed that changes many nodes nobody sees takes no room from a press.
func TestShell_ABusyFeedLeavesRoomForAGesture(t *testing.T) {
	runClipHarness(t, motionPrelude+effectsPrelude+effectsBusyJS, false, false, browserOptions{})
}

// A viewer's own tab plays its effects (their buttons are drawn off).
func TestShell_AViewersTabPlaysItsEffects(t *testing.T) {
	p := openInputsPage(t, `"use strict"; window.__plays = []; const real = Element.prototype.animate;
Element.prototype.animate = function (f, o) { if (o && o.id === "fl-attention") window.__plays.push(this.dataset.flId); return real.call(this, f, o); };
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, role: "viewer", tree: { id: "s", type: "screen", children: [
  { id: "t", type: "text", text: "T" },
  { id: "views", type: "tabs", on: { change: { event: "tab", effects: [{ motion: "t", attention: "pulse" }] } }, children: [
    { id: "one", type: "section", label: "One", children: [] }, { id: "two", type: "section", label: "Two", children: [] }] }] } });`)
	p.click("the second tab", `[data-fl-id="views"] [role="tab"]:nth-child(2)`, 0)
	var plays string
	p.c.evalInto(p.ctx, t, `window.__plays.join()`, &plays)
	if plays != "t" {
		t.Errorf("played on %q, want t once", plays)
	}
	p.none("a viewer's gestures")
}

// A person's press plays its effects at once, with the event sent as
// before; a snapshot's plays none and says so.
func TestShell_APressPlaysItsEffects(t *testing.T) {
	const tree = `{"id":"s","type":"screen","children":[{"id":"t","type":"text","text":"T"},{"id":"b","type":"button","text":"Go",
		"on":{"press":{"event":"go","effects":[{"motion":"t","attention":"pulse"}],"then":[{"op":"update","id":"b","props":{"text":"Gone"}}]}}},{"id":"b2","type":"button","text":"B","on":{"press":{"event":"plain"}}}]}`
	state := `{"fluid":1,"rev":1,"closed":false,"tree":` + tree + `}`
	const count = `window.__plays = 0; const real = Element.prototype.animate;
Element.prototype.animate = function (f, o) { if (o && o.id === "fl-attention" && this.dataset.flId === "t") window.__plays++; return real.call(this, f, o); };`
	press := func(p *inputsPage) (plays int) {
		p.click("the button", `[data-fl-id="b"]`, 0)
		p.expect("the button", map[string]any{"node": "b", "name": "go"})
		p.c.evalInto(p.ctx, t, `window.__plays`, &plays)
		return plays
	}
	if n := press(openInputsPage(t, `"use strict";`+count+`window.__emit("snapshot", `+state+`);`)); n != 1 {
		t.Errorf("a press played %d effects, want 1", n)
	}
	page, err := SnapshotPage([]byte(`{"tree":` + state + `}`))
	if err != nil {
		t.Fatal(err)
	}
	p := openPersonsPage(t, page, `"use strict";`+count)
	waitFor(p.ctx, t, p.c, `!!window.__fluidSnapshot && window.__fluidSnapshot.done`)
	if n := press(p); n != 0 {
		t.Errorf("a snapshot's press played %d effects", n)
	}
	p.click("the other button", `[data-fl-id="b2"]`, 0)
	p.expect("the other button", map[string]any{"node": "b2", "name": "plain"})
	var notices string
	p.c.evalInto(p.ctx, t, `JSON.stringify(window.__fluidSnapshotNotices().filter((n) => n.kind === "effects_skipped"))`, &notices)
	if notices != `[{"node":"b","kind":"effects_skipped"}]` {
		t.Errorf("notices = %s", notices)
	}
}

const effectsPrelude = `
  const fx = (motion, attention, more) => Object.assign({ motion, attention }, more);
  const data = (values) => window.__emit("data", { rev: ++rev, values });
  const when = (id, path, on, more) => ({ id, type: "text", text: id, when: [Object.assign({ path, on, effects: [fx(id, "pulse")] }, more)] });
  const open = () => { for (const s of window.__streams) for (const f of s.l.open || []) f({}); };
  const rest = (id) => until(() => !q(id).getAnimations().some((a) => a.id === "fl-attention"));
`
const effectsGestureJS = `
  // The page acts on a person's own gestures only, which a script cannot
  // make: a clip's play is one it reports itself.
  const press = { event: "go", effects: [fx("t", "pulse"), fx("u", "shake", { delay_ms: 400 }), fx("gone", "glow"), fx("t2", "constructor")] };
  await draw([text("t"), text("u"), text("t2"), { id: "v", type: "video", label: "V", src: V, muted: true, on: { play: press } }]);
  const p = v("v");
  check(await until(() => p), "the clip is drawn");
  await until(() => p.readyState > 1 || p.networkState);
  check(eye("t") === 0, "nothing plays before the gesture");
  p.dispatchEvent(new Event("pointerdown", { bubbles: true }));
  await p.play();
  check(await until(() => eye("t") === 1), "the gesture plays its effects");
  check(eye("u") === 0 || !timing, "one with a delay waits");
  check(await until(() => eye("u") === 1), "and then plays");
  check(await until(() => names("v").includes("go")), "and the event is sent as before");
  check(!JSON.stringify(sent).includes("effects") && !JSON.stringify(sent).includes("pulse"), "which carries nothing of them");
  check(eye("t2") === 0, "an unknown word plays nothing");
`

const effectsDataJS = `
  data({ n: 5, s: "a", w: "no" });
  await draw([when("rise", "/n", "rise"), when("fall", "/n", "fall"), when("any", "/s", "change"), when("won", "/w", "equals", { value: "won" }), when("late", "/late", "change"), when("eq", "/late", "equals", { value: 7 })]);
  data({ n: 5, s: "a", w: "no" });
  const all = () => ["rise", "fall", "any", "won", "late", "eq"].map(eye).join("");
  check(all() === "000000", "the first values play nothing, got " + all());
  data({ n: 6, s: "a", w: "no" });
  check(all() === "100000", "a number that rose, got " + all());
  data({ n: 6, s: "b", w: "won" });
  check(all() === "101100", "another value, and the one waited for, got " + all());
  data({ n: 6, s: "b", w: "won" });
  check(all() === "101100", "the same values play nothing, got " + all());
  data({ n: 2, s: "b", w: "won", late: 7 });
  check(all() === "111101", "a number that fell, and a value that came is one equals may wait for, got " + all());
  await draw([when("rise", "/n", "rise"), when("new", "/n", "change")]);
  check(eye("rise") === 1 && eye("new") === 0, "a new tree plays nothing");
  await rest("rise");
  await sleep(1000);
  data({ n: 3 });
  check(eye("rise") === 2 && eye("new") === 1, "both play on the next change");
  await rest("rise");
  data({ n: 4 });
  check(eye("rise") === 2 || !timing, "an entry plays once a second at most");
  // A page plays ten a second, whatever starts them.
  await sleep(1100);
  started.length = 0;
  const many = [...Array(14).keys()].map((i) => when("m" + i, "/n", "change"));
  await draw(many);
  data({ n: 50 });
  const n = started.filter((a) => a.o.id === "fl-attention").length;
  check(n === 7, "data changes take seven effects a second, got " + n);
  // A null is no value, and two entries alike both play.
  await sleep(1100);
  data({ z: null, n: 1 });
  await draw([when("z", "/z", "change"), { id: "two", type: "text", text: "2", when: [{ path: "/n", on: "rise", effects: [fx("ta", "pulse")] }, { path: "/n", on: "rise", effects: [fx("tb", "pulse")] }] }, text("ta"), text("tb")]);
  await sleep(1100);
  data({ z: 5, n: 2 });
  check(eye("z") === 0, "null then a value is a first value");
  check(eye("ta") === 1 && eye("tb") === 1, "both entries play, got " + [eye("ta"), eye("tb")]);
`

const effectsOrderJS = `
  for (const transition of ["none", "morph"]) {
    const id = "n-" + transition;
    data({ a: 1 });
    await draw([when("old", "/a", "rise", { effects: [fx(id, "pulse")] }), text("t")]);
    window.__emit("snapshot", { rev: ++rev, closed: false, transition, tree: { id: "s", type: "screen", children: [
      when("old", "/a", "rise", { effects: [fx(id, "pulse")] }), when(id + "-new", "/a", "rise"), text(id)] } });
    data({ a: 2 });
    check(await until(() => eye(id) === 1), transition + ": an entry finds the node that came with the tree");
    check(await until(() => eye(id + "-new") === 1), transition + ": an entry that came with the tree plays the change after it");
    await sleep(1100);
  }
`

const effectsBusyJS = `
  const hidden = [...Array(14).keys()].map((i) => when("h" + i, "/n", "change"));
  await draw([text("t"), { id: "v", type: "video", label: "V", src: V, muted: true, on: { play: { event: "go", effects: [fx("t", "pulse")] } } },
    { id: "tabs", type: "tabs", children: [{ id: "one", type: "section", label: "One", children: [text("in")] }, { id: "two", type: "section", label: "Two", children: hidden }] },
    ...[...Array(9).keys()].map((i) => when("s" + i, "/n", "change"))]);
  data({ n: 1 });
  started.length = 0;
  data({ n: 2 });
  const on = (c) => started.filter((a) => a.o.id === "fl-attention" && a.on.startsWith("fl-" + c)).length;
  check(on("h") === 0, "a node in a closed tab takes none, got " + on("h"));
  check(on("s") === 7, "the shown ones play, seven of them, got " + on("s"));
  const p = v("v");
  await until(() => p.readyState > 1 || p.networkState);
  p.dispatchEvent(new Event("pointerdown", { bubbles: true }));
  await p.play();
  check(await until(() => eye("t") === 1), "a gesture still plays");
  await sleep(1100);
  data({ n: 3 });
  check(eye("s7") === 1 && eye("s8") === 1, "those that found no room come first the next time, got " + [eye("s7"), eye("s8")]);
`

const effectsReconnectJS = `
  const tree = (cue) => [when("w", "/n", "change"), text("c", { attention: "pulse", cue }), text("d", { attention: "pulse", cue: "/n" })];
  open();
  await draw(tree(1));
  data({ n: 1 });
  data({ n: 2 });
  check(eye("w") === 1 && eye("d") === 1, "a change plays");
  await rest("w");
  await sleep(1000);
  // The stream drops, and comes back with what changed meanwhile.
  open();
  await draw(tree(2));
  data({ n: 3 });
  await sleep(200);
  check(eye("w") === 1 && eye("c") === 0 && eye("d") === 1, "what changed meanwhile plays nothing, got " + [eye("w"), eye("c"), eye("d")]);
  await draw(tree(3));
  data({ n: 4 });
  check(eye("w") === 2 && eye("c") === 1 && eye("d") === 2, "and the next change plays, got " + [eye("w"), eye("c"), eye("d")]);
`
