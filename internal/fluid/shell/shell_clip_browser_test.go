package shell

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The clips the harness serves (RFC IR §4.5), by their pinned hash. A slow
// one is held until the page asks for ./release-clips.
var (
	harnessClip     = strings.Repeat("e", 64)
	harnessSound    = strings.Repeat("f", 64)
	harnessCaptions = strings.Repeat("9", 64)
	harnessBusyClip = strings.Repeat("8", 64) // refused the first time, as when the person's other pages hold their connections
	harnessSlowClip = strings.Repeat("5", 63) // and one more digit, so a page can name several
	harnessLongClip = strings.Repeat("7", 63) // the same: its end never comes, as a long clip's while it plays
)

const harnessVTT = "WEBVTT\n\n00:00.000 --> 00:01.000\nHello <b>there</b>\n"

// harnessClips serves them as the core does, with ranges, and keeps what the
// page asked for.
type harnessClips struct {
	mu       sync.Mutex
	asked    []string
	refused  bool     // the busy clip was
	left     []string // the long clips the page let go of
	released chan struct{}
	once     sync.Once
}

func newHarnessClips() *harnessClips { return &harnessClips{released: make(chan struct{})} }

func (h *harnessClips) serve(w http.ResponseWriter, r *http.Request, rest string) bool {
	switch rest {
	case "/release-clips":
		h.once.Do(func() { close(h.released) })
		return true
	case "/asked-clips":
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(append([]string{}, h.asked...))
		return true
	}
	if rest == "/left-clips" {
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(append([]string{}, h.left...))
		return true
	}
	sha, ok := strings.CutPrefix(rest, "/_fluid/media/")
	if !ok {
		return false
	}
	if serveMoving(w, sha) {
		return true
	}
	file, mt := "", "video/webm"
	slow, long := strings.HasPrefix(sha, harnessSlowClip), strings.HasPrefix(sha, harnessLongClip)
	switch {
	case sha == harnessClip || sha == harnessBusyClip || slow:
		file = "../media/testdata/vp9-opus.webm"
	case long:
		file = "testdata/long.webm"
	case sha == harnessSound:
		file, mt = "../media/testdata/tags.opus", "audio/ogg"
	case sha == harnessCaptions:
		mt = "text/vtt"
	default:
		return false
	}
	h.mu.Lock()
	h.asked = append(h.asked, sha)
	refuse := sha == harnessBusyClip && !h.refused
	h.refused = h.refused || refuse
	h.mu.Unlock()
	if refuse {
		http.Error(w, "too many", http.StatusTooManyRequests)
		return true
	}
	if slow {
		select {
		case <-h.released:
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
		}
	}
	body := []byte(harnessVTT)
	if file != "" {
		b, err := os.ReadFile(filepath.FromSlash(file))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		body = b
	}
	w.Header().Set("Content-Type", mt)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("Cache-Control", "no-store")
	if long {
		// From where the player asks, all but the last of it.
		from, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"))
		from = min(from, len(body)-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(body)-1, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-from))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[from:max(from, len(body)-2000)])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
			h.mu.Lock()
			h.left = append(h.left, sha)
			h.mu.Unlock()
		}
		return true
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	return true
}

func runClipHarness(t *testing.T, js string, reduce, framed bool, o browserOptions) {
	t.Helper()
	js = strings.NewReplacer("{{TIMING}}", strconv.FormatBool(os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == ""), "{{V}}", harnessClip, "{{A}}", harnessSound, "{{C}}", harnessCaptions,
		"{{BUSY}}", harnessBusyClip, "{{SLOW}}", harnessSlowClip, "{{LONG}}", harnessLongClip, "{{P}}", harnessMediaPoster).Replace(clipCheckPrelude + js + clipCheckEnd)
	res, _ := serveHarnessWith(t, js, reduce, framed, o)
	if res.Checks == 0 && len(res.Failures) == 0 {
		t.Fatal("the harness ran no checks")
	}
	for _, f := range res.Failures {
		t.Error(f)
	}
}

// Each draws in a real browser (findChrome); without one it is skipped.

func TestShell_DrawsClipsAndSendsWhatThePersonDid(t *testing.T) {
	runClipHarness(t, clipPlayerJS, false, false, browserOptions{})
}

func TestShell_AClipAtItsEndStartsWhereItShould(t *testing.T) {
	runClipHarness(t, clipEndsJS, false, false, browserOptions{})
}

// Safari 27 tells neither pause nor ended when a WebM clip played again comes
// to its end, and calls it playing.
func TestShell_AClipPlayedAgainEndsWhereSafariDoesNotSaySo(t *testing.T) {
	runClipHarness(t, `
  await draw([{ id: "c", type: "video", src: V, muted: true, on: { play: ev("began"), pause: ev("held"), seek: ev("moved"), ended: ev("over") } }]);
  const m = v("c"), overs = () => names("c").filter((n) => n === "over").length;
  await m.play();
  check(await until(() => overs() === 1), "the first end is told");
  let silent = true;
  for (const e of ["pause", "ended"]) document.addEventListener(e, (x) => { if (silent && x.target === m) x.stopImmediatePropagation(); }, true);
  const paused = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, "paused").get;
  Object.defineProperty(m, "paused", { get: () => paused.call(m) && !(silent && m.ended) });
  const pause = m.pause;
  m.pause = () => { silent = false; pause.call(m); };
  await sleep(500);
  await m.play();
  check(await until(() => overs() === 2), "the end of a clip played again is told");
  await sleep(500);
  await m.play();
  check(await until(() => overs() === 3), "and the one after it");
  await sleep(500);
  check(names("c").join() === "began,over,began,over,began,over", "and nothing the person did not do, got " + names("c"));
`, false, false, browserOptions{})
}

// The standard pauses a clip after the timeupdate at its end, so the page may
// end it before the seek there is done.
func TestShell_APlayingClipDraggedToItsEndEndsOnce(t *testing.T) {
	runClipHarness(t, `
  await draw([{ id: "c", type: "video", src: V, muted: true, on: { play: ev("began"), pause: ev("held"), seek: ev("moved"), ended: ev("over") } }]);
  const m = v("c"), count = (name) => names("c").filter((n) => n === name).length;
  let stopped = true;
  const paused = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, "paused").get;
  Object.defineProperty(m, "paused", { get: () => paused.call(m) && stopped });
  m.addEventListener("play", () => { stopped = false; });
  document.addEventListener("pause", (e) => { if (e.target === m) stopped = true; }, true);
  const pause = m.pause;
  m.pause = () => { stopped = true; pause.call(m); };
  let early = false;
  document.addEventListener("timeupdate", (e) => { if (e.target === m && m.ended && !m.paused) early = true; }, true);
  await m.play();
  check(await until(() => count("began") === 1), "the play is told");
  m.currentTime = m.duration;
  check(await until(() => count("moved") === 1), "the drag is told");
  await sleep(500);
  check(early, "the clip was at its end and not paused yet");
  check(count("over") === 1, "it ends once, got " + names("c"));
`, false, false, browserOptions{})
}

// The page runs in an opaque origin, where a track loads only in CORS mode.
func TestShell_CaptionsLoadInTheSandboxedPage(t *testing.T) {
	runClipHarness(t, clipCaptionsJS, false, false, browserOptions{sandboxed: true})
}

func TestShell_AVideoStartsByItselfOnlyOnScreenAndMuted(t *testing.T) {
	runClipHarness(t, clipAutoplayJS, false, false, browserOptions{})
}

func TestShell_NoClipStartsByItselfUnderReducedMotion(t *testing.T) {
	runClipHarness(t, clipReducedJS, true, false, browserOptions{})
}

func TestShell_AHiddenClientPausesWhatThePageStarted(t *testing.T) {
	runClipHarness(t, clipHiddenJS, false, true, browserOptions{})
}

func TestShell_FewClipsLoadAtOnce(t *testing.T) {
	runClipHarness(t, clipLoadJS, false, false, browserOptions{})
}

func TestShell_ClipsPlayedAndPausedGiveTheirConnectionsBack(t *testing.T) {
	runClipHarness(t, clipParkJS, false, false, browserOptions{})
}

// A snapshot holds no clip, and asks for none.
func TestShell_ASnapshotDrawsAClipsPosterOrLabel(t *testing.T) {
	state := `{"tree":{"fluid":1,"rev":1,"tree":{"id":"s","type":"screen","children":[` +
		`{"id":"v","type":"video","label":"Tour","src":{"media":"` + harnessClip + `"},"poster":{"media":"` + harnessMediaPoster + `"},"autoplay":true},` +
		`{"id":"bare","type":"video","label":"Bare","src":{"media":"` + harnessClip + `"}},` +
		`{"id":"snd","type":"audio","label":"Song","src":{"media":"` + harnessSound + `"}}]}}}`
	runClipHarness(t, clipSnapshotJS, false, false, browserOptions{snapshot: state})
}

func TestShell_APatchLeavesAClipThePersonTookOver(t *testing.T) {
	runClipHarness(t, clipPatchJS, false, false, browserOptions{})
}

func TestShell_APausedClipCountsAgainstThoseLoadingAhead(t *testing.T) {
	runClipHarness(t, clipBudgetJS, false, false, browserOptions{})
}

// A sound with autoplay waits for the person's act on the page. Moving the
// focus is none, and on its own player their key is theirs alone: the page
// starting the sound first would turn their Play into a pause.
func TestShell_ASoundStartsAfterThePersonActsButNotOnItsOwnPlayer(t *testing.T) {
	tree := `"use strict";
window.__emit("snapshot", { fluid: 1, rev: 1, closed: false, tree: { id: "s", type: "screen", children: [
  { id: "snd", type: "audio", label: "Song", src: { media: "` + harnessSound + `" }, autoplay: true, loop: true,
    on: { play: { event: "began" }, pause: { event: "held" } } },
  { id: "txt", type: "text", text: "A text" } ] } });
`
	const playing = `(() => { const a = document.querySelector('[data-fl-id="snd"] audio'); return !!a && !a.paused && a.currentTime > 0; })()`
	const loaded = `document.querySelector('[data-fl-id="snd"] audio')?.readyState >= 2`

	t.Run("elsewhere", func(t *testing.T) {
		p := openInputsPage(t, tree)
		waitFor(p.ctx, t, p.c, loaded)
		p.key("Tab", 9, "", 0)
		time.Sleep(300 * time.Millisecond)
		if p.c.tryTrue(p.ctx, t, playing) {
			t.Fatal("moving the focus started the sound")
		}
		p.click("a text", `[data-fl-id="txt"]`, 0)
		waitFor(p.ctx, t, p.c, playing)
		time.Sleep(600 * time.Millisecond)
		select {
		case e := <-p.events:
			t.Errorf("the page's own start was sent: %s", e)
		default:
		}
	})
	t.Run("its own player", func(t *testing.T) {
		p := openInputsPage(t, tree)
		waitFor(p.ctx, t, p.c, loaded)
		waitFor(p.ctx, t, p.c, `(document.querySelector('[data-fl-id="snd"] audio').focus(), document.activeElement.tagName === "AUDIO")`)
		p.key(" ", 32, " ", 0)
		waitFor(p.ctx, t, p.c, playing)
		select {
		case e := <-p.events:
			if !strings.Contains(e, `"began"`) {
				t.Errorf("Space on the player sent %s, want the play", e)
			}
		case <-time.After(10 * time.Second):
			t.Error("the person's play was not sent")
		}
	})
}

const clipSnapshotJS = `
  check(await until(() => window.__fluidSnapshot && window.__fluidSnapshot.done), "the snapshot is drawn");
  check(!window.__fluidSnapshot.errors.length, "with no error, got " + window.__fluidSnapshot.errors);
  check(!document.querySelector("video, audio") && !(await asked()).length, "it plays and asks for no clip");
  const img = q("v").querySelector("img");
  check(img && img.getAttribute("src").endsWith("{{P}}") && img.alt === "Tour" && img.naturalWidth === 1, "a video is its poster");
  check(q("bare").textContent.includes("Bare") && q("bare").getBoundingClientRect().height > 60, "one without is a frame with its label");
  check(q("snd").textContent.includes("Song"), "a sound is its label");
  check(!window.__fluidSnapshot.notices.some((n) => n.kind === "image_failed"), "no picture failed");
`

const clipCheckPrelude = `"use strict";
(async function () {
  const failures = [];
  let checks = 0;
  const check = (ok, what) => { checks++; if (!ok) failures.push(what); };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const until = async (f, ms) => { for (const end = Date.now() + (ms || 15000); Date.now() < end;) { if (f()) return true; await sleep(20); } return !!f(); };
  const q = (id) => document.querySelector('[data-fl-id="' + id + '"]');
  const timing = {{TIMING}}; // false: a stalled runner may miss a time bound
  const v = (id) => q(id) && q(id).querySelector("video, audio");
  const V = { media: "{{V}}", duration_ms: 1008 }, A = { media: "{{A}}" }, C = { media: "{{C}}" }, P = { media: "{{P}}" };
  let rev = 0;
  const draw = async (children, more) => {
    window.__emit("snapshot", Object.assign({ fluid: 1, rev: ++rev, tree: { id: "s", type: "screen", children }, closed: false }, more || {}));
    await window.__settled(...(children.length ? children.map((c) => c.id) : ["s"]));
  };
  // The events the page posts, answered as the core would.
  const sent = [];
  const realFetch = window.fetch.bind(window);
  window.fetch = (url, o) => {
    if (url !== "./_fluid/event") return realFetch(url, o);
    sent.push(JSON.parse(o.body));
    return Promise.resolve(new Response("{}", { status: 202 }));
  };
  const names = (id) => sent.filter((e) => e.node === id).map((e) => e.name);
  const asked = async () => (await realFetch("./asked-clips")).json();
  const ev = (event) => ({ event });
`

const clipCheckEnd = `
  await realFetch("./result", { method: "POST", body: JSON.stringify({ checks, failures }) });
})().catch((e) => fetch("./result", { method: "POST", body: JSON.stringify({ checks: 0, failures: ["threw: " + (e && e.stack || e)] }) }));
`

const clipPlayerJS = `
  const evil = '<img src=x onerror="window.__pwned=1">';
  const on = { play: ev("began"), pause: ev("held"), seek: ev("moved"), ended: ev("over") };
  const tree = [
    { id: "a", type: "video", label: evil, src: V, poster: P, muted: true, aspect: "1:1", on },
    { id: "two", type: "video", label: "Two", muted: true, sources: [{ src: { media: "0".repeat(64) }, type: "video/mp4" }, { src: V, type: "video/webm" }] },
    { id: "bare", type: "video", label: "Bare", src: V, controls: false },
    { id: "snd", type: "audio", label: "Sound", src: A },
    { id: "span", type: "video", src: V, muted: true, start: 0.3, end: 0.6, on: { ended: ev("span-over"), seek: ev("span-moved") } },
    { id: "gone", type: "video", label: "Gone", src: { media: "0".repeat(64) } },
    { id: "unpinned", type: "video", label: "Unpinned", src: { volume: { name: "docs", path: "x.mp4" } } },
    { id: "climb", type: "video", label: "Climb", src: { file: "../../../v1/x.mp4" } },
  ];
  await draw(tree);
  const a = v("a");
  check(a && a.tagName === "VIDEO" && a.controls && a.playsInline && a.paused, "a video is drawn at rest with its controls");
  check(a.getAttribute("aria-label") === evil && !q("a").querySelector("img") && !window.__pwned, "the label is text for a screen reader");
  check(a.disableRemotePlayback && a.controlsList.contains("nodownload"), "the clip's address is not handed to another device");
  const r = a.getBoundingClientRect();
  check(r.width > 0 && Math.abs(r.width - r.height) < 1, "its box is reserved, got " + r.width + "x" + r.height);
  check(await until(() => a.poster.endsWith("{{P}}")), "a video near the screen shows its poster");
  check(v("bare").controls, "a clip that will not start by itself keeps its controls");
  check(v("snd").tagName === "AUDIO" && v("snd").controls, "a sound is drawn with its controls");

  // What the page cannot load says so, and asks for nothing it must not.
  for (const id of ["unpinned", "climb"]) check("missing" in q(id).dataset && !v(id) && !q(id).querySelector("button"), id + " has no address and draws missing");
  check(!("missing" in q("gone").dataset), "a clip off screen is not asked for");
  q("gone").scrollIntoView({ block: "center" });
  check(await until(() => "missing" in q("gone").dataset), "a clip that cannot load draws missing");
  check(q("gone").textContent.includes("Gone") && q("gone").querySelector("button"), "it names the clip and offers to try again");
  q("gone").querySelector("button").click();
  check(!("missing" in q("gone").dataset) && v("gone"), "trying again asks for it once more");

  // The person plays: the position goes with each event.
  await a.play();
  check(await until(() => names("a").includes("began")), "play is sent");
  a.pause();
  check(await until(() => names("a").includes("held")), "pause is sent");
  const held = sent.find((e) => e.name === "held");
  check(typeof held.value === "number" && held.value >= 0 && held.value <= 1.1 && held.seen_rev === rev, "with the position in seconds, got " + JSON.stringify(held));
  // A drag along the bar: many seeks, one event, with the last position.
  for (const t of [0.2, 0.3, 0.5]) { a.currentTime = t; await sleep(30); }
  check(await until(() => names("a").includes("moved")), "seek is sent");
  await sleep(500);
  const moved = sent.filter((e) => e.name === "moved");
  check((moved.length === 1 || !timing) && Math.abs(moved[moved.length - 1].value - 0.5) < 0.05, "a drag is one seek to where it ended, got " + JSON.stringify(moved));
  // A pause and a play within a moment (a player pauses while dragged) tell nothing.
  const before = names("a").length;
  await a.play(); a.pause();
  await sleep(500);
  check(names("a").length === before, "a flicker of play and pause is not sent, got " + names("a"));

  // A patch elsewhere, to the label or to its events, keeps the player and
  // its place.
  const at = a.currentTime;
  const next = JSON.parse(JSON.stringify(tree));
  next[0].label = "Plain";
  await draw(next);
  check(v("a") === a && Math.abs(a.currentTime - at) < 0.01 && a.getAttribute("aria-label") === "Plain", "a patch keeps the player where it was");

  // To the end: one ended, with no value, and no pause beside it.
  const pauses = names("a").filter((n) => n === "held").length;
  await a.play();
  check(await until(() => names("a").includes("over")), "ended is sent");
  await sleep(500);
  check(!("value" in sent.find((e) => e.name === "over")), "ended carries no value");
  check(names("a").filter((n) => n === "held").length === pauses, "the end is not a pause too");
  // Played again it starts over, and that is no seek of the person's.
  const seeks = names("a").filter((n) => n === "moved").length;
  await a.play();
  check(await until(() => names("a").filter((n) => n === "over").length === 2), "a clip played again ends again");
  await sleep(500);
  check(names("a").filter((n) => n === "moved").length === seeks, "playing again is not a seek");
  // The browser goes back to the start by itself as well, and may be done with
  // that before the page's own seek: two ends of a seek.
  let twice = 0;
  a.addEventListener("seeked", () => { twice++; a.dispatchEvent(new Event("seeked")); }, { once: true });
  await a.play();
  check(await until(() => names("a").filter((n) => n === "over").length === 3) && twice === 1, "it plays a third time, over a second seek");
  await sleep(500);
  check(names("a").filter((n) => n === "moved").length === seeks, "the browser's own way back to the start is not a seek");
  // Taken to its end while it stands there, it starts over the same way.
  const count = (id, name) => names(id).filter((n) => n === name).length;
  a.currentTime = a.duration;
  check(await until(() => count("a", "moved") === seeks + 1), "a drag to the end is the person's");
  await a.play();
  check(await until(() => count("a", "over") === 4), "it plays from the end again");
  await sleep(500);
  check(count("a", "moved") === seeks + 1, "playing from the end is not a seek");
  a.play().catch(() => {}); a.pause();
  await sleep(800);
  check(count("a", "moved") === seeks + 1 && a.currentTime < 0.3, "nor is a play taken back at once");
  a.currentTime = 0.1;
  check(await until(() => count("a", "moved") === seeks + 2), "a seek near the start of a paused clip is the person's");

  // The second source is picked when the first cannot load.
  await v("two").play();
  check(await until(() => v("two") && v("two").currentTime > 0) && v("two").currentSrc.endsWith("{{V}}"), "the browser picks the source it can play");

  // A part of a clip plays from its start to its end.
  const s = v("span");
  let first = -1;
  s.addEventListener("playing", () => { if (first < 0) first = s.currentTime; });
  await s.play();
  check(await until(() => names("span").includes("span-over")), "the end of the part is the end");
  check(first >= 0.29 && s.paused && s.currentTime >= 0.6 && s.currentTime < 1, "it played from 0.3 to 0.6, got " + first + ".." + s.currentTime);
  await sleep(400);
  check(!names("span").includes("span-moved"), "the page's own seek to the start is not the person's");
  s.currentTime = s.duration;
  check(await until(() => names("span").includes("span-moved")), "a drag past the part's end is told");
  first = -1;
  await s.play();
  check(await until(() => first >= 0) && first >= 0.29, "from the end of the file the part starts at its own start, got " + first);
  // On a slow machine: the player says it ended only after the drag is done,
  check(await until(() => s.paused), "the part ends again");
  await sleep(400);
  const told = names("span").filter((n) => n === "span-moved").length;
  Object.defineProperty(s, "ended", { configurable: true, get: () => false });
  s.currentTime = s.duration;
  check(await until(() => names("span").filter((n) => n === "span-moved").length === told + 1), "a second drag to the end is told");
  delete s.ended;
  first = -1;
  await s.play();
  check(await until(() => first >= 0) && first >= 0.29, "an end told late: the part starts at its own start, got " + first);
  // and it plays before the page hears that the clip has loaded.
  check(await until(() => s.paused), "the part ends once more");
  s.currentTime = 0.01;
  await until(() => !s.seeking);
  s.dispatchEvent(new Event("loadedmetadata"));
  check(s.currentTime >= 0.29, "a load told late: the part starts at its own start, got " + s.currentTime);

  // A viewer's player works, and tells the agent nothing.
  await draw(next, { role: "viewer" });
  const n = sent.length;
  a.currentTime = 0.1;
  await a.play();
  await sleep(600);
  check(sent.length === n && !q("a").inert && document.getElementById("fluid-toast").hidden, "a viewer plays a clip, and is told nothing of sending it");

  // A clip taken away stops and is let go.
  await draw([]);
  check(a.paused && !a.querySelector("source"), "a removed clip is let go");
`

const clipCaptionsJS = `
  check(self.origin === "null", "the page runs in an opaque origin, got " + self.origin);
  await draw([{ id: "a", type: "video", src: V, muted: true, captions: [
    { src: C, lang: "en", label: "English", default: true }, { src: C, lang: "uk" }, { src: { file: "../x.vtt" }, lang: "de" }] }]);
  const a = v("a");
  check(a.textTracks.length === 2, "each caption the page may load is a track, got " + a.textTracks.length);
  check(a.textTracks[0].label === "English" && a.textTracks[0].language === "en" && a.textTracks[1].label === "uk", "with its language and label");
  await a.play();
  check(await until(() => a.textTracks[0].cues && a.textTracks[0].cues.length === 1), "the default caption loads");
  check(a.textTracks[0].mode === "showing", "and shows");
`

const clipAutoplayJS = `
  const on = { play: ev("began"), pause: ev("held"), ended: ev("over") };
  const pad = (id) => ({ id, type: "image", alt: "", src: P, width: "full", aspect: "9:16" });
  await draw([
    { id: "a", type: "video", src: V, autoplay: true, loop: true, controls: false, on, aspect: "16:9", width: "sm" },
    { id: "snd", type: "audio", src: A, autoplay: true },
    pad("p1"), pad("p2"),
    { id: "far", type: "video", src: V, poster: P, autoplay: true, loop: true, on },
  ]);
  const a = v("a"), far = v("far");
  check(await until(() => !a.paused && a.currentTime > 0), "a video on screen starts by itself");
  check(a.muted, "without its sound");
  check(!a.controls, "a looping background needs no controls");
  check(v("snd").paused, "a sound waits for the person");
  check(far.paused && far.preload === "none" && far.networkState !== 2 && !far.poster, "a video off screen asks for nothing");
  // Over its own end once, then off the screen and back.
  await sleep(1500);
  check(!a.paused, "it loops");
  far.scrollIntoView({ block: "center" });
  check(await until(() => a.paused), "off screen it pauses");
  check(await until(() => !far.paused), "the one that comes on screen starts");
  a.scrollIntoView({ block: "center" });
  check(await until(() => !a.paused), "back on screen it plays on");
  await sleep(500);
  check(sent.length === 0, "what the page did by itself is not sent as the person's, got " + JSON.stringify(sent));
  // The person pauses it: it stays paused, here and after a scroll.
  a.pause();
  check(await until(() => names("a").includes("held")), "the person's pause is sent");
  far.scrollIntoView({ block: "center" });
  await until(() => !far.paused);
  a.scrollIntoView({ block: "center" });
  await sleep(500);
  check(a.paused, "a clip the person paused stays paused");
`

const clipReducedJS = `
  await draw([{ id: "a", type: "video", src: V, autoplay: true, loop: true, controls: false, poster: P }]);
  await sleep(800);
  check(v("a").paused && v("a").currentTime === 0, "no clip starts by itself");
  check(v("a").controls, "it has controls, so the person can play it");
`

const clipHiddenJS = `
  await draw([{ id: "a", type: "video", src: V, autoplay: true, loop: true, controls: false }]);
  const a = v("a");
  const tell = (visible) => window.parent.postMessage({ harness: "context", context: { type: "visibility", visible } }, "*");
  check(await until(() => !a.paused), "it starts");
  tell(false);
  check(await until(() => a.paused), "a client that hides the page pauses it");
  tell(true);
  check(await until(() => !a.paused), "and it plays on when shown");
  window.parent.postMessage({ harness: "context", context: { reduced_motion: true } }, "*");
  check(await until(() => a.paused && a.controls), "a person who asks for less motion stops it, and gets the controls");
`

const clipPatchJS = `
  const on = { play: ev("began"), pause: ev("held"), ended: ev("over") };
  const a = { id: "a", type: "video", src: { media: "{{LONG}}0" }, muted: true, width: "xs", aspect: "1:1", on };
  const auto = { id: "auto", type: "video", src: { media: "{{LONG}}1" }, muted: true, autoplay: true, width: "xs", aspect: "1:1", on };
  const end = { id: "end", type: "video", src: V, autoplay: true, controls: false, width: "xs", aspect: "1:1", on };
  const late = { id: "late", type: "video", src: V, muted: true, start: 100, width: "xs", aspect: "1:1", on };
  const show = (...c) => draw([{ id: "r", type: "row", children: c }]);

  // Ended, a clip drawn without controls keeps the ones it was given.
  await show(end);
  check(await until(() => names("end").includes("over")), "the clip ends");
  check(v("end").controls, "ended, it can be played again");
  await show(end, { id: "t", type: "text", text: "x" });
  check(v("end").controls, "and still after a patch elsewhere");

  // A video the page plays stays silent, and the page's, whatever is patched.
  await show(auto);
  check(await until(() => !v("auto").paused), "a video starts by itself");
  await show(Object.assign({}, auto, { muted: false }));
  await sleep(300);
  check(v("auto").muted && !v("auto").paused, "a patch does not turn on the sound of a video the page plays");

  // The person plays; an autoplay patched in does not take it back.
  await show(a);
  await v("a").play();
  check(await until(() => names("a").includes("began")), "the person's play is sent");
  await show(Object.assign({}, a, { autoplay: true }));
  const at = v("a").currentTime;
  v("a").pause();
  check(await until(() => names("a").includes("held")), "the person's pause is sent");
  await sleep(500);
  check(v("a").paused, "and the clip stays paused");
  const held = sent.find((e) => e.name === "held");
  check(held && at > 0 && Math.abs(held.value - v("a").currentTime) < 0.1, "with the place it was paused at, got " + (held && held.value) + " at " + v("a").currentTime);

  // A start past the clip's end is none.
  await show(late);
  await v("late").play();
  check(await until(() => names("late").includes("over")), "a clip with a start past its end plays");
  await v("late").play();
  check(await until(() => names("late").filter((n) => n === "began").length === 2), "and plays again");

  // Hidden, as in a closed dialog, a clip the person plays is stopped: they
  // could not stop it there.
  await show(a);
  await v("a").play();
  q("a").style.display = "none";
  check(await until(() => v("a").paused), "a clip in a hidden part of the page stops");

  // Refused once while it loads ahead, a clip is asked for again.
  await show({ id: "busy", type: "video", src: { media: "{{BUSY}}" }, width: "xs", aspect: "1:1" });
  check(await until(() => v("busy") && v("busy").readyState >= 1), "a clip refused once loads later");
  check(!("missing" in q("busy").dataset), "and is not drawn missing");
`

const clipBudgetJS = `
  const slow = (i) => ({ id: "s" + i, type: "video", src: { media: "{{SLOW}}" + i }, width: "xs", aspect: "1:1" });
  const one = { id: "one", type: "video", src: { media: "{{LONG}}0" }, muted: true, width: "xs", aspect: "1:1" };
  await draw([{ id: "r", type: "row", children: [one] }]);
  await v("one").play();
  check(await until(() => v("one").currentTime > 0.2), "a clip plays");
  v("one").pause();
  await draw([{ id: "r", type: "row", children: [one, slow(0), slow(1), slow(2)] }]);
  const loading = async () => new Set((await asked()).filter((s) => s.startsWith("{{SLOW}}"))).size;
  for (const end = Date.now() + 8000; !(await loading()) && Date.now() < end;) await sleep(50);
  await sleep(700);
  check(await loading() === 1, "beside a paused clip one more loads, got " + await loading());
  check(v("one").readyState >= 2, "and the paused one keeps its frame");
  await realFetch("./release-clips");
  check(await until(() => [0, 1, 2].every((i) => v("s" + i).readyState >= 1)), "the rest follow");
`

const clipLoadJS = `
  const slow = (i) => ({ media: "{{SLOW}}" + i });
  const clips = [0, 1, 2, 3, 4].map((i) => ({ id: "c" + i, type: "video", label: "c" + i, src: slow(i), width: "xs", aspect: "1:1" }));
  await draw([{ id: "r", type: "row", children: clips }]);
  await until(() => clips.filter((c) => v(c.id).preload === "metadata").length >= 2);
  await sleep(500);
  const first = new Set(await asked());
  check(first.size === 2, "two clips load at once, so the page's own requests have room, got " + first.size);
  await realFetch("./release-clips");
  check(await until(() => clips.every((c) => v(c.id).readyState >= 1)), "the rest follow as each has loaded");
`

const clipParkJS = `
  const ids = ["c0", "c1", "c2", "c3"];
  await draw([{ id: "r", type: "row", children: ids.map((id, i) => ({ id, type: "video", muted: true, src: { media: "{{LONG}}" + i }, width: "xs", aspect: "1:1", on: { seek: ev("moved") } })) }]);
  const left = async () => (await (await realFetch("./left-clips")).json()).map((sha) => "c" + sha.slice(-1));
  // The length alone may be read in a request of its own, let go of too.
  const before = {};
  const count = (l, id) => l.filter((x) => x === id).length;
  let at = 0;
  for (const id of ids) {
    check(await until(() => v(id).readyState >= 1), id + " has loaded its length");
    before[id] = count(await left(), id);
    await v(id).play();
    await until(() => v(id).currentTime > 0.2);
    v(id).pause();
    if (id === "c0") at = v(id).currentTime;
    await sleep(400);
  }
  const kept = (l) => ids.filter((id) => count(l, id) <= before[id]);
  let l = [];
  for (const end = Date.now() + 8000; kept(l).length > 1 && Date.now() < end; await sleep(50)) l = await left();
  check(kept(l).join() === "c3", "of four clips played in turn only the last keeps its connection, got " + kept(l));
  check(await until(() => Math.abs(v("c0").currentTime - at) < 0.05), "the one let go keeps its place " + at + ", got " + v("c0").currentTime);
  await sleep(500);
  check(!names("c0").length, "which is not the person's seek");
`

const clipEndsJS = `
  const on = { play: ev("began"), pause: ev("held"), seek: ev("moved"), ended: ev("over") };
  const clip = async (id, more) => {
    await draw([Object.assign({ id, type: "video", src: V, muted: true, on }, more || {})]);
    await until(() => v(id).readyState >= 2);
    return v(id);
  };
  // Plays m and returns the place it first plays from.
  const from = async (m) => {
    let first = -1;
    m.addEventListener("playing", () => { if (first < 0) first = m.currentTime; });
    await m.play();
    await until(() => first >= 0);
    return first;
  };
  const moves = (id) => names(id).filter((n) => n === "moved").length;

  // Back from the end, and played before that seek is done: the person's place.
  for (const [id, less] of [["back", 0], ["near", 0.03]]) {
    const m = await clip(id);
    m.currentTime = m.duration - less;
    check(await until(() => moves(id) === 1), id + ": the drag to the end is told");
    m.currentTime = 0.5;
    const at = await from(m);
    check(at >= 0.49, id + ": it plays from where the person went back to, got " + at);
    check(await until(() => moves(id) === 2), id + ": and that seek is told");
  }

  // A play taken back at once leaves a part to begin at its start.
  const part = await clip("part", { start: 0.3, end: 0.6 });
  part.currentTime = part.duration;
  check(await until(() => moves("part") === 1), "the drag to the end is told");
  part.play().catch(() => {}); part.pause();
  await sleep(800);
  const at = await from(part);
  check(at >= 0.29, "after a play taken back the part starts at its own start, got " + at);

  // Let go for other clips while it goes to its end.
  const long = (n, more) => Object.assign({ id: "l" + n, type: "video", src: { media: "{{LONG}}" + n }, muted: true, on }, more || {});
  await draw([long(0, { start: 0.3 }), long(1), long(2), long(3)]);
  const l = v("l0");
  await l.play();
  await sleep(300);
  l.pause();
  await sleep(400);
  let letGo = false;
  l.addEventListener("emptied", () => { letGo = true; });
  l.currentTime = l.duration;
  for (const n of [1, 2, 3]) {
    const other = v("l" + n);
    other.play().catch(() => {});
    await until(() => other.currentTime > 0.1);
    other.pause();
    await sleep(400);
  }
  check(letGo, "the first clip was let go"); // it may have loaded ahead again since
  const again = await from(l);
  check(again >= 0.29, "let go on its way to the end it starts at its own start, got " + again);
`
