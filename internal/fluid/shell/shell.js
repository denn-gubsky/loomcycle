// The FluidUI shell's browser half (RFC HM §2, §3): renders the agent's
// tree, morphs it from one revision to the next, and sends what the person
// does to the runtime (./_fluid/event and ./_fluid/state), which checks it
// and publishes it for the agent as the person's (RFC HM Amendments 1, 2).
// The core serves this page and reads the tree from its store: nothing here
// comes from the workspace but the pictures, and every handler acts only on
// a gesture the browser reports as the person's (event.isTrusted).
//
// Every node keeps its element while its id stays in the tree, so a change
// morphs: the View Transitions API where the browser has it (each element
// named after its node), a first-last-invert-play animation elsewhere, and
// no animation when the person's system asks for reduced motion. Nothing the
// agent sent is ever parsed as HTML: text is set as text, Markdown is built
// node by node, and a picture's SVG is rebuilt from an allowlist.
"use strict";
(function () {
  const root = document.getElementById("fluid-root");
  const overlay = document.getElementById("fluid-thinking");
  const toastEl = document.getElementById("fluid-toast");
  // A parked surface's band (RFC IH §6.13.3): no agent serves the page,
  // and what the person does is kept for a later run. The shell draws it
  // from the snapshot's away, never from the tree, so content cannot hide
  // it or claim a live agent.
  const awayEl = document.getElementById("fluid-away");
  let away = false;
  // A viewer of a shared surface (RFC IH §6.1, §8): the snapshot says so,
  // and the page draws its controls off and posts no gesture. The core
  // refuses a viewer's gesture whatever the page does (403 viewer); this
  // only spares the person a tap that cannot work.
  let viewer = false;
  const els = new Map(); // node id -> element
  // A snapshot (RFC IE §4.2, §4.3): the core's snapshot bundle carries the
  // surface as data in the page, which draws it once, still, and reports
  // what it noticed. The page the core serves live never carries it.
  const snapshotEl = document.getElementById("fluid-snapshot");
  const snapshotMode = !!snapshotEl;
  let tree = null;
  let rev = 0;
  let local = {};
  let stateTimer = null;
  let localBound = false; // the person bound a value since this load

  // --- the stream ---------------------------------------------------------

  function connect() {
    const es = new EventSource("./_fluid/stream");
    es.addEventListener("open", () => { caughtUp.tree = caughtUp.data = false; });
    es.addEventListener("snapshot", (e) => {
      let snap;
      try { snap = JSON.parse(e.data); } catch (_) { return; }
      apply(snap);
    });
    // Effects the agent, or another person's gesture, plays here once.
    es.addEventListener("effect", (e) => {
      let f;
      try { f = JSON.parse(e.data); } catch (_) { return; }
      if (f) playSent(f.effects, f.chained === true);
    });
    // The surface's data model (RFC HR §4): whole on every frame. A connect
    // sends it right after the tree.
    es.addEventListener("data", (e) => {
      let d;
      try { d = JSON.parse(e.data); } catch (_) { return; }
      try { applyData(d); } catch (err) { drawFailed(err); }
    });
    // The surface's design (RFC HM Amendment 4): whole on every frame, after
    // the data; none is sent while the surface has no design.
    es.addEventListener("design", (e) => {
      let d;
      try { d = JSON.parse(e.data); } catch (_) { return; }
      if (d && typeof d === "object" && d.resolved && typeof d.resolved === "object") {
        design = storedDesign = d;
        try { applyDesign(); } catch (err) { drawFailed(err); }
      }
    });
    // EventSource reconnects by itself; the next snapshot is whole.
  }

  // stored is the tree the runtime last sent: what the page shows unless a
  // prepared reaction is being shown ahead of it.
  let stored = null;

  function apply(snap) {
    const changed = snap.rev !== rev;
    const first = rev === 0;
    rev = snap.rev;
    away = !!snap.away && !snap.closed;
    if (awayEl) awayEl.hidden = !away;
    viewer = snap.role === "viewer";
    document.body.classList.toggle("fl-viewer", viewer);
    if (away) setWaiting(false);
    for (const [k, v] of Object.entries(snap.local || {})) if (!(k in local)) local[k] = v;
    if (changed) setWaiting(false);
    if (snap.closed || !snap.tree) {
      // No tree binds anything: a later host-only post must not carry a
      // value the core would refuse against the next tree.
      tree = null;
      stored = null;
      local = {};
      data = {};
      els.clear();
      owned.clear();
      frames.clear();
      const p = document.createElement("p");
      p.className = "fl-closed";
      p.textContent = snap.closed ? "This surface is closed." : "Waiting for the agent…";
      root.replaceChildren(p);
      dropClips();
      settleMotion();
      settleSounds();
      if (changed) hostTreeChanged(first);
      return;
    }
    stored = tree = snap.tree;
    try {
      // Local values are pruned against the runtime's tree, never a reaction
      // shown ahead of it: the core checks state posts against its own.
      pruneLocal(tree);
      // The hint is the revision's: a snapshot of the revision already shown
      // (a reconnect) is drawn without motion.
      show(tree, changed ? snap.transition : "none");
    } catch (err) {
      drawFailed(err);
    }
    if (changed) hostTreeChanged(first);
  }

  function show(t, hint) {
    tree = t;
    noteTriggers();
    noteOwn(t);
    transition(hint, () => {
      const keep = new Set();
      try {
        setChildren(root, [build(tree, keep)]);
      } catch (err) {
        drawFailed(err);
      }
      for (const id of [...els.keys()]) if (!keep.has(id)) { els.delete(id); dropComponent(id); }
      dropClips();
      settleMotion();
      for (const k of [...owned.keys()]) if (!keep.has(k.slice(k.indexOf(":") + 1))) owned.delete(k);
      markStale();
    });
  }

  // drawFailed handles a revision the page cannot draw: the person sees
  // that, rather than a half-drawn page, and the agent is told (RFC IE §4.6).
  function drawFailed(err) {
    const p = document.createElement("p");
    p.className = "fl-closed";
    p.textContent = "This page could not be drawn.";
    root.replaceChildren(p);
    reportError(err);
  }

  // reportError tells the agent that drawing this revision threw: once per
  // revision and at most five a minute. The core holds the same bounds, and
  // publishes it as the runtime's report on input, never as the person's.
  let reportedRev = -1;
  const reportedAt = [];
  function reportError(err) {
    // A viewer raises no render error: the core refuses it (403 viewer).
    if (viewer) return;
    const now = Date.now();
    while (reportedAt.length && now - reportedAt[0] > 60000) reportedAt.shift();
    if (rev === reportedRev || reportedAt.length >= 5) return;
    reportedRev = rev;
    reportedAt.push(now);
    const message = String((err && err.message) || err || "").slice(0, 1000) || "drawing failed";
    post("./_fluid/error", { rev, message }).catch(() => {});
  }

  // pruneLocal drops the bound values of inputs the new tree no longer
  // has: the core checks each local key against the tree it holds, so one
  // stale key would refuse every later state post, the host context's too.
  function pruneLocal(t) {
    const bound = new Set(bindsUnder(t));
    if (t.bind) bound.add(t.bind);
    for (const k of Object.keys(local)) if (!bound.has(k)) delete local[k];
  }

  // --- prepared reactions (RFC HM Amendment 3) ---------------------------
  // A node's on entry may carry then, a patch the runtime applies to the
  // stored tree when the event is posted. The page applies it too, at once,
  // so the person sees the next screen without a round trip; the stream's
  // tree is the authority and replaces it, and when the runtime skipped the
  // reaction the page goes back to the stored tree.

  function react(ops) {
    if (!Array.isArray(ops) || !tree) return false;
    const next = JSON.parse(JSON.stringify(tree));
    // The ops are copied too: an op's node spliced in by reference would let
    // a later op change the stored tree's own reaction.
    for (const op of JSON.parse(JSON.stringify(ops))) if (!patchOp(next, op)) return false;
    show(next);
    return true;
  }

  function findNode(n, id, parent) {
    if (n.id === id) return { node: n, parent };
    for (const c of n.children || []) { const f = findNode(c, id, n); if (f) return f; }
    return null;
  }

  function patchOp(t, op) {
    if (!op || typeof op !== "object") return false;
    if (op.op === "insert") {
      const f = findNode(t, op.parent, null);
      if (!f || !op.node) return false;
      const kids = f.node.children || (f.node.children = []);
      const at = Number.isInteger(op.index) ? op.index : kids.length;
      if (at < 0 || at > kids.length) return false;
      kids.splice(at, 0, op.node);
      return true;
    }
    const f = findNode(t, op.id, null);
    if (!f) return false;
    if (op.op === "update") {
      for (const [k, v] of Object.entries(op.props || {})) {
        if (k === "id" || k === "type" || k === "children") return false;
        if (v === null) delete f.node[k]; else f.node[k] = v;
      }
      return true;
    }
    if (!f.parent) return false; // the root is replaced only by the runtime
    const i = f.parent.children.indexOf(f.node);
    if (op.op === "replace" && op.node) { f.parent.children[i] = op.node; return true; }
    if (op.op === "remove") { f.parent.children.splice(i, 1); return true; }
    return false;
  }

  // --- motion -------------------------------------------------------------
  //
  // A revision's hint names how it is drawn:
  //   morph  every node that keeps its id moves and resizes into place; a
  //          new node fades and grows in, its siblings a beat apart; a
  //          node that is gone fades out.
  //   fade   the whole surface cross-fades to the new one.
  //   slide  the old screen slides out toward the inline start and the new
  //          one slides in from the inline end (mirrored when <html dir> is
  //          rtl), clipped to the surface: the next step of a flow.
  //   none   no motion.
  // The core keeps only these four, an unknown kind as morph; the page reads
  // the same way. Reduced motion, the client's word or the system's, is
  // always none. The View Transitions API draws it where the browser has
  // it; elsewhere the page animates the elements themselves. Neither ever
  // rebuilds an element: a custom component's frame keeps its state.

  const KINDS = ["morph", "fade", "slide", "none"];
  const DEFAULT_MS = 320; // shell.css's --fl-duration
  let motionToken = 0;
  let held = null; // a render the fallback holds while the old screen leaves

  function reducedMotion() {
    // The client's word, when it gave one, over the media query: the
    // person may have asked the client, not the system, for less motion.
    if (typeof host.reduced_motion === "boolean") return host.reduced_motion;
    return window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  }

  function isRTL() {
    return (document.documentElement.getAttribute("dir") || "").toLowerCase() === "rtl";
  }

  function transition(hint, render) {
    const asked = hint && typeof hint === "object" ? hint.kind : hint;
    let kind = KINDS.includes(asked) ? asked : "morph";
    const ms = hint && typeof hint === "object" && Number.isFinite(hint.ms) ? Math.round(Math.min(Math.max(hint.ms, 0), 2000)) : null;
    // A revision without ms falls back to the design's duration, not to the
    // last hint's.
    const dur = ms === null ? motionMs() : ms;
    document.documentElement.style.setProperty("--fl-duration", dur + "ms");
    // A render the fallback still holds goes in first, without motion: this
    // one starts from the screen it makes.
    if (held) held(false);
    const focus = focusState();
    // The person is typing in a field the new tree keeps: the field stays
    // where it is rather than leave with the whole surface.
    if ((kind === "fade" || kind === "slide") && focus && focus.kept) kind = "morph";
    const draw = () => { render(); restoreFocus(focus); settleDrawings(); requestAnimationFrame(settleDrawings); };
    if (kind === "none" || reducedMotion()) return draw();
    if (document.startViewTransition) return viewTransition(kind, draw, dur);
    if (kind === "morph") return flip(draw, dur);
    whole(kind, draw, dur);
  }

  // focusState is the focused element of the surface, its selection, and
  // whether the tree about to be drawn keeps its node.
  function focusState() {
    const a = document.activeElement;
    if (!a || a === document.body || !root.contains(a)) return null;
    const owner = a.closest("[data-fl-id]");
    const f = owner && tree ? findNode(tree, owner.dataset.flId, null) : null;
    let sel = null;
    try { if (typeof a.selectionStart === "number") sel = [a.selectionStart, a.selectionEnd, a.selectionDirection]; } catch (_) { /* no selection */ }
    return { el: a, sel, kept: !!(f && f.node.type === owner.dataset.flType && /^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName)) };
  }

  // restoreFocus puts focus back where it was when a redraw moved the
  // focused element (a move blurs it), without scrolling to it.
  function restoreFocus(f) {
    if (!f || !f.el.isConnected || document.activeElement === f.el) return;
    try { f.el.focus({ preventScroll: true }); } catch (_) { return; }
    if (f.sel) try { f.el.setSelectionRange(f.sel[0], f.sel[1], f.sel[2]); } catch (_) { /* not a text field */ }
  }

  // viewTransition: every node is named after its id (build), so a morph
  // pairs them across the change; shell.css draws the entering and leaving
  // ones. For fade and slide data-fl-motion takes the names off the nodes
  // and names the surface instead, so it changes as one picture.
  function viewTransition(kind, draw, ms) {
    const de = document.documentElement;
    const token = ++motionToken;
    const before = new Set();
    for (const [id, el] of els) if (el.isConnected) before.add(id);
    de.dataset.flMotion = kind;
    let vt;
    try {
      vt = document.startViewTransition(draw);
    } catch (_) {
      delete de.dataset.flMotion;
      draw();
      return;
    }
    if (kind === "morph") vt.ready.then(() => staggerEntering(before, ms), () => {});
    const clear = () => { if (token === motionToken) delete de.dataset.flMotion; };
    vt.finished.then(clear, clear).then(settleDrawings);
  }

  // staggerEntering starts each new node's entrance a beat after the one
  // before it, in the order the page reads, so a list builds up rather than
  // appearing at once. It overrides shell.css's entrance only in its delay.
  function staggerEntering(before, ms) {
    let i = 0;
    for (const el of root.querySelectorAll("[data-fl-id]")) {
      if (before.has(el.dataset.flId)) continue;
      const delay = Math.min(i++, 8) * 40;
      const own = entrance(el);
      if (!delay && !own) continue;
      try {
        document.documentElement.animate(own || ENTER, {
          duration: ms, delay, easing: own ? motionEasing() : EASE, fill: "backwards",
          pseudoElement: "::view-transition-new(fl-" + el.dataset.flId + ")",
        });
      } catch (_) { return; /* the browser animates no transition pseudo-element */ }
    }
  }

  const EASE = "cubic-bezier(.2,.8,.2,1)";
  const ENTER = [{ opacity: 0, transform: "scale(.92)" }, { opacity: 1, transform: "none" }];
  const LEAVE = [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "scale(.96)" }];

  // ENTRANCES are what a node's motion.enter asks for (RFC IR §4.8), in the
  // two properties of ENTER, which they replace. The core keeps only these
  // words.
  const ENTRANCES = {
    fade: [{ opacity: 0, transform: "none" }, { opacity: 1, transform: "none" }],
    rise: [{ opacity: 0, transform: "translateY(24px)" }, { opacity: 1, transform: "none" }],
    drop: [{ opacity: 0, transform: "translateY(-24px)" }, { opacity: 1, transform: "none" }],
    scale: [{ opacity: 0, transform: "scale(.6)" }, { opacity: 1, transform: "none" }],
    none: [{ opacity: 1, transform: "none" }, { opacity: 1, transform: "none" }],
  };
  function entrance(el) {
    const m = motions.get(el.dataset.flId);
    return m && typeof m.enter === "string" && own(ENTRANCES, m.enter) ? ENTRANCES[m.enter] : null;
  }

  // flip is morph where the browser has no view transitions: first, last,
  // invert, play for the nodes that stay; an entrance for the new ones; and
  // a fading copy where each removed one was.
  function flip(draw, ms) {
    const before = new Map();
    for (const [id, el] of els) if (el.isConnected) before.set(id, { el, rect: el.getBoundingClientRect() });
    draw();
    if (!root.animate) return;
    for (const b of before.values()) {
      // Only the top of a removed subtree: its descendants still have it as
      // their parent.
      if (!b.el.isConnected && !b.el.parentNode) ghost(b.el, b.rect, ms);
    }
    // Every place is read before any animation starts: a parent's
    // transform would move its children's rects.
    const nodes = [...root.querySelectorAll("[data-fl-id]")];
    const last = new Map(nodes.map((el) => [el, el.getBoundingClientRect()]));
    const moved = new Map(); // element -> [dx, dy] of each node that stays
    let i = 0;
    for (const el of nodes) {
      const b = before.get(el.dataset.flId);
      const up = el.parentElement && el.parentElement.closest("[data-fl-id]");
      if (!b || b.el !== el) {
        // An entering node inside another entering one comes in with it.
        // unless it asks for an entrance of its own.
        const own = b ? null : entrance(el);
        if (up && !moved.has(up) && !own) continue;
        el.animate(own || ENTER, { duration: ms, delay: Math.min(i++, 8) * 40, easing: own ? motionEasing() : EASE, fill: "backwards" });
        continue;
      }
      const now = last.get(el);
      // A node that loops is turned or scaled about its middle, so that is
      // what moves, and by translate: the browser would turn a transform.
      const loops = "flLoop" in el.dataset;
      const mid = loops ? 0.5 : 0;
      let dx = b.rect.left - now.left + mid * (b.rect.width - now.width), dy = b.rect.top - now.top + mid * (b.rect.height - now.height);
      moved.set(el, [dx, dy]);
      // A node moves with its parent: only its own part of the move is its.
      const p = up && moved.get(up);
      if (p) { dx -= p[0]; dy -= p[1]; }
      // A leaf resizes too; a container only moves, or its children would
      // stretch with it.
      const leaf = !loops && !el.querySelector("[data-fl-id]");
      const sx = leaf && now.width ? b.rect.width / now.width : 1;
      const sy = leaf && now.height ? b.rect.height / now.height : 1;
      if (Math.abs(dx) < 0.5 && Math.abs(dy) < 0.5 && Math.abs(sx - 1) < 0.01 && Math.abs(sy - 1) < 0.01) continue;
      if (loops) { el.animate([{ translate: `${dx}px ${dy}px` }, { translate: "0" }], { duration: ms, easing: EASE }); continue; }
      el.animate([{ transformOrigin: "0 0", transform: `translate(${dx}px, ${dy}px) scale(${sx}, ${sy})` },
                  { transformOrigin: "0 0", transform: "none" }], { duration: ms, easing: EASE });
    }
  }

  // ghost shows a removed node fading out where it was: a copy, inert and
  // out of the page's flow, with no frame or player in it (a copy would load
  // its component or clip again) and no form names (a copied radio button would
  // join the person's group).
  function ghost(el, rect, ms) {
    if (!rect.width || !rect.height) return;
    const g = el.tagName === "IFRAME" ? document.createElement("div") : el.cloneNode(true);
    for (const f of g.querySelectorAll("iframe, video, audio")) f.replaceWith(document.createElement("div"));
    // A copied canvas is blank.
    const drawn = el.querySelectorAll("canvas");
    g.querySelectorAll("canvas").forEach((c, i) => { if (drawn[i] && c.width && c.height) c.getContext("2d").drawImage(drawn[i], 0, 0); });
    for (const n of [g, ...g.querySelectorAll("[data-fl-id], [name], [id]")]) {
      n.removeAttribute("data-fl-id");
      n.removeAttribute("name");
      n.removeAttribute("id");
      n.style.viewTransitionName = "none";
    }
    g.inert = true;
    g.setAttribute("aria-hidden", "true");
    g.classList.add("fl-ghost");
    Object.assign(g.style, { left: rect.left + "px", top: rect.top + "px", width: rect.width + "px", height: rect.height + "px" });
    document.body.appendChild(g);
    // A copied drawing starts anew: it stands where the first one stood.
    const moved = el.querySelectorAll(".fl-drawing > svg");
    g.querySelectorAll(".fl-drawing > svg").forEach((d, i) => { d.setCurrentTime(moved[i].getCurrentTime()); d.pauseAnimations(); });
    const a = g.animate(LEAVE, { duration: ms * 0.7, easing: "ease-in", fill: "forwards" });
    a.onfinish = a.oncancel = () => g.remove();
  }

  // whole is fade and slide where the browser has no view transitions: the
  // old screen leaves, the page draws the new one, and it comes in. The
  // render is held for the first half; a newer revision draws it at once.
  function whole(kind, draw, ms) {
    if (!root.animate) return draw();
    const sign = isRTL() ? -1 : 1;
    const out = kind === "slide"
      ? [{ opacity: 1, transform: "none" }, { opacity: 0, transform: `translateX(${-sign * 40}%)` }]
      : [{ opacity: 1 }, { opacity: 0 }];
    const into = kind === "slide"
      ? [{ opacity: 0, transform: `translateX(${sign * 40}%)` }, { opacity: 1, transform: "none" }]
      : [{ opacity: 0 }, { opacity: 1 }];
    const leave = root.animate(out, { duration: ms / 2, easing: "ease-in", fill: "forwards" });
    let fired = false;
    const go = (animate) => {
      if (fired) return;
      fired = true;
      if (held === go) held = null;
      leave.cancel();
      draw();
      if (animate) root.animate(into, { duration: ms / 2, easing: EASE });
    };
    held = go;
    leave.onfinish = () => go(true);
    leave.oncancel = () => go(false);
  }

  // --- building -----------------------------------------------------------

  // build returns the node's element, the one it had when its id and type
  // are unchanged, and marks every id it used in keep.
  function build(node, keep) {
    keep.add(node.id);
    let el = els.get(node.id);
    if (!el || el.dataset.flType !== node.type) {
      el = create(node);
      el.dataset.flId = node.id;
      el.dataset.flType = node.type;
      el.style.viewTransitionName = "fl-" + node.id;
      els.set(node.id, el);
    }
    typeOf(node).update(el, bound(withHost(node)), keep);
    if (!componentType(node.type)) { nodeDesign(el, node); nodeMotion(el, node); }
    else { motions.delete(node.id); cues.delete(node.id); }
    claimMark(el, node);
    viewerMark(el, node);
    return el;
  }

  // viewerMark draws a viewer's controls off: the node types that post a
  // gesture or bound input. Tabs, sections, sorting, dialogs and the map
  // stay the person's own (RFC IH §6.5), so they are left as they are. A
  // form's own submit button goes off, not the form, so tabs and sections
  // inside it stay the viewer's to open. Run after claimMark, which sets
  // inert from the claim alone.
  const VIEWER_OFF = new Set(["choice", "button", "choices", "text_input", "number_input",
    "date_input", "slider", "toggle", "rating"]);
  function viewerMark(el, node) {
    if (node.type === "form") {
      // The form draws a new submit button on every update.
      const submit = el.querySelector(":scope > .fl-form-submit");
      if (submit && viewer) {
        submit.dataset.flViewerOff = "";
        submit.setAttribute("aria-disabled", "true");
        submit.inert = true;
      }
      return;
    }
    const off = viewer && VIEWER_OFF.has(node.type);
    if (off) {
      el.dataset.flViewerOff = "";
      el.setAttribute("aria-disabled", "true");
      el.inert = true;
    } else if ("flViewerOff" in el.dataset) {
      delete el.dataset.flViewerOff;
      el.removeAttribute("aria-disabled");
    }
  }

  // claimMark shows a node someone claimed (RFC IH §6.7): the runtime wrote
  // claimed_by on it, and its claim gestures are taken. The page cannot act
  // on them (inert); the core refuses them anyway (409 claimed).
  function claimMark(el, node) {
    const by = typeof node.claimed_by === "string" ? node.claimed_by : "";
    const locked = !!by && Object.values(node.on || {}).some((h) => h && h.claim);
    if (by) { el.dataset.flClaimed = ""; el.title = "Taken by " + by; }
    else if ("flClaimed" in el.dataset) { delete el.dataset.flClaimed; el.removeAttribute("title"); }
    if (locked) el.dataset.flClaimLocked = ""; else delete el.dataset.flClaimLocked;
    el.inert = locked;
  }

  // nodeDesign sets a node's own design choices (RFC HM Amendment 4,
  // §A4.8): each picks among the stylesheet's options, never a value. The
  // core has checked them; the page holds them to the same lists again.
  const NODE_VARIANTS = ["primary", "secondary", "ghost", "danger"];
  const NODE_SIZES = ["sm", "md", "lg"];
  const CARD_STYLES = ["flat", "outlined", "raised", "filled"];
  function nodeDesign(el, node) {
    const pick = (v, list) => (list.includes(v) ? v : null);
    const attr = (name, v) => { if (v) el.setAttribute(name, v); else el.removeAttribute(name); };
    attr("data-variant", node.type === "button" || node.type === "choice" ? pick(node.variant, NODE_VARIANTS) : null);
    attr("data-size", pick(node.size, NODE_SIZES));
    attr("data-style", node.type === "card" ? pick(node.style, CARD_STYLES) : null);
    const step = (v) => (Number.isInteger(v) && v >= 0 && v <= 12 ? `calc(var(--fl-space-unit, 4px) * ${v})` : "");
    const spaced = CONTAINERS.includes(node.type);
    const gap = spaced ? step(node.gap) : "", pad = spaced ? step(node.pad) : "";
    if (gap) el.style.gap = gap; else el.style.removeProperty("gap");
    if (pad) el.style.padding = pad; else el.style.removeProperty("padding");
  }
  const CONTAINERS = ["screen", "stack", "row", "grid", "card", "form"];

  // --- a node's own motion (RFC IR §4.8) ------------------------------------
  // enter is drawn with the transition (ENTRANCES), loop by the stylesheet
  // from data-fl-loop. attention plays when the value of cue changes: the
  // cue itself, or what the data holds at it when it is a pointer.

  const motions = new Map(); // node id -> its motion, for the nodes drawn
  const cues = new Map(); // node id -> the last value of its cue, as JSON
  const LOOPS = ["spin", "bob", "breathe"];
  // None grows past the node's box, which would make a full-width one
  // scroll the page. scale and translate add to a morph's transform.
  const ATTENTION = {
    pulse: [{ scale: 1 }, { scale: .93 }, { scale: 1 }, { scale: .93 }, { scale: 1 }],
    shake: [{ translate: "0" }, { translate: "-6px" }, { translate: "6px" }, { translate: "-6px" }, { translate: "6px" }, { translate: "0" }],
    glow: [{ boxShadow: "0 0 0 0 transparent" }, { boxShadow: "0 0 18px 4px var(--fl-accent)" }, { boxShadow: "0 0 0 0 transparent" }],
  };
  let loopsButton = null;

  // caughtUp: whether the page has the tree and the data since its stream
  // last opened. The runtime sends both at once then, and what changed
  // while the page was away plays nothing.
  const caughtUp = { tree: false, data: false };

  // The design's motion tokens. --fl-duration itself may hold a revision's
  // own ms.
  let designMs = DEFAULT_MS;
  function motionMs() { return designMs; }
  function motionEasing() {
    return getComputedStyle(document.documentElement).getPropertyValue("--fl-easing").trim() || EASE;
  }

  function nodeMotion(el, node) {
    const m = node.motion && typeof node.motion === "object" ? node.motion : null;
    if (m) motions.set(node.id, m); else motions.delete(node.id);
    // A dialog lies over the page: it does not loop.
    if (m && LOOPS.includes(m.loop) && node.type !== "dialog") el.dataset.flLoop = m.loop; else delete el.dataset.flLoop;
  }

  // settleMotion follows a new tree: it forgets the nodes that are gone,
  // plays what was cued, and shows the button that pauses the loops while
  // there are any.
  function settleMotion() {
    for (const id of [...motions.keys()]) if (!els.has(id)) motions.delete(id);
    for (const id of [...cues.keys()]) if (!motions.has(id)) cues.delete(id);
    playCues(!caughtUp.tree);
    drawnTree = tree;
    settleSounds();
    playTriggers(!caughtUp.data);
    caughtUp.tree = true;
    for (const p of sentPlays.splice(0)) playEffects(p.list, false, p.chained);
    const loops = [...motions.keys()].some((id) => "flLoop" in els.get(id).dataset);
    if (loops && !loopsButton) {
      const b = loopsButton = pageButton();
      const say = () => sayShell(b, "text", "flLoopsPaused" in document.documentElement.dataset ? "play_motion" : "pause_motion");
      b.className = "fl-loops-button";
      b.onclick = () => {
        const d = document.documentElement.dataset;
        if ("flLoopsPaused" in d) delete d.flLoopsPaused; else d.flLoopsPaused = "";
        say();
      };
      b.onblur = () => settleButton();
      say();
    }
    anyLoops = loops;
    settleButton();
  }

  // The page's own buttons, those that pause the loops and turn the sounds
  // off, share a corner.
  let pageButtons = null;
  function pageButton() {
    if (!pageButtons) {
      pageButtons = document.createElement("div");
      pageButtons.className = "fl-page-buttons";
      document.body.append(pageButtons);
    }
    const b = document.createElement("button");
    b.type = "button";
    pageButtons.append(b);
    return b;
  }

  // The button stays while it has the focus, which would else be lost.
  let anyLoops = false;
  function settleButton() {
    if (!loopsButton) return;
    loopsButton.hidden = !anyLoops && document.activeElement !== loopsButton;
    if (loopsButton.hidden) delete document.documentElement.dataset.flLoops; else document.documentElement.dataset.flLoops = "";
  }

  // quiet: the values are noted, and nothing plays.
  function playCues(quiet) {
    for (const [id, m] of motions) {
      if (!own(ATTENTION, String(m.attention))) { cues.delete(id); continue; }
      const now = typeof m.cue === "string" && m.cue[0] === "/" ? lookup(m.cue) : m.cue;
      // Data not here yet is no value: its arrival plays nothing.
      if (now === undefined || now === null) continue;
      const value = JSON.stringify(now), last = cues.get(id);
      cues.set(id, value);
      if (!quiet && last !== undefined && last !== value) playAttention(id, m.attention);
    }
  }

  // playAttention says whether it started: a node that is not on the screen,
  // or is moving already, takes none.
  function playAttention(id, kind) {
    let el = els.get(id);
    if (!el || !el.animate || reducedMotion()) return false;
    if (el.classList.contains("fl-dialog")) el = el.firstElementChild;
    // One at a time, so a cue that changes many times a second does not
    // make the node flash.
    if (el.getAnimations().some((a) => a.id === "fl-attention") || !el.getClientRects().length) return false;
    // A moved box would hold an open dialog inside itself.
    if (kind !== "glow" && el.querySelector(".fl-dialog")) return false;
    // Never so short that a node cued again and again flashes.
    const ms = motionMs();
    if (!ms) return false;
    el.animate(ATTENTION[kind], { id: "fl-attention", duration: Math.max(600, ms * 2), easing: motionEasing() });
    return true;
  }

  // --- effects (RFC IR Amendment 2, §11) ------------------------------------
  // A list the page plays by itself: at a person's own gesture (send), or
  // when the data changes as a node's when says. An item whose node this
  // page does not show plays nothing.

  // Of the ten a second, what a person's own gesture does not start takes at
  // most seven: a busy feed leaves room for the answer to a press.
  const EFFECTS_A_SECOND = 10, OTHERS_A_SECOND = 7, TRIGGER_MS = 1000;
  const played = []; // when the last effects played
  const triggers = new Map(); // a when entry -> { value, at }
  const skipped = new Set(); // the nodes whose effects a snapshot left out
  let drawnTree = null; // the tree the page's elements show

  // playEffects says whether any of the list played or is to play later.
  // chained: a lottie's complete, here or on another person's page, started them, so one they play sends no
  // complete of its own, or two could go on for ever.
  function playEffects(list, gesture, chained) {
    let some = false;
    if (!Array.isArray(list)) return some;
    for (const e of list.slice(0, 8)) {
      if (!e || typeof e !== "object") continue;
      const wait = Math.min(Number(e.delay_ms) || 0, 5000);
      if (wait > 0) setTimeout(() => playEffect(e, gesture, chained), wait);
      if (wait > 0 || playEffect(e, gesture, chained)) some = true;
    }
    return some;
  }

  // playSent plays a list that came over the stream. One may name a node of
  // the revision just before it, which a transition draws a little later.
  const sentPlays = [];
  function playSent(list, chained) {
    if (drawnTree === tree) playEffects(list, false, chained);
    else if (sentPlays.length < 10) sentPlays.push({ list, chained });
  }

  function playEffect(e, gesture, chained) {
    let play;
    if (typeof e.sound === "string") play = sounds.has(e.sound) && (() => playSound(e));
    else if (typeof e.lottie === "string") play = lotties.has(e.lottie) && (() => playLottie(e, chained));
    else play = own(ATTENTION, String(e.attention)) && els.has(e.motion) && (() => playAttention(e.motion, e.attention));
    if (!play) return false;
    const now = performance.now();
    while (played.length && now - played[0] >= 1000) played.shift();
    if (played.length >= (gesture ? EFFECTS_A_SECOND : OTHERS_A_SECOND) || !play()) return false;
    played.push(now);
    return true;
  }

  // --- sounds (RFC IR Amendment 2, §11) --------------------------------------
  // A sound node's file is fetched once, one after another so that they take
  // one connection, and held decoded: a press plays it at once. The browser
  // lets a page sound only once the person has clicked or typed on it, so
  // what no gesture of theirs started is dropped before that, never kept for
  // later. The person turns the sounds off with the page's button; the
  // client, told of it, may keep the choice for the next time.

  const MAX_SOUND_S = 60, SOUND_LATE_MS = 400, SOUND_WAIT_MS = 20000, SOUND_RETRY_MS = 5000;
  const sounds = new Map(); // node id -> { url, volume, buffer, source, and how its loading goes }
  let soundQueue = Promise.resolve(), soundOut = null, muted = false, hostMuted = null, muteButton = null, touched = false;
  for (const t of ["pointerdown", "keydown"]) document.addEventListener(t, (e) => { if (e.isTrusted) touched = true; }, true);

  function volumeOf(v, or) { return typeof v === "number" && v >= 0 && v <= 1 ? v : or; }

  function holdSound(node) {
    const url = sourceURL(node.src), had = sounds.get(node.id), volume = volumeOf(node.volume, .8);
    if (had && had.url === url) { had.volume = volume; return; }
    if (had) hush(had);
    const s = { url, volume, buffer: null, source: null, tries: 0, next: 0, asked: false };
    sounds.set(node.id, s);
    askSound(node.id, s);
  }

  // askSound loads a sound the page does not hold. One that could not be
  // loaded, as its file is not there yet or the page is refused for now
  // (429), is asked for once more by itself, and after that when the page
  // draws a new tree or an effect names it, less and less often.
  function askSound(id, s) {
    if (!s.url || snapshotMode || s.buffer || s.asked || performance.now() < s.next) return;
    s.asked = true;
    soundQueue = soundQueue.then(() => loadSound(id, s));
  }

  async function loadSound(id, s) {
    if (sounds.get(id) !== s) return;
    try {
      const res = await fetch(s.url + "?as=sound", { credentials: "same-origin", signal: AbortSignal.timeout(SOUND_WAIT_MS) });
      if (!res.ok) throw new Error("sound " + res.status);
      // Decoded with no output of its own: that needs no gesture.
      const buffer = await new OfflineAudioContext(1, 1, 44100).decodeAudioData(await res.arrayBuffer());
      if (buffer.duration > MAX_SOUND_S) return; // and is not asked for again
      if (sounds.get(id) === s) s.buffer = buffer;
    } catch (_) { /* silent, for now */ }
    s.asked = false;
    if (s.buffer) return;
    const wait = Math.min(SOUND_RETRY_MS * 2 ** s.tries, 60000);
    s.next = performance.now() + wait;
    if (!s.tries++) setTimeout(() => { if (sounds.get(id) === s) askSound(id, s); }, wait + 50);
  }

  function hush(s) {
    if (s.source) try { s.source.stop(); } catch (_) { /* it has ended */ }
    s.source = null;
  }

  // settleSounds follows a new tree: the button is there while it has sounds.
  function settleSounds() {
    for (const [id, s] of [...sounds]) if (!els.has(id) || els.get(id).dataset.flType !== "sound") { hush(s); sounds.delete(id); } else askSound(id, s);
    const any = sounds.size > 0 && !snapshotMode;
    if (any && !muteButton) {
      const b = muteButton = pageButton();
      b.className = "fl-mute-button";
      b.onclick = () => { setMuted(!muted); toHost({ fluidHost: 1, type: "mute", muted }); };
      b.onblur = () => settleSounds();
      setMuted(muted);
    }
    if (!muteButton) return;
    muteButton.hidden = !any && document.activeElement !== muteButton;
    if (muteButton.hidden) delete document.documentElement.dataset.flSounds; else document.documentElement.dataset.flSounds = "";
  }

  function setMuted(to) {
    muted = to;
    if (muted) for (const s of sounds.values()) hush(s);
    if (muteButton) sayShell(muteButton, "text", muted ? "sounds_on" : "sounds_off");
  }

  // playSound says whether the sound plays. One that plays already starts over.
  function playSound(e) {
    const s = sounds.get(e.sound);
    if (!s.buffer) askSound(e.sound, s);
    if (muted || !s.buffer) return false;
    // Asked of a gesture too: a clip that ends by itself is one.
    if (!(navigator.userActivation ? navigator.userActivation.hasBeenActive : touched)) return false;
    try { soundOut = soundOut || new AudioContext(); } catch (_) { return false; }
    const start = () => {
      hush(s);
      const source = s.source = soundOut.createBufferSource(), gain = soundOut.createGain();
      source.buffer = s.buffer;
      gain.gain.value = volumeOf(e.volume, s.volume);
      source.connect(gain).connect(soundOut.destination);
      source.onended = () => { gain.disconnect(); if (s.source === source) s.source = null; };
      source.start();
    };
    if (soundOut.state === "running") { start(); return true; }
    const at = performance.now();
    soundOut.resume().then(() => { if (!muted && sounds.get(e.sound) === s && performance.now() - at < SOUND_LATE_MS) start(); }, () => {});
    return true;
  }

  // eachTrigger calls f with each when entry of the tree, its key and its
  // value now; null in the data is no value, as for a cue.
  function eachTrigger(f) {
    const live = new Set();
    (function walk(n) {
      if (!n) return;
      if (Array.isArray(n.when) && !componentType(n.type)) {
        for (const w of n.when) {
          if (!w || typeof w !== "object") continue;
          let key = JSON.stringify([n.id, w.path, w.on, w.value]);
          if (live.has(key)) key += "+"; // a node has two at most
          live.add(key);
          const now = lookup(w.path);
          f(w, key, now === null ? undefined : now);
        }
      }
      for (const c of n.children || []) walk(c);
    })(tree);
    return live;
  }

  // noteTriggers takes the values that the entries a new tree brings start
  // from: those held as it came, not those there when it is drawn.
  function noteTriggers() {
    eachTrigger((w, key, now) => {
      if (!triggers.has(key)) triggers.set(key, { value: JSON.stringify(now), at: -TRIGGER_MS });
    });
  }

  // playTriggers plays each when entry whose value changed as it asks since
  // the last look. A value the data did not hold before is no change, though
  // it may be the one equals waits for.
  function playTriggers(quiet) {
    const due = [];
    const live = eachTrigger((w, key, now) => {
      const value = JSON.stringify(now), before = triggers.get(key);
      const t = { value, at: before ? before.at : -TRIGGER_MS };
      triggers.set(key, t);
      if (quiet || !before || before.value === value) return;
      const was = before.value === undefined ? undefined : JSON.parse(before.value);
      const fires = w.on === "equals" ? value === JSON.stringify(w.value)
        : was === undefined || now === undefined ? false
        : w.on === "change" ? true
        : typeof now !== "number" || typeof was !== "number" ? false
        : w.on === "rise" ? now > was : w.on === "fall" && now < was;
      if (fires && performance.now() - t.at >= TRIGGER_MS) due.push({ t, effects: w.effects });
    });
    // The one that played longest ago goes first, so that on a busy page
    // each gets its turn; one that found no room keeps its place.
    for (const d of due.sort((a, b) => a.t.at - b.t.at)) if (playEffects(d.effects, false)) d.t.at = performance.now();
    for (const key of [...triggers.keys()]) if (!live.has(key)) triggers.delete(key);
  }

  function create(node) {
    return typeOf(node).create(node);
  }

  function typeOf(node) {
    return componentType(node.type) ? component : (types[node.type] || types.text);
  }

  // setChildren puts kids in el in order, moving only what must move: a
  // frame that is moved reloads, and a custom component's frame should keep
  // its state while its siblings change.
  function setChildren(el, kids) {
    const want = new Set(kids);
    for (const c of [...el.childNodes]) if (!want.has(c)) el.removeChild(c);
    kids.forEach((k, i) => { const at = el.childNodes[i]; if (at !== k) el.insertBefore(k, at || null); });
  }

  function container(tag, cls) {
    return {
      create: () => { const el = document.createElement(tag); el.className = cls; return el; },
      update: (el, node, keep) => { setChildren(el, (node.children || []).map((c) => build(c, keep))); },
    };
  }

  function str(v) { return v === undefined || v === null ? "" : String(v); }
  function handler(node, gesture) { const h = (node.on || {})[gesture]; return h && h.event ? h : null; }

  const types = {
    screen: container("section", "fl-screen"),
    stack: container("div", "fl-stack"),
    row: container("div", "fl-row"),
    grid: {
      create: () => { const el = document.createElement("div"); el.className = "fl-grid"; return el; },
      update: (el, node, keep) => {
        const cols = Number.isInteger(node.columns) ? Math.min(Math.max(node.columns, 1), 6) : 2;
        el.style.setProperty("--fl-cols", String(cols));
        setChildren(el, (node.children || []).map((c) => build(c, keep)));
      },
    },
    gallery: { create: createGallery, update: drawGallery },
    card: {
      create: () => { const el = document.createElement("div"); el.className = "fl-card"; return el; },
      update: (el, node, keep) => {
        const kids = [];
        if (node.title) { const h = document.createElement("p"); h.className = "fl-card-title"; h.textContent = str(node.title); kids.push(h); }
        for (const c of node.children || []) kids.push(build(c, keep));
        setChildren(el, kids);
      },
    },
    form: {
      create: () => { const el = document.createElement("form"); el.className = "fl-form"; el.noValidate = true; return el; },
      update: (el, node, keep) => {
        // The page's sandbox has no allow-forms, so the browser blocks a
        // native submission before any submit event fires. The form is
        // sent from its button's click and from Enter in its fields, never
        // through the browser's submission: the button is type "button", so
        // the form has no default button and Enter submits nothing natively.
        const submit = document.createElement("button");
        submit.type = "button";
        submit.className = "fl-button fl-form-submit";
        submit.textContent = str(node.submit_label) || "Send";
        setChildren(el, [...(node.children || []).map((c) => build(c, keep)), submit]);
        const sendForm = () => {
          const h = handler(node, "submit");
          if (!h) return;
          const value = {};
          for (const k of bindsUnder(node)) if (k in local) value[k] = local[k];
          send(node, h, value, hasBoundDate(node) ? pageZone() : "");
        };
        submit.onclick = (e) => { if (e.isTrusted) sendForm(); };
        el.onkeydown = (e) => {
          // Enter in a single-line field, as a browser's implicit
          // submission would, and Ctrl/Cmd+Enter in a multi-line one; a
          // field that sends its own submit has already taken the key
          // (defaultPrevented), and an inner form's field is that form's.
          if (!e.isTrusted || e.key !== "Enter" || e.defaultPrevented || e.isComposing) return;
          const t = e.target;
          if (!t || t.closest("form") !== el) return;
          const line = t.tagName === "INPUT" && SUBMITTING_INPUTS.includes(t.type);
          const area = t.tagName === "TEXTAREA" && (e.ctrlKey || e.metaKey);
          if (!line && !area) return;
          e.preventDefault();
          sendForm();
        };
        el.onsubmit = (e) => { e.preventDefault(); };
      },
    },
    text: {
      create: () => { const el = document.createElement("p"); el.className = "fl-text"; return el; },
      update: (el, node) => { el.textContent = str(node.text); if (node.tone) el.dataset.tone = str(node.tone); else delete el.dataset.tone; },
    },
    heading: {
      create: (node) => {
        const level = [1, 2, 3].includes(node.level) ? node.level : 2;
        const el = document.createElement("h" + level); el.className = "fl-heading"; return el;
      },
      update: (el, node) => { el.textContent = str(node.text); },
    },
    markdown: {
      create: () => { const el = document.createElement("div"); el.className = "fl-markdown"; return el; },
      update: (el, node) => { el.replaceChildren(...markdown(str(node.text))); },
    },
    video: { create: createClip, update: updateClip },
    audio: { create: createClip, update: updateClip },
    // Drawn as nothing: an effect plays it.
    sound: { create: () => { const el = document.createElement("span"); el.hidden = true; return el; }, update: (el, node) => holdSound(node) },
    lottie: { create: createLottie, update: updateLottie },
    image: {
      create: () => { const el = document.createElement("figure"); el.className = "fl-image"; el.style.margin = "0"; return el; },
      update: (el, node) => {
        // The same picture keeps its element, so a patch to the caption or
        // the layout does not blank a loaded picture and flash its poster.
        const key = JSON.stringify([node.src, node.poster, node.svg, node.file, node.emoji, node.alt, reducedMotion()]);
        if (el.dataset.flPicture !== key) {
          releaseMoving(el);
          el.replaceChildren(picture(node));
          watchPicture(el, node);
          el.dataset.flPicture = key;
        } else {
          el.querySelector(":scope > figcaption")?.remove();
        }
        imageLayout(el, node);
        if (node.caption) {
          const cap = document.createElement("figcaption");
          cap.className = "fl-image-caption"; cap.textContent = str(node.caption);
          el.appendChild(cap);
        }
      },
    },
    progress: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-progress"; el.setAttribute("role", "progressbar");
        el.appendChild(document.createElement("span")); return el;
      },
      update: (el, node) => {
        const max = Number(node.max) > 0 ? Number(node.max) : 1;
        const v = Math.min(Math.max(Number(node.value) || 0, 0), max);
        el.firstChild.style.width = (100 * v / max) + "%";
        el.setAttribute("aria-valuenow", String(v)); el.setAttribute("aria-valuemax", String(max));
      },
    },
    badge: {
      create: () => { const el = document.createElement("span"); el.className = "fl-badge"; return el; },
      update: (el, node) => { el.textContent = str(node.text); if (node.tone) el.dataset.tone = str(node.tone); else delete el.dataset.tone; },
    },
    thinking: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-thinking";
        const s = document.createElement("span"); s.className = "fl-spinner";
        el.append(s, document.createElement("span")); return el;
      },
      update: (el, node) => { el.lastChild.textContent = str(node.text) || "Thinking…"; },
    },
    toast: {
      create: () => { const el = document.createElement("span"); el.hidden = true; return el; },
      update: (el, node) => { if (node.text) toast(str(node.text)); },
    },
    choice: {
      create: () => { const el = document.createElement("button"); el.type = "button"; el.className = "fl-choice"; return el; },
      update: (el, node) => {
        const kids = [];
        if (node.emoji) { const e = document.createElement("span"); e.className = "fl-emoji"; e.textContent = str(node.emoji); kids.push(e); }
        kids.push(document.createTextNode(str(node.label)));
        el.replaceChildren(...kids);
        el.setAttribute("aria-pressed", node.selected ? "true" : "false");
        el.disabled = !!node.disabled;
        el.onclick = (e) => { if (!e.isTrusted) return; const h = handler(node, "press"); if (h) send(node, h, node.value); };
      },
    },
    button: {
      create: () => { const el = document.createElement("button"); el.type = "button"; el.className = "fl-button"; return el; },
      update: (el, node) => {
        el.textContent = str(node.label);
        // A variant picks the look itself; primary is the design's main
        // action, as tone primary is (§A4.8).
        const tone = node.variant ? (node.variant === "primary" ? "primary" : "") : str(node.tone);
        if (tone) el.dataset.tone = tone; else delete el.dataset.tone;
        el.disabled = !!node.disabled;
        el.onclick = (e) => { if (!e.isTrusted) return; const h = handler(node, "press"); if (h) send(node, h, null); };
      },
    },
    choices: {
      create: () => { const el = document.createElement("fieldset"); el.className = "fl-choices"; return el; },
      update: (el, node) => {
        // RFC HM Amendment 5, §A5.3: a list (radios or checkboxes, the
        // default), a dropdown (a select) or a segmented row (radios).
        const shown = ["list", "dropdown", "segmented"].includes(node.display) ? node.display : "list";
        if (el.dataset.display !== shown) { el.replaceChildren(); el.dataset.display = shown; }
        if (node.label) el.setAttribute("aria-label", str(node.label)); else el.removeAttribute("aria-label");
        if (shown === "dropdown") { drawDropdown(el, node); return; }
        const multi = !!node.multiple && shown === "list";
        const group = "fl-" + node.id;
        const current = node.bind && node.bind in local ? local[node.bind] : (multi ? [] : undefined);
        const opts = Array.isArray(node.options) ? node.options : [];
        el.replaceChildren(...opts.map((o, i) => {
          const label = document.createElement("label");
          const input = document.createElement("input");
          input.type = multi ? "checkbox" : "radio";
          input.name = group;
          input.checked = multi ? Array.isArray(current) && current.some((c) => same(c, o.value)) : same(current, o.value);
          input.onchange = (e) => {
            if (!e.isTrusted) return;
            const picked = [...el.querySelectorAll("input")].map((x, j) => (x.checked ? opts[j].value : undefined)).filter((v) => v !== undefined);
            const value = multi ? picked : opts[i].value;
            bindValue(node, value);
            const h = handler(node, "change");
            if (h) send(node, h, value);
          };
          const span = document.createElement("span");
          span.textContent = str(o.label !== undefined ? o.label : o.value);
          label.append(input, span);
          return label;
        }));
      },
    },
    text_input: {
      create: () => {
        const label = document.createElement("label"); label.className = "fl-field";
        label.append(document.createElement("span"), document.createElement("input"));
        return label;
      },
      update: (el, node) => {
        el.firstChild.textContent = str(node.label);
        // multiline may change under the same id: the field is replaced,
        // the node's element kept.
        const tag = node.multiline ? "TEXTAREA" : "INPUT";
        if (el.lastChild.tagName !== tag) el.replaceChild(document.createElement(tag.toLowerCase()), el.lastChild);
        const input = el.lastChild;
        if (input.tagName === "INPUT") input.type = "text";
        else input.rows = Number.isInteger(node.rows) && node.rows >= 2 && node.rows <= 20 ? node.rows : 3;
        input.placeholder = str(node.placeholder);
        input.maxLength = Number.isInteger(node.max_length) ? node.max_length : 2000;
        if (document.activeElement !== input) input.value = node.bind && node.bind in local ? str(local[node.bind]) : str(node.value);
        input.oninput = (e) => { if (e.isTrusted) bindValue(node, input.value); };
        input.onchange = (e) => { if (!e.isTrusted) return; const h = handler(node, "change"); if (h) send(node, h, input.value); };
        input.onkeydown = (e) => {
          // Enter sends a single line; a multi-line field takes Enter as a
          // new line and sends on Ctrl/Cmd+Enter.
          if (!e.isTrusted || e.key !== "Enter" || e.isComposing || (node.multiline && !e.ctrlKey && !e.metaKey)) return;
          const h = handler(node, "submit");
          if (h) { e.preventDefault(); send(node, h, input.value); }
        };
      },
    },
    number_input: {
      create: () => {
        const label = document.createElement("label"); label.className = "fl-field";
        const box = document.createElement("span"); box.className = "fl-number";
        const input = document.createElement("input"); input.type = "number";
        const unit = document.createElement("span"); unit.className = "fl-unit";
        box.append(input, unit);
        label.append(document.createElement("span"), box);
        return label;
      },
      update: (el, node) => drawNumberInput(el, node),
    },
    date_input: {
      create: () => {
        const label = document.createElement("label"); label.className = "fl-field";
        label.append(document.createElement("span"), document.createElement("input"));
        return label;
      },
      update: (el, node) => drawDateInput(el, node),
    },
    slider: {
      create: () => {
        const label = document.createElement("label"); label.className = "fl-field";
        const input = document.createElement("input"); input.type = "range";
        label.append(document.createElement("span"), input); return label;
      },
      update: (el, node) => {
        el.firstChild.textContent = str(node.label);
        const input = el.lastChild;
        input.min = str(node.min !== undefined ? node.min : 0);
        input.max = str(node.max !== undefined ? node.max : 100);
        input.step = str(node.step !== undefined ? node.step : 1);
        if (document.activeElement !== input && node.bind && node.bind in local) input.value = str(local[node.bind]);
        input.oninput = (e) => { if (e.isTrusted) bindValue(node, Number(input.value)); };
        input.onchange = (e) => { if (!e.isTrusted) return; const h = handler(node, "change"); if (h) send(node, h, Number(input.value)); };
      },
    },
    toggle: {
      create: () => {
        const label = document.createElement("label"); label.className = "fl-toggle";
        const input = document.createElement("input"); input.type = "checkbox";
        label.append(input, document.createElement("span")); return label;
      },
      update: (el, node) => {
        const input = el.firstChild;
        el.lastChild.textContent = str(node.label);
        // A switch (the default) or a plain checkbox (§A5.3): one native
        // checkbox either way, a switch announced as one.
        const shown = node.display === "checkbox" ? "checkbox" : "switch";
        el.dataset.display = shown;
        if (shown === "switch") input.setAttribute("role", "switch"); else input.removeAttribute("role");
        input.checked = node.bind && node.bind in local ? !!local[node.bind] : !!node.value;
        input.onchange = (e) => {
          if (!e.isTrusted) return;
          bindValue(node, input.checked);
          const h = handler(node, "change");
          if (h) send(node, h, input.checked);
        };
      },
    },
    stat: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-stat";
        const label = document.createElement("span"); label.className = "fl-stat-label";
        const value = document.createElement("span"); value.className = "fl-stat-value";
        const delta = document.createElement("span"); delta.className = "fl-stat-delta";
        const spark = svg("svg", { class: "fl-stat-spark", viewBox: "0 0 100 24", preserveAspectRatio: "none", "aria-hidden": "true" });
        spark.appendChild(svg("polyline", {}));
        el.append(label, value, delta, spark);
        return el;
      },
      update: (el, node) => {
        const [label, value, delta, spark] = el.children;
        label.textContent = str(node.label);
        label.hidden = !node.label;
        countTo(value, node.value, node.format);
        drawDelta(delta, node);
        drawSpark(spark, node.spark);
      },
    },
    gauge: {
      create: () => { const el = document.createElement("div"); el.className = "fl-gauge"; el.setAttribute("role", "meter"); return el; },
      update: (el, node) => drawGauge(el, node),
    },
    clock: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-clock";
        const label = document.createElement("span"); label.className = "fl-clock-label";
        const time = document.createElement("span"); time.className = "fl-clock-time";
        el.append(label, time);
        return el;
      },
      update: (el, node) => {
        el.firstChild.textContent = str(node.label);
        el.firstChild.hidden = !node.label;
        const mode = ["time", "countdown", "elapsed"].includes(node.mode) ? node.mode : "time";
        el.dataset.mode = mode;
        drawn(el).clock = { mode, at: typeof node.at === "string" ? Date.parse(node.at) : NaN, tz: typeof node.tz === "string" ? node.tz : "" };
        tickClock(el);
        clocks.add(el);
        if (!clockTimer) clockTimer = setInterval(tickClocks, 1000);
      },
    },
    chart: {
      create: () => buildChart(),
      update: (el, node) => drawChart(el, node),
    },
    table: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-table-wrap";
        const table = document.createElement("table"); table.className = "fl-table";
        table.append(document.createElement("caption"), document.createElement("thead"), document.createElement("tbody"));
        el.appendChild(table);
        return el;
      },
      update: (el, node) => drawTable(el, node),
    },
    theme_switch: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-theme-switch";
        const label = document.createElement("span"); label.className = "fl-theme-switch-label";
        const opts = document.createElement("div"); opts.className = "fl-theme-switch-options"; opts.setAttribute("role", "radiogroup");
        el.append(label, opts);
        return el;
      },
      update: (el, node) => drawThemeSwitch(el, node),
    },
    map: {
      create: () => buildMap(),
      update: (el, node) => drawMap(el, node),
    },
    // RFC HM Amendment 5, §A5.4: layout.
    tabs: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-tabs";
        const list = document.createElement("div"); list.className = "fl-tablist"; list.setAttribute("role", "tablist");
        el.appendChild(list);
        return el;
      },
      update: (el, node, keep) => drawTabs(el, node, keep),
    },
    section: {
      create: () => {
        const el = document.createElement("details"); el.className = "fl-section";
        const summary = document.createElement("summary"); summary.dataset.flPart = "summary";
        el.appendChild(summary);
        return el;
      },
      update: (el, node, keep) => drawSection(el, node, keep),
    },
    dialog: {
      create: () => buildDialog(),
      update: (el, node, keep) => drawDialog(el, node, keep),
    },
    divider: {
      create: () => { const el = document.createElement("hr"); el.className = "fl-divider"; return el; },
      update: (el, node) => {
        const s = layoutStep(node.spacing);
        if (s) el.style.marginBlock = s; else el.style.removeProperty("margin-block");
      },
    },
    spacer: {
      create: () => { const el = document.createElement("div"); el.className = "fl-spacer"; el.setAttribute("aria-hidden", "true"); return el; },
      update: (el, node) => { el.style.setProperty("--fl-spacer", layoutStep(Number.isInteger(node.size) ? node.size : 4) || "0px"); },
    },
    // RFC HM Amendment 5, §A5.5 and §A5.6: data, lists and feedback.
    list: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-list";
        const label = document.createElement("p"); label.className = "fl-list-label";
        el.append(label, document.createElement("ul"));
        return el;
      },
      update: (el, node) => drawList(el, node),
    },
    rating: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-rating";
        const label = document.createElement("span"); label.className = "fl-rating-label";
        const stars = document.createElement("div"); stars.className = "fl-stars"; stars.setAttribute("role", "radiogroup");
        el.append(label, stars);
        return el;
      },
      update: (el, node) => drawRating(el, node),
    },
    stepper: {
      create: () => {
        const el = document.createElement("div"); el.className = "fl-stepper";
        const status = document.createElement("p"); status.className = "fl-stepper-status";
        el.append(status, document.createElement("ol"));
        return el;
      },
      update: (el, node) => drawStepper(el, node),
    },
  };

  // --- layout (RFC HM Amendment 5, §A5.4) ---------------------------------
  // Switching a tab, folding a section and closing a dialog are the page's
  // own, at once. What the person did stays across redraws for as long as
  // the stored prop it began from is unchanged; a new value is drawn, the
  // agent's word. Each tree the page is given is noted as it comes (show),
  // not as it is drawn: two revisions drawn as one (a view transition takes
  // the newest tree) still count as two, so a dialog the core closed and
  // the agent opened again is drawn open.
  // A rating's value is the page's own the same way (§A5.6), once the
  // person has picked one.
  const OWN_PROPS = { tabs: "selected", section: "open", dialog: "open", rating: "value" };
  const owned = new Map(); // "type:id" -> {stored, value}

  function ownInitial(n) {
    if (n.type === "tabs") return Number.isInteger(n.selected) ? n.selected : 0;
    if (n.type === "rating") return ratingValue(n, n.value) ? n.value : 0;
    return n.open === true;
  }

  function noteOwn(t) {
    (function walk(n) {
      if (!n || typeof n !== "object") return;
      const prop = OWN_PROPS[n.type];
      if (prop) {
        const key = n.type + ":" + n.id;
        const e = owned.get(key);
        if (!e || !same(e.stored, n[prop])) owned.set(key, { stored: n[prop], value: ownInitial(n) });
      }
      (Array.isArray(n.children) ? n.children : []).forEach(walk);
    })(t);
  }

  // pageOwn is the page's own value of a layout node's prop.
  function pageOwn(node) {
    const key = node.type + ":" + node.id;
    if (!owned.has(key)) owned.set(key, { stored: node[OWN_PROPS[node.type]], value: ownInitial(node) });
    return owned.get(key);
  }

  // layoutStep is a divider's spacing or a spacer's size, steps of the
  // design's space unit as gap and pad are; "" when it is no step.
  function layoutStep(v) {
    return Number.isInteger(v) && v >= 0 && v <= 12 ? `calc(var(--fl-space-unit, 4px) * ${v})` : "";
  }

  // drawTabs draws the ARIA tabs pattern: a tab per panel, the selected
  // one in the tab order, arrow keys (mirrored right to left), Home and
  // End moving the pick with the focus. Each panel is a wrapper the tabs
  // own around the child's element, so a child moved out of the tabs
  // carries no role or hidden of theirs.
  function drawTabs(el, node, keep) {
    const kids = Array.isArray(node.children) ? node.children.slice(0, 12) : [];
    const own = pageOwn(node);
    if (!(own.value >= 0 && own.value < kids.length)) own.value = 0;
    const st = drawn(el);
    if (!st.panels) st.panels = new Map();
    const list = el.firstChild;
    if (node.label) list.setAttribute("aria-label", str(node.label)); else list.removeAttribute("aria-label");
    const tabs = kids.map((c, i) => {
      const b = list.children[i] || document.createElement("button");
      b.type = "button"; b.className = "fl-tab"; b.dataset.flPart = "tab"; b.setAttribute("role", "tab");
      b.id = "fl-tab-" + node.id + "-" + i;
      b.textContent = str(c.label);
      b.onclick = (e) => { if (e.isTrusted) choose(i, false); };
      return b;
    });
    setChildren(list, tabs);
    const panels = kids.map((c, i) => {
      let p = st.panels.get(c.id);
      if (!p) { p = document.createElement("div"); p.className = "fl-tabpanel"; p.setAttribute("role", "tabpanel"); st.panels.set(c.id, p); }
      p.id = "fl-tabpanel-" + node.id + "-" + c.id;
      tabs[i].setAttribute("aria-controls", p.id);
      p.setAttribute("aria-labelledby", tabs[i].id);
      setChildren(p, [build(c, keep)]);
      return p;
    });
    for (const id of [...st.panels.keys()]) if (!kids.some((c) => c.id === id)) st.panels.delete(id);
    setChildren(el, [list, ...panels]);
    const mark = () => {
      tabs.forEach((b, i) => {
        const on = i === own.value;
        b.setAttribute("aria-selected", on ? "true" : "false");
        b.tabIndex = on ? 0 : -1;
        panels[i].hidden = !on;
      });
    };
    const choose = (i, focus) => {
      if (focus) tabs[i].focus();
      if (i === own.value) return;
      own.value = i;
      mark();
      const h = handler(node, "change");
      if (h) send(node, h, i);
    };
    list.onkeydown = (e) => {
      if (!e.isTrusted || !tabs.length) return;
      const at = tabs.indexOf(document.activeElement);
      if (at < 0) return;
      const fwd = isRTL() ? "ArrowLeft" : "ArrowRight", back = isRTL() ? "ArrowRight" : "ArrowLeft";
      let to = -1;
      if (e.key === fwd) to = (at + 1) % tabs.length;
      else if (e.key === back) to = (at - 1 + tabs.length) % tabs.length;
      else if (e.key === "Home") to = 0;
      else if (e.key === "End") to = tabs.length - 1;
      if (to < 0) return;
      e.preventDefault();
      choose(to, true);
    };
    mark();
  }

  // drawSection draws a native details: its summary folds it, by mouse and
  // by keyboard, with no event.
  function drawSection(el, node, keep) {
    const summary = el.firstChild;
    summary.textContent = str(node.title);
    const own = pageOwn(node);
    if (el.open !== own.value) el.open = own.value;
    el.ontoggle = () => { own.value = el.open; };
    setChildren(el, [summary, ...(node.children || []).map((c) => build(c, keep))]);
  }

  // A dialog is part of the page: drawn inside it, over it, in the page's
  // look, never the browser's (no window.alert, confirm or prompt, no
  // native dialog's top layer). It sits within the page and the surface's
  // frame around it, with a margin on every side and a backdrop the page
  // shows through, so it cannot pass for a browser or system prompt. While
  // open it holds the focus; Escape or its close button closes it at once,
  // sends dismiss, and gives the focus back.
  function buildDialog() {
    const el = document.createElement("div"); el.className = "fl-dialog"; el.hidden = true;
    const panel = document.createElement("div"); panel.className = "fl-dialog-panel";
    panel.setAttribute("role", "dialog"); panel.setAttribute("aria-modal", "true"); panel.tabIndex = -1;
    const head = document.createElement("div"); head.className = "fl-dialog-head";
    const title = document.createElement("p"); title.className = "fl-dialog-title";
    const close = document.createElement("button"); close.type = "button"; close.className = "fl-dialog-close";
    close.dataset.flPart = "close"; close.dataset.flText = "close";
    const mark = document.createElement("span"); mark.setAttribute("aria-hidden", "true"); mark.textContent = "×";
    close.appendChild(mark);
    head.append(title, close);
    const body = document.createElement("div"); body.className = "fl-dialog-body";
    panel.append(head, body);
    el.appendChild(panel);
    return el;
  }

  function drawDialog(el, node, keep) {
    const st = drawn(el);
    st.node = node;
    const panel = el.firstChild;
    const [head, body] = panel.children;
    const [title, close] = head.children;
    title.textContent = str(node.title);
    title.hidden = !node.title;
    title.id = "fl-dialog-title-" + node.id;
    if (node.title) panel.setAttribute("aria-labelledby", title.id); else panel.removeAttribute("aria-labelledby");
    close.setAttribute("aria-label", shellText("close"));
    close.onclick = (e) => { if (e.isTrusted) dismissDialog(el); };
    setChildren(body, (node.children || []).map((c) => build(c, keep)));
    setDialogOpen(el, pageOwn(node).value);
  }

  function setDialogOpen(el, open) {
    if (el.hidden === !open) return;
    const st = drawn(el);
    if (open) {
      const a = document.activeElement;
      st.returnTo = a && a !== document.body && !el.contains(a) ? a : null;
      el.hidden = false;
      // The element may not be in the page yet (build places it after its
      // update): the focus moves in once it is.
      setTimeout(() => { if (!el.hidden && el.isConnected) focusInto(el, false); }, 0);
      return;
    }
    const had = el.contains(document.activeElement);
    el.hidden = true;
    const back = st.returnTo;
    st.returnTo = null;
    if (had && back && back.isConnected) { try { back.focus({ preventScroll: true }); } catch (_) { /* gone */ } }
  }

  // dismissDialog is the person's close: the page closes the dialog at
  // once and sends dismiss when the node declares it; the core then closes
  // it in the stored tree (D30), so a redraw or a reload does not open it
  // again.
  function dismissDialog(el) {
    const st = drawn(el);
    if (st.close) { st.close(); return; }
    const node = st.node;
    const own = node && owned.get("dialog:" + node.id);
    if (!node || !own || !own.value) return;
    own.value = false;
    setDialogOpen(el, false);
    const h = handler(node, "dismiss");
    if (h) send(node, h, null);
  }

  // topDialog is the open dialog the person sees on top: the last drawn.
  function topDialog() {
    const open = [...root.querySelectorAll(".fl-dialog:not([hidden])")].filter((d) => d.getClientRects().length > 0);
    return open.length ? open[open.length - 1] : null;
  }

  const FOCUSABLE = "button, [href], input, select, textarea, summary, [tabindex]:not([tabindex='-1'])";
  const SAFARI_SKIPS = "button, [href], summary, select, [tabindex], input[type='checkbox'], input[type='radio'], input[type='range']";
  const DATE_PARTS = "input[type='date'], input[type='time'], input[type='datetime-local']";
  function focusables(d) {
    const all = [...d.firstChild.querySelectorAll(FOCUSABLE)].filter((f) => !f.disabled && f.tabIndex >= 0 && f.getClientRects().length > 0);
    // Tab stops once in a group of radio buttons: at the one that has the
    // focus, else the one picked, else the first.
    const radio = (f) => f.tagName === "INPUT" && f.type === "radio" && !!f.name;
    return all.filter((f) => {
      if (!radio(f)) return true;
      const group = all.filter((g) => radio(g) && g.name === f.name);
      return f === (group.find((g) => g === document.activeElement) || group.find((g) => g.checked) || group[0]);
    });
  }

  // holdsStop says whether a player or a frame, whose stops only the
  // browser knows, lies between two controls of d.
  function holdsStop(d, a, b) {
    const [from, to] = a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING ? [a, b] : [b, a];
    return [...d.querySelectorAll("audio, video, iframe")].some((m) =>
      (from.compareDocumentPosition(m) & Node.DOCUMENT_POSITION_FOLLOWING) && (m.compareDocumentPosition(to) & Node.DOCUMENT_POSITION_FOLLOWING));
  }

  // focusInto puts the focus in a dialog: its first control in the body,
  // else its close button; last, the end of the cycle (Shift+Tab).
  function focusInto(d, last) {
    const fs = focusables(d);
    const close = d.querySelector(".fl-dialog-close");
    const inBody = fs.filter((f) => f !== close);
    const to = last ? fs[fs.length - 1] : (inBody[0] || close);
    try { (to || d.firstChild).focus({ preventScroll: true }); } catch (_) { /* not focusable */ }
  }

  function watchDialogs() {
    // The last element that got the focus.
    let lastFocus = null;
    document.addEventListener("focusin", (e) => { lastFocus = e.target; }, true);
    document.addEventListener("keydown", (e) => {
      if (!e.isTrusted || e.defaultPrevented || e.isComposing) return;
      const d = topDialog();
      if (!d) return;
      if (e.key === "Escape") { e.preventDefault(); dismissDialog(d); return; }
      const { step } = drawn(d);
      if (step && (e.key === "ArrowLeft" || e.key === "ArrowRight") && !e.altKey && !e.ctrlKey && !e.metaKey) {
        e.preventDefault();
        step((e.key === "ArrowRight") !== isRTL() ? 1 : -1);
        return;
      }
      if (e.key !== "Tab") return;
      // The focus cycles within the dialog while it is open.
      // The page's own buttons end the cycle: they lie over the dialog, and
      // a loop may be inside.
      const own = pageButtons ? [...pageButtons.children].filter((b) => b.getClientRects().length) : [];
      const fs = focusables(d).concat(own);
      const at = fs.indexOf(document.activeElement);
      if (!fs.length) { e.preventDefault(); return; }
      // A player's own controls are the browser's to step through. Where its
      // Tab then leaves the dialog, the focus goes to the control beside.
      // A player can also take away the control that has the focus, which
      // leaves it on nothing: Tab then goes on from the player.
      const lost = document.activeElement === document.body && lastFocus instanceof Element && d.contains(lastFocus) ? lastFocus : null;
      const player = at < 0 && d.contains(lost || document.activeElement) && (lost || document.activeElement).closest("audio, video");
      if (player) {
        const after = (f) => !!(player.compareDocumentPosition(f) & Node.DOCUMENT_POSITION_FOLLOWING);
        const beside = e.shiftKey ? fs.filter((f) => !after(f)).pop() || fs[fs.length - 1] : fs.find(after) || fs[0];
        if (lost) { e.preventDefault(); beside.focus(); return; }
        setTimeout(() => { if (topDialog() === d && document.activeElement === document.body) beside.focus(); }, 0);
        return;
      }
      const by = e.shiftKey ? -1 : 1;
      const to = at < 0 ? (e.shiftKey ? fs.length - 1 : 0) : (at + by + fs.length) % fs.length;
      // Between two of the dialog's own the browser moves it, but not to one
      // Safari's Tab passes over (it does by default), which would take the
      // focus out of the dialog. A date is left to the browser too: Tab
      // goes through its parts first.
      const skipped = at >= 0 && fs[to].matches(SAFARI_SKIPS) && !fs[at].matches(DATE_PARTS) && !holdsStop(d, fs[at], fs[to]);
      if (at < 0 || to !== at + by || skipped || own.includes(fs[at]) || own.includes(fs[to])) { e.preventDefault(); fs[to].focus(); }
    });
    // Focus that leaves an open dialog (a click on nothing, a script of
    // the browser's) is taken back.
    document.addEventListener("focusin", (e) => {
      const d = topDialog();
      if (d && e.target instanceof Node && !d.contains(e.target) && !(pageButtons && pageButtons.contains(e.target))) focusInto(d, false);
    });
  }

  // --- the shell's own words (RFC HM Amendment 5, §A5.7) -----------------
  // The few strings the page adds itself, in the page's locale (the
  // client's, else the browser's): en, uk and ru; any other reads en.
  // %1 and %2 stand for the values a string names (sayShell's args).
  const SHELL_TEXT = {
    en: { close: "Close", enlarge: "Enlarge %1", enlarge_nth: "Enlarge picture %1", previous: "Previous picture", next: "Next picture", pause_picture: "Pause animation", play_picture: "Play animation", pause_motion: "Pause motion", play_motion: "Play motion", sounds_off: "Turn sounds off", sounds_on: "Turn sounds on", sort: "Sort by %1", select_row: "Select", rating_of: "%1 of %2", step_of: "Step %1 of %2" },
    uk: { close: "Закрити", enlarge: "Збільшити: %1", enlarge_nth: "Збільшити зображення %1", previous: "Попереднє зображення", next: "Наступне зображення", pause_picture: "Призупинити анімацію", play_picture: "Відтворити анімацію", pause_motion: "Призупинити рух", play_motion: "Відновити рух", sounds_off: "Вимкнути звуки", sounds_on: "Увімкнути звуки", sort: "Сортувати за %1", select_row: "Вибрати", rating_of: "%1 з %2", step_of: "Крок %1 з %2" },
    ru: { close: "Закрыть", enlarge: "Увеличить: %1", enlarge_nth: "Увеличить изображение %1", previous: "Предыдущее изображение", next: "Следующее изображение", pause_picture: "Приостановить анимацию", play_picture: "Воспроизвести анимацию", pause_motion: "Приостановить движение", play_motion: "Возобновить движение", sounds_off: "Выключить звуки", sounds_on: "Включить звуки", sort: "Сортировать по %1", select_row: "Выбрать", rating_of: "%1 из %2", step_of: "Шаг %1 из %2" },
  };
  function shellText(key, args) {
    const lang = String(pageLocale()).toLowerCase().split("-")[0];
    const t = Object.prototype.hasOwnProperty.call(SHELL_TEXT, lang) ? SHELL_TEXT[lang] : SHELL_TEXT.en;
    const s = t[key] || SHELL_TEXT.en[key];
    return (Array.isArray(args) ? args : []).reduce((out, a, i) => out.split("%" + (i + 1)).join(str(a)), s);
  }

  // sayShell gives el one of the shell's strings, as its label (aria) or
  // its text, and notes which, so relabel can say it again in a new
  // locale. args are plain values (the tree's text, numbers).
  function sayShell(el, how, key, args) {
    el.dataset.flText = key;
    if (how === "text") el.dataset.flSay = "text"; else delete el.dataset.flSay;
    if (args && args.length) el.dataset.flArgs = JSON.stringify(args); else delete el.dataset.flArgs;
    const s = shellText(key, args);
    if (how === "text") el.textContent = s; else el.setAttribute("aria-label", s);
  }

  // relabel sets each of the shell's own labels again, for a new locale.
  function relabel() {
    for (const el of document.querySelectorAll("[data-fl-text]")) {
      let args = [];
      try { args = el.dataset.flArgs ? JSON.parse(el.dataset.flArgs) : []; } catch (_) { /* none */ }
      const s = shellText(el.dataset.flText, args);
      if (el.dataset.flSay === "text") el.textContent = s; else el.setAttribute("aria-label", s);
    }
  }

  // --- data, lists and feedback (RFC HM Amendment 5, §A5.5, §A5.6) -------
  // A list's items and a table's rows may come from the data model, so a
  // third party's: each is drawn as text, and held to the core's reading
  // (lists.go) so the page offers only what the core would take: an item
  // whose key, title or actions break the rules is left out, as is a
  // second item of a key. An action, a row's select and a rating's star
  // each carry their key (data-fl-key, the JSON the event sends) for the
  // snapshot's driver.

  const LIST_ITEMS = 500, ITEM_ACTIONS = 4;
  const ITEM_KEY = /^[A-Za-z0-9_.:-]{1,64}$/, ACTION_NAME = /^[a-z][a-z0-9_]{0,31}$/;

  function runes(s) { return [...s].length; }
  function shortText(v, min) { return typeof v === "string" && runes(v) >= min && runes(v) <= 200; }

  // listItems are the items a list draws, as the core reads them.
  function listItems(items) {
    if (!Array.isArray(items)) return [];
    const out = [], seen = new Set();
    for (const it of items) {
      if (out.length === LIST_ITEMS) break;
      if (!it || typeof it !== "object" || Array.isArray(it)) continue;
      if (typeof it.key !== "string" || !ITEM_KEY.test(it.key) || seen.has(it.key)) continue;
      if (!shortText(it.title, 1)) continue;
      if (![it.subtitle, it.badge].every((v) => v === undefined || v === null || shortText(v, 0))) continue;
      const actions = itemActions(it.actions);
      if (!actions) continue;
      seen.add(it.key);
      out.push({ key: it.key, title: it.title, subtitle: str(it.subtitle), badge: str(it.badge), actions });
    }
    return out;
  }

  // itemActions are an item's actions, or null when one breaks the rules.
  function itemActions(acts) {
    if (acts === undefined || acts === null) return [];
    if (!Array.isArray(acts) || acts.length > ITEM_ACTIONS) return null;
    const out = [];
    for (const a of acts) {
      if (!a || typeof a !== "object" || Array.isArray(a)) return null;
      if (Object.keys(a).some((k) => k !== "name" && k !== "label" && k !== "variant")) return null;
      if (typeof a.name !== "string" || !ACTION_NAME.test(a.name) || out.some((b) => b.name === a.name)) return null;
      if (!shortText(a.label, 1)) return null;
      if (own(a, "variant") && !NODE_VARIANTS.includes(a.variant)) return null;
      out.push({ name: a.name, label: a.label, variant: own(a, "variant") ? a.variant : "" });
    }
    return out;
  }

  // drawList keeps each item's element by its key, so an item whose text
  // changed stays where it is and a new one slides in (not on the first
  // draw, nor under reduced motion). An action sends {key, action}.
  function drawList(el, node) {
    const st = drawn(el);
    st.node = node;
    const [label, ul] = el.children;
    label.textContent = str(node.label);
    label.hidden = !node.label;
    if (node.label) ul.setAttribute("aria-label", str(node.label)); else ul.removeAttribute("aria-label");
    if (!st.items) { st.items = new Map(); st.first = true; }
    const animate = !st.first && !reducedMotion();
    const next = new Map();
    const lis = listItems(node.items).map((it) => {
      let li = st.items.get(it.key);
      if (!li) {
        li = document.createElement("li"); li.className = "fl-list-item";
        const text = document.createElement("div"); text.className = "fl-list-text";
        const title = document.createElement("span"); title.className = "fl-list-title";
        const sub = document.createElement("span"); sub.className = "fl-list-subtitle";
        text.append(title, sub);
        const badge = document.createElement("span"); badge.className = "fl-badge";
        const acts = document.createElement("div"); acts.className = "fl-list-actions";
        li.append(text, badge, acts);
        if (animate) replay(li, "fl-tr-enter");
      }
      const [text, badge, acts] = li.children;
      text.firstChild.textContent = it.title;
      text.lastChild.textContent = it.subtitle;
      text.lastChild.hidden = !it.subtitle;
      badge.textContent = it.badge;
      badge.hidden = !it.badge;
      const h = handler(node, "action");
      setChildren(acts, it.actions.map((a, i) => {
        const b = acts.children[i] || document.createElement("button");
        b.type = "button"; b.className = "fl-button";
        b.dataset.flPart = "action";
        b.dataset.flKey = JSON.stringify([it.key, a.name]);
        b.textContent = a.label;
        if (a.variant === "primary") b.dataset.tone = "primary"; else delete b.dataset.tone;
        if (a.variant && a.variant !== "primary") b.dataset.variant = a.variant; else delete b.dataset.variant;
        b.disabled = !h;
        b.onclick = (e) => {
          if (!e.isTrusted) return;
          const hh = handler(st.node, "action");
          if (hh) send(st.node, hh, { key: it.key, action: a.name });
        };
        return b;
      }));
      acts.hidden = it.actions.length === 0;
      next.set(it.key, li);
      return li;
    });
    st.items = next;
    st.first = false;
    setChildren(ul, lis);
  }

  // A table's row key (row_key): text or a finite number, as the core's.
  function rowKeyOf(node, r) {
    const k = typeof node.row_key === "string" && own(r, node.row_key) ? r[node.row_key] : undefined;
    return typeof k === "string" || (typeof k === "number" && Number.isFinite(k)) ? k : undefined;
  }

  // tableSelect is the person's pick of a selectable table's row: the page
  // holds the selection (st.selected, by the key's JSON) and sends select
  // with one key, or every selected key in the rows' order.
  function tableSelect(el, k, on) {
    const st = drawn(el);
    const node = st.node;
    const kj = JSON.stringify(k);
    const multi = node.selectable === "multi";
    if (multi) { if (on) st.selected.add(kj); else st.selected.delete(kj); }
    else st.selected = new Set([kj]);
    const h = handler(node, "select");
    if (!h) return;
    if (!multi) { send(node, h, k); return; }
    const keys = [], seen = new Set();
    for (const r of Array.isArray(node.rows) ? node.rows.slice(0, TABLE_MAX_ROWS) : []) {
      if (!r || typeof r !== "object" || Array.isArray(r)) continue;
      const rk = rowKeyOf(node, r);
      const j = JSON.stringify(rk);
      if (rk !== undefined && st.selected.has(j) && !seen.has(j)) { seen.add(j); keys.push(rk); }
    }
    send(node, h, keys);
  }

  // ratingValue reports whether v is a value of the rating: 0 to its max
  // in steps of 1, or of 0.5 with allow_half (the core's rule).
  function ratingMax(node) { return Number.isInteger(node.max) && node.max >= 3 && node.max <= 10 ? node.max : 5; }
  function ratingValue(node, v) {
    if (typeof v !== "number" || !Number.isFinite(v) || v < 0 || v > ratingMax(node)) return false;
    return Number.isInteger(node.allow_half === true ? v * 2 : v);
  }

  const STAR = "M12 2.6l2.9 6.1 6.6.8-4.9 4.6 1.3 6.6L12 17.4l-5.9 3.3 1.3-6.6-4.9-4.6 6.6-.8z";

  // drawRating draws max stars, each one button (two halves with
  // allow_half), a radio group the arrow keys move along. Picking the
  // value the rating holds again clears it to 0.
  function drawRating(el, node) {
    const st = drawn(el);
    st.node = node;
    const [label, stars] = el.children;
    label.textContent = str(node.label);
    label.hidden = !node.label;
    if (node.label) stars.setAttribute("aria-label", str(node.label)); else stars.removeAttribute("aria-label");
    const max = ratingMax(node), half = node.allow_half === true, step = half ? 0.5 : 1;
    const own = pageOwn(node);
    if (node.bind && node.bind in local && ratingValue(node, local[node.bind])) own.value = local[node.bind];
    if (!ratingValue(node, own.value)) own.value = 0;
    const sig = max + ":" + half;
    if (st.sig !== sig) {
      st.sig = sig;
      const kids = [];
      for (let i = 1; i <= max; i++) {
        const s = document.createElement("span"); s.className = "fl-star";
        // The back star, and over it the front star in a box as wide as
        // the star is filled (the start half for a half).
        const back = svg("svg", { viewBox: "0 0 24 24", "aria-hidden": "true", class: "fl-star-back" });
        back.appendChild(svg("path", { d: STAR }));
        const front = document.createElement("span"); front.className = "fl-star-front";
        const fill = svg("svg", { viewBox: "0 0 24 24", "aria-hidden": "true" });
        fill.appendChild(svg("path", { d: STAR }));
        front.appendChild(fill);
        s.append(back, front);
        for (const v of half ? [i - 0.5, i] : [i]) {
          const b = document.createElement("button");
          b.type = "button"; b.className = "fl-star-pick"; b.setAttribute("role", "radio");
          b.dataset.flPart = "star"; b.dataset.flKey = JSON.stringify(v); b.dataset.value = String(v);
          if (half) b.dataset.half = v % 1 ? "start" : "end";
          s.appendChild(b);
        }
        kids.push(s);
      }
      stars.replaceChildren(...kids);
    }
    const picks = [...stars.querySelectorAll(".fl-star-pick")];
    const pick = (v, focus) => {
      v = Math.min(Math.max(Math.round(v / step) * step, 0), max);
      if (v === own.value) return;
      own.value = v;
      mark();
      if (focus) { const b = picks.find((p) => Number(p.dataset.value) === v) || picks[0]; b.focus(); }
      bindValue(node, v);
      const h = handler(st.node, "change");
      if (h) send(st.node, h, v);
    };
    const mark = () => {
      const v = own.value;
      [...stars.children].forEach((s, i) => {
        const fill = Math.min(Math.max(v - i, 0), 1);
        s.dataset.fill = fill >= 1 ? "full" : fill > 0 ? "half" : "none";
      });
      picks.forEach((b) => {
        const bv = Number(b.dataset.value);
        b.setAttribute("aria-checked", bv === v ? "true" : "false");
        b.tabIndex = bv === v || (v === 0 && b === picks[0]) ? 0 : -1;
        sayShell(b, "aria", "rating_of", [bv, max]);
      });
    };
    for (const b of picks) {
      b.onclick = (e) => {
        if (!e.isTrusted) return;
        const v = Number(b.dataset.value);
        pick(v === own.value ? 0 : v, false);
      };
    }
    stars.onkeydown = (e) => {
      if (!e.isTrusted) return;
      const up = isRTL() ? "ArrowLeft" : "ArrowRight", down = isRTL() ? "ArrowRight" : "ArrowLeft";
      let to;
      if (e.key === up || e.key === "ArrowUp") to = own.value + step;
      else if (e.key === down || e.key === "ArrowDown") to = own.value - step;
      else if (e.key === "Home") to = 0;
      else if (e.key === "End") to = max;
      else return;
      e.preventDefault();
      pick(to, true);
    };
    mark();
  }

  // drawStepper shows where a flow is: each step done, current or to come,
  // and "Step n of m" in the page's locale. current may be bound; a value
  // that is no step's index is drawn as the nearest one.
  function drawStepper(el, node) {
    const [status, ol] = el.children;
    const steps = (Array.isArray(node.steps) ? node.steps : []).slice(0, 12).map(str);
    const n = steps.length;
    let cur = typeof node.current === "number" && Number.isFinite(node.current) ? Math.round(node.current) : 0;
    cur = Math.min(Math.max(cur, 0), Math.max(n - 1, 0));
    if (node.label) ol.setAttribute("aria-label", str(node.label)); else ol.removeAttribute("aria-label");
    sayShell(status, "text", "step_of", [cur + 1, n]);
    setChildren(ol, steps.map((s, i) => {
      const li = ol.children[i] || document.createElement("li");
      if (!li.firstChild) {
        const m = document.createElement("span"); m.className = "fl-step-mark"; m.setAttribute("aria-hidden", "true");
        const t = document.createElement("span"); t.className = "fl-step-label";
        li.append(m, t);
      }
      li.className = "fl-step";
      li.dataset.state = i < cur ? "done" : i === cur ? "current" : "todo";
      if (i === cur) li.setAttribute("aria-current", "step"); else li.removeAttribute("aria-current");
      li.firstChild.textContent = i < cur ? "✓" : String(i + 1);
      li.lastChild.textContent = s;
      return li;
    }));
  }

  // --- form inputs (RFC HM Amendment 5, §A5.3) ----------------------------
  // Each is the browser's own control, so it is labelled, reached by the
  // keyboard and localised by the browser. The page holds each value to the
  // core's rule (catalog's inputs.go) before it binds or sends it: a value
  // the core would refuse is neither sent nor kept as the person's input.

  // The inputs Enter submits a form from, as a browser would.
  const SUBMITTING_INPUTS = ["text", "number", "date", "time", "datetime-local"];

  // drawDropdown draws a choices as a select: one option picked, or with
  // multiple a list box. Its options are rebuilt only when they change, so
  // a redraw never closes the picker under the person's hand. The single
  // select draws its picker in the page (appearance: base-select, where the
  // browser has it), styled by the design's tokens.
  function drawDropdown(el, node) {
    const opts = Array.isArray(node.options) ? node.options : [];
    const multi = !!node.multiple;
    let field = el.firstChild;
    if (!field) {
      field = document.createElement("label"); field.className = "fl-field";
      field.append(document.createElement("span"), document.createElement("select"));
      el.appendChild(field);
    }
    field.firstChild.textContent = str(node.label);
    field.firstChild.hidden = !node.label;
    const select = field.lastChild;
    const current = node.bind && node.bind in local ? local[node.bind] : (multi ? [] : undefined);
    const picked = (o) => (multi ? Array.isArray(current) && current.some((c) => same(c, o.value)) : same(current, o.value));
    const sig = JSON.stringify([multi, opts.map((o) => [o.value, o.label])]);
    if (select.dataset.sig !== sig) {
      select.dataset.sig = sig;
      select.multiple = multi;
      select.size = multi ? Math.min(Math.max(opts.length, 2), 8) : 0;
      const kids = [];
      if (!multi) {
        // Until the person picks, the select shows no option as theirs.
        const none = document.createElement("option");
        none.value = ""; none.disabled = true; none.textContent = "—";
        kids.push(none);
      }
      opts.forEach((o, i) => {
        const opt = document.createElement("option");
        opt.value = String(i);
        opt.textContent = str(o.label !== undefined ? o.label : o.value);
        kids.push(opt);
      });
      select.replaceChildren(...kids);
    }
    if (document.activeElement !== select) {
      let any = false;
      for (const opt of select.options) {
        if (opt.value === "") continue;
        opt.selected = picked(opts[Number(opt.value)]);
        any = any || opt.selected;
      }
      if (!multi && !any && select.options[0]) select.options[0].selected = true;
    }
    select.onchange = (e) => {
      if (!e.isTrusted) return;
      const chosen = [...select.selectedOptions].filter((o) => o.value !== "").map((o) => opts[Number(o.value)].value);
      if (!multi && chosen.length !== 1) return;
      const value = multi ? chosen : chosen[0];
      bindValue(node, value);
      const h = handler(node, "change");
      if (h) send(node, h, value);
    };
  }

  // numberValue reads a number_input: {ok, value}, value null when the
  // field is empty. Its rule is the core's valueNumber: finite, within min
  // and max, on the step grid from min (from 0 with no min), null only when
  // not required.
  function numberValue(input, node) {
    if (input.value === "") {
      if (input.validity.badInput) return { ok: false };
      return { ok: !node.required, value: null };
    }
    const v = Number(input.value);
    if (!Number.isFinite(v)) return { ok: false };
    const num = (x) => typeof x === "number" && Number.isFinite(x);
    if ((num(node.min) && v < node.min) || (num(node.max) && v > node.max)) return { ok: false };
    if (num(node.step) && node.step > 0) {
      const k = (v - (num(node.min) ? node.min : 0)) / node.step;
      if (Math.abs(k - Math.round(k)) > 1e-9) return { ok: false };
    }
    return { ok: true, value: v };
  }

  function drawNumberInput(el, node) {
    el.firstChild.textContent = str(node.label);
    const box = el.lastChild;
    const input = box.firstChild;
    const num = (x) => typeof x === "number" && Number.isFinite(x);
    input.min = num(node.min) ? String(node.min) : "";
    input.max = num(node.max) ? String(node.max) : "";
    input.step = num(node.step) && node.step > 0 ? String(node.step) : "any";
    input.placeholder = str(node.placeholder);
    input.required = !!node.required;
    input.inputMode = "decimal";
    box.lastChild.textContent = str(node.unit);
    box.lastChild.hidden = !node.unit;
    if (document.activeElement !== input) {
      const v = node.bind && node.bind in local ? local[node.bind] : node.value;
      input.value = num(v) ? String(v) : "";
    }
    const read = () => {
      const r = numberValue(input, node);
      input.setAttribute("aria-invalid", r.ok ? "false" : "true");
      return r;
    };
    input.oninput = (e) => {
      if (!e.isTrusted) return;
      const r = read();
      if (r.ok) bindValue(node, r.value); else unbindValue(node);
    };
    input.onchange = (e) => {
      if (!e.isTrusted) return;
      const r = read();
      const h = handler(node, "change");
      if (r.ok && h) send(node, h, r.value);
    };
    input.onkeydown = (e) => {
      if (!e.isTrusted || e.key !== "Enter" || e.isComposing) return;
      const h = handler(node, "submit");
      if (!h) return;
      e.preventDefault();
      const r = read();
      if (r.ok) send(node, h, r.value);
    };
  }

  // A date_input's modes, the native input each is, and its value's form
  // (the core's dateForms). The bounds keep a picker's year to four digits.
  const DATE_MODES = {
    date: { type: "date", form: /^\d{4}-\d{2}-\d{2}$/, lo: "0001-01-01", hi: "9999-12-31" },
    time: { type: "time", form: /^\d{2}:\d{2}$/, lo: "", hi: "" },
    datetime: { type: "datetime-local", form: /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/, lo: "0001-01-01T00:00", hi: "9999-12-31T23:59" },
  };
  // A date's change waits for the person to finish: a native date field
  // reports a whole value at each part typed (a year typed 2, 0, 2, 6 is
  // four dates), and each would be an event for the agent. It is sent once
  // the field has held still this long, or at once when the person leaves
  // the field or presses Enter.
  const DATE_SETTLE_MS = 800;

  // pageZone is the page's IANA zone, sent beside a date's value; "" when
  // the browser gives none that reads as a zone name (the core's pattern).
  function pageZone() {
    let z = "";
    try { z = Intl.DateTimeFormat().resolvedOptions().timeZone || ""; } catch (_) { /* none */ }
    return typeof z === "string" && z.length <= 64 && /^[A-Za-z][A-Za-z0-9_+-]*(\/[A-Za-z0-9_+-]+){0,2}$/.test(z) ? z : "";
  }

  function hasBoundDate(node) {
    return (node.children || []).some((c) => (c.type === "date_input" && c.bind) || hasBoundDate(c));
  }

  function drawDateInput(el, node) {
    el.firstChild.textContent = str(node.label);
    const input = el.lastChild;
    const mode = DATE_MODES[node.mode] ? node.mode : "date";
    const m = DATE_MODES[mode];
    if (input.type !== m.type) input.type = m.type;
    if (mode !== "date") input.step = "60"; else input.removeAttribute("step");
    const bound = (v) => (typeof v === "string" && m.form.test(v) ? v : "");
    input.min = bound(node.min) || m.lo;
    input.max = bound(node.max) || m.hi;
    const st = drawn(el);
    if (document.activeElement !== input) {
      const v = node.bind && node.bind in local ? local[node.bind] : node.value;
      input.value = bound(v);
      st.dateSent = input.value;
    }
    const valid = () => {
      const v = input.value;
      return m.form.test(v) && !(node.min && v < bound(node.min)) && !(node.max && v > bound(node.max));
    };
    const commit = () => {
      clearTimeout(st.dateTimer);
      const h = handler(node, "change");
      if (!h || !valid() || input.value === st.dateSent) return;
      st.dateSent = input.value;
      send(node, h, input.value, pageZone());
    };
    input.oninput = (e) => {
      if (!e.isTrusted) return;
      const ok = valid();
      input.setAttribute("aria-invalid", ok || input.value === "" ? "false" : "true");
      if (ok) bindValue(node, input.value); else unbindValue(node);
    };
    input.onchange = (e) => {
      if (!e.isTrusted) return;
      clearTimeout(st.dateTimer);
      st.dateTimer = setTimeout(commit, DATE_SETTLE_MS);
    };
    input.onblur = (e) => { if (e.isTrusted) commit(); };
    input.onkeydown = (e) => { if (e.isTrusted && e.key === "Enter" && !e.isComposing) commit(); };
  }

  // drawThemeSwitch draws the person's theme switch (RFC HM Amendment 4,
  // §A4.5): one option per theme it lists that the design has (or auto),
  // labelled with the theme's label or name, the selected one the theme set,
  // whoever set it. With no design there is nothing to switch, and it hides.
  function drawThemeSwitch(el, node) {
    const [label, opts] = el.children;
    label.textContent = str(node.label);
    label.hidden = !node.label;
    if (node.label) opts.setAttribute("aria-label", str(node.label)); else opts.removeAttribute("aria-label");
    const themes = (design && design.resolved && design.resolved.themes) || {};
    const list = (Array.isArray(node.themes) ? node.themes : []).filter((t) => typeof t === "string" && (t === "auto" || themes[t]));
    el.hidden = !design || list.length < 2;
    // The options are rebuilt only when the list changes, so a tap or a
    // switch from elsewhere never takes the focus from the option it is on.
    const key = list.join(" ");
    if (opts.dataset.key !== key) {
      opts.dataset.key = key;
      opts.replaceChildren(...list.map((t) => {
        const b = document.createElement("button");
        b.type = "button";
        b.setAttribute("role", "radio");
        b.dataset.theme = t;
        return b;
      }));
    }
    const current = design && list.includes(design.theme) ? design.theme : list[0];
    for (const b of opts.children) {
      const t = b.dataset.theme;
      const th = themes[t];
      b.textContent = t === "auto" ? "Auto" : str(th && typeof th.label === "string" && th.label ? th.label : t);
      b.setAttribute("aria-checked", design && design.theme === t ? "true" : "false");
      b.tabIndex = t === current ? 0 : -1;
      b.onclick = (e) => { if (e.isTrusted) switchTheme(node, t); };
      b.onkeydown = (e) => {
        if (!e.isTrusted || !["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown"].includes(e.key)) return;
        e.preventDefault();
        const i = list.indexOf(t), n = list.length;
        const next = list[(i + (e.key === "ArrowLeft" || e.key === "ArrowUp" ? n - 1 : 1)) % n];
        switchTheme(node, next);
        const nb = opts.querySelector('[data-theme="' + next + '"]');
        if (nb) nb.focus();
      };
    }
  }

  // switchTheme is the person's tap on a theme switch: the page draws the
  // theme at once, and posts it as the person's event; the core stores it
  // (set_by person) and tells the agent, waking nothing. When the core did
  // not store it and has sent no newer design, the page goes back to the
  // stored one.
  async function switchTheme(node, t) {
    if (!design || design.theme === t) return;
    const sent = storedDesign;
    design = Object.assign({}, design, { theme: t, set_by: "person" });
    applyDesign();
    // A viewer's pick stays on their page: they post no event (RFC IH §8).
    if (viewer) return;
    let applied = false;
    try {
      const res = await post("./_fluid/event", { node: node.id, name: "theme", value: t, seen_rev: rev });
      // A member's pick is theirs (RFC IH D6): kept on their page, never
      // stored on the design everyone sees.
      if (res.status === 202) { const t = (await res.json()).theme; applied = t === "applied" || t === "personal"; }
      else if (res.status === 429) toast("Too many changes. Try again in a moment.");
    } catch (_) { /* not stored: go back */ }
    if (!applied && storedDesign === sent && sent) {
      design = sent;
      applyDesign();
    }
  }

  function same(a, b) { return JSON.stringify(a) === JSON.stringify(b); }

  function bindsUnder(node) {
    const out = [];
    (function walk(n) {
      if (n !== node && n.bind) out.push(n.bind);
      for (const c of n.children || []) walk(c);
    })(node);
    return out;
  }

  // --- live data (RFC HR §2, §4, §5) --------------------------------------
  // The page holds the surface's data model, the values of the stream's
  // last data frame. A node's "from" maps a prop to a JSON Pointer into it:
  // build draws the node with each bound prop read from there, and a data
  // frame redraws only the nodes that bind (redraw), never the tree, so no
  // element is rebuilt and no focus moves. A value may come from a third
  // party (a webhook, a route): it is only ever set as text, a number, an
  // attribute or SVG geometry, never as markup or an address. A value that
  // is missing, or not of the prop's kind, leaves the tree's own prop: the
  // tree carries its placeholder.

  let data = {};

  // BINDS are the props each catalog type reads from data, and the kind of
  // value each takes. An x- component reads nothing from data, even from a
  // tree stored before the core refused its "from": its frame could emit
  // what it holds back to the agent.
  const BINDS = {
    text: { text: "text" }, heading: { text: "text" }, badge: { text: "text" },
    progress: { value: "number" },
    stat: { value: "number", delta: "number", spark: "series" },
    gauge: { value: "number" },
    clock: { at: "time" },
    table: { rows: "series" },
    map: { markers: "series", center: "latlon" },
    list: { items: "series" },
    stepper: { current: "number" },
  };
  // DISPLAY are the types drawn in the page's locale.
  const DISPLAY = new Set(["stat", "gauge", "clock", "chart", "table", "map"]);

  function applyData(d) {
    if (!d || typeof d !== "object" || !Number.isInteger(d.rev)) return;
    data = d.values && typeof d.values === "object" && !Array.isArray(d.values) ? d.values : {};
    if (tree) redraw(tree, (n) => readsData(n));
    playCues(!caughtUp.data);
    // A transition may draw the tree a little after it came. What the data
    // starts then waits for that (settleMotion), or its node is not there.
    if (!caughtUp.data || drawnTree === tree) playTriggers(!caughtUp.data);
    caughtUp.data = true;
    markStale();
  }

  // pointersOf is every pointer a node reads the data model by: its "from"
  // and, for a chart, its series' points (RFC HR §5 names a chart's data in
  // the series, not in "from").
  function pointersOf(n) {
    const out = n.from && typeof n.from === "object" ? Object.values(n.from) : [];
    if (n.type === "chart" && Array.isArray(n.series)) {
      for (const s of n.series) if (s && typeof s.points === "string") out.push(s.points);
    }
    if (n.type === "map" && typeof n.trail === "string") out.push(n.trail);
    return out;
  }

  function readsData(n) { return pointersOf(n).length > 0; }

  // --- feed staleness (RFC HR §3.2) ----------------------------------------
  // The core writes each feed's status at /_feeds/<name>: when it last
  // succeeded (last_ok), the pointers it writes (into) and how old a value
  // may grow (stale_after_s). A node bound under a feed whose last success
  // is older than that is marked data-fl-stale, so the person can tell an
  // old number from a live one; the mark goes when a fresh value arrives.
  // Checked on every data frame, every build and every few seconds, since
  // time alone makes a value stale.

  function staleRoots() {
    const feeds = data._feeds;
    if (!feeds || typeof feeds !== "object" || Array.isArray(feeds)) return [];
    const now = Date.now();
    const out = [];
    for (const name of Object.keys(feeds)) {
      const s = feeds[name];
      if (!s || typeof s !== "object" || !Array.isArray(s.into)) continue;
      // A feed stopped at its surface's park (RFC IH D30): stale whatever
      // the value's age, until a run adopts the surface.
      if (typeof s.stale_since === "string") {
        for (const p of s.into) if (typeof p === "string" && p[0] === "/") out.push(p);
        continue;
      }
      const after = Number(s.stale_after_s);
      if (!Number.isFinite(after) || after <= 0) continue;
      const last = typeof s.last_ok === "string" ? Date.parse(s.last_ok) : NaN;
      if (Number.isFinite(last) && now - last <= after * 1000) continue;
      for (const p of s.into) if (typeof p === "string" && p[0] === "/") out.push(p);
    }
    return out;
  }

  function markStale() {
    if (!tree) return;
    const roots = staleRoots();
    const under = (ptr) => typeof ptr === "string" && roots.some((p) => ptr === p || ptr.startsWith(p + "/"));
    (function walk(n) {
      const el = els.get(n.id);
      if (el && readsData(n)) {
        const stale = pointersOf(n).some(under);
        if (stale) el.setAttribute("data-fl-stale", "");
        else el.removeAttribute("data-fl-stale");
      }
      for (const c of n.children || []) walk(c);
    })(tree);
  }

  // redraw draws again each node of n's subtree that pick names, in its own
  // element. Only leaves bind: a container is never redrawn here, so no
  // child is built again.
  function redraw(n, pick) {
    if (pick(n) && (BINDS[n.type] || n.type === "chart" || n.type === "theme_switch" || componentType(n.type))) {
      const el = els.get(n.id);
      if (el && el.isConnected && el.dataset.flType === n.type) typeOf(n).update(el, bound(withHost(n)), null);
    }
    for (const c of n.children || []) redraw(c, pick);
  }

  // bound is node with each prop it binds read from data, when the value is
  // there and of the prop's kind; node itself when nothing binds.
  function bound(node) {
    if (node.type === "chart") return boundChart(node);
    if (node.type === "map" && typeof node.trail === "string") {
      const t = lookup(node.trail);
      return boundFrom(Object.assign({}, node, { trail: Array.isArray(t) ? t : [] }));
    }
    return boundFrom(node);
  }

  function boundFrom(node) {
    if (!node.from || typeof node.from !== "object") return node;
    const kinds = BINDS[node.type];
    if (!kinds) return node;
    let out = null;
    for (const [prop, ptr] of Object.entries(node.from)) {
      if (RESERVED.includes(prop)) continue;
      // By own keys: "constructor" is no prop a type binds.
      const kind = own(kinds, prop) ? kinds[prop] : null;
      if (!kind) continue;
      const v = accept(kind, lookup(ptr));
      if (v === undefined) continue;
      if (!out) out = Object.assign({}, node);
      out[prop] = v;
    }
    return out || node;
  }

  // boundChart is a chart with each series' points read: the array at its
  // pointer (none when the data holds no array there), or the array the
  // tree wrote.
  function boundChart(node) {
    if (!Array.isArray(node.series)) return node;
    const series = node.series.map((s) => {
      if (!s || typeof s !== "object") return { points: [] };
      const p = typeof s.points === "string" ? lookup(s.points) : s.points;
      return Object.assign({}, s, { points: Array.isArray(p) ? p : [] });
    });
    return Object.assign({}, node, { series });
  }

  function own(o, k) { return Object.prototype.hasOwnProperty.call(o, k); }

  // lookup reads an RFC 6901 pointer in data (~1 is /, ~0 is ~), by own
  // keys only; undefined when it names nothing.
  function lookup(ptr) {
    if (typeof ptr !== "string" || ptr[0] !== "/") return undefined;
    let cur = data;
    for (const raw of ptr.slice(1).split("/")) {
      const t = raw.replace(/~1/g, "/").replace(/~0/g, "~");
      if (Array.isArray(cur)) {
        if (!/^(0|[1-9][0-9]{0,8})$/.test(t) || Number(t) >= cur.length) return undefined;
        cur = cur[Number(t)];
      } else if (cur && typeof cur === "object" && own(cur, t)) {
        cur = cur[t];
      } else {
        return undefined;
      }
    }
    return cur;
  }

  // accept is v as a prop of kind takes it, or undefined. text: any scalar,
  // as text; number: a number or a string that reads as one; series: an
  // array (drawSpark keeps its numbers); time: a date the browser reads;
  // any: an x- component's, as it is (it reaches only the component's frame).
  function accept(kind, v) {
    if (v === undefined || v === null) return undefined;
    switch (kind) {
      case "text": return typeof v === "string" || typeof v === "number" || typeof v === "boolean" ? String(v) : undefined;
      case "number": return toNumber(v);
      case "series": return Array.isArray(v) ? v : undefined;
      case "time": return typeof v === "string" && Number.isFinite(Date.parse(v)) ? v : undefined;
      case "latlon": return latLon(v) ? v : undefined;
      case "any": return v;
    }
    return undefined;
  }

  function toNumber(v) {
    if (typeof v === "number") return Number.isFinite(v) ? v : undefined;
    if (typeof v === "string" && v.trim() !== "") {
      const n = Number(v);
      if (Number.isFinite(n)) return n;
    }
    return undefined;
  }

  // drawn keeps what the page drew in an element: the number shown, its
  // running animation, a gauge's shape, a clock's settings.
  const drawnState = new WeakMap();
  function drawn(el) {
    let s = drawnState.get(el);
    if (!s) drawnState.set(el, (s = { tween: 0 }));
    return s;
  }

  // tween calls draw(k), k easing from 0 to 1 over ms, on animation frames;
  // at once with k = 1 under reduced motion. A newer tween of the same
  // element ends the older.
  function tween(st, ms, draw) {
    const token = ++st.tween;
    if (reducedMotion() || typeof requestAnimationFrame !== "function") { draw(1); return; }
    const start = performance.now();
    const step = (now) => {
      if (st.tween !== token) return;
      const t = Math.min(1, Math.max(0, (now - start) / ms));
      draw(1 - Math.pow(1 - t, 3));
      if (t < 1) requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  }

  function pageLocale() {
    return host.locale || (navigator.languages && navigator.languages[0]) || navigator.language || "en";
  }

  // formatNumber writes n by a node's format, {decimals, unit, style}, in
  // the page's locale. percent is Intl's: 0.42 is 42 %. decimals, when the
  // format sets none, is the count an animation holds its frames to.
  function formatNumber(n, format, decimals) {
    const f = format && typeof format === "object" ? format : {};
    const o = {};
    if (f.style === "percent") o.style = "percent";
    if (f.style === "compact") o.notation = "compact";
    const d = Number.isInteger(f.decimals) ? f.decimals : decimals;
    if (Number.isInteger(d) && d >= 0 && d <= 10) { o.minimumFractionDigits = d; o.maximumFractionDigits = d; }
    let s;
    try { s = new Intl.NumberFormat(pageLocale(), o).format(n); } catch (_) { s = new Intl.NumberFormat(undefined, o).format(n); }
    return typeof f.unit === "string" && f.unit ? s + " " + f.unit : s;
  }

  // decimalsOf is how many decimals n is written with, at most 3: an
  // animation's frames show no more than its end does.
  function decimalsOf(n) {
    const s = String(n);
    const i = s.indexOf(".");
    return i < 0 || /e/i.test(s) ? 0 : Math.min(s.length - i - 1, 3);
  }

  // countTo shows v in el, counting from the number shown before over 400
  // ms; text (the tree's placeholder) or nothing is shown as it is.
  function countTo(el, v, format) {
    const st = drawn(el);
    if (typeof v !== "number" || !Number.isFinite(v)) {
      st.tween++;
      st.num = undefined;
      el.textContent = v === undefined || v === null || v === "" ? "—" : str(v);
      return;
    }
    const from = st.num;
    if (from === undefined || from === v) {
      st.tween++;
      st.num = v;
      el.textContent = formatNumber(v, format);
      return;
    }
    const plain = !format || (format.style !== "percent" && format.style !== "compact");
    const d = plain ? Math.max(decimalsOf(v), decimalsOf(from)) : undefined;
    // st.num follows the frames, so a change that comes mid-count counts
    // on from the number shown.
    tween(st, 400, (k) => {
      st.num = k >= 1 ? v : from + (v - from) * k;
      el.textContent = k >= 1 ? formatNumber(v, format) : formatNumber(st.num, format, d);
    });
  }

  // drawDelta shows a stat's change: an arrow by its sign and a tone, good
  // when it goes the way the node calls good (up, unless good is down).
  function drawDelta(el, node) {
    const v = node.delta;
    if (v === undefined || v === null || v === "") { el.hidden = true; return; }
    el.hidden = false;
    if (typeof v !== "number" || !Number.isFinite(v)) {
      el.textContent = str(v);
      el.dataset.tone = "muted";
      el.removeAttribute("aria-label");
      return;
    }
    const up = v > 0, down = v < 0;
    const amount = formatNumber(Math.abs(v), node.format);
    el.dataset.dir = up ? "up" : down ? "down" : "flat";
    el.dataset.tone = !up && !down ? "muted" : up === (node.good !== "down") ? "good" : "bad";
    el.textContent = (up ? "▲ " : down ? "▼ " : "• ") + amount;
    el.setAttribute("aria-label", (up ? "+" : down ? "−" : "") + amount);
  }

  // drawSpark draws a stat's series, numbers or {v}, as a small line scaled
  // to its own range; fewer than two points draw nothing.
  function drawSpark(el, values) {
    const pts = [];
    for (const x of Array.isArray(values) ? values.slice(-1000) : []) {
      const n = toNumber(x && typeof x === "object" && !Array.isArray(x) ? (own(x, "v") ? x.v : undefined) : x);
      if (n !== undefined) pts.push(n);
    }
    if (pts.length < 2) { el.style.display = "none"; return; }
    el.style.removeProperty("display");
    let lo = Infinity, hi = -Infinity;
    for (const n of pts) { lo = Math.min(lo, n); hi = Math.max(hi, n); }
    const range = hi - lo || 1, step = 100 / (pts.length - 1);
    el.firstChild.setAttribute("points", pts.map((n, i) => (i * step).toFixed(2) + "," + (22 - (20 * (n - lo)) / range).toFixed(2)).join(" "));
  }

  function svg(tag, attrs) {
    const el = document.createElementNS(SVG_NS, tag);
    for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
    return el;
  }

  const TONES = ["good", "warn", "bad", "muted", "accent"];

  // drawGauge draws a gauge: radial (an arc and a needle) or linear (a
  // bar), its bands coloured by tone, the needle or bar easing to a new
  // value. Its shape is built again only when the tree changes it.
  function drawGauge(el, node) {
    const st = drawn(el);
    const kind = node.kind === "linear" ? "linear" : "radial";
    let min = Number(node.min), max = Number(node.max);
    if (!Number.isFinite(min)) min = 0;
    if (!Number.isFinite(max)) max = 100;
    if (!(min < max)) { min = 0; max = 100; }
    const bands = [];
    let prev = min;
    for (const b of Array.isArray(node.bands) ? node.bands : []) {
      const to = Number(b && b.to);
      if (!Number.isFinite(to) || to <= prev || to > max) continue;
      bands.push({ from: prev, to, tone: TONES.includes(b.tone) ? b.tone : "muted" });
      prev = to;
    }
    const shape = JSON.stringify([kind, min, max, bands]);
    if (st.shape !== shape) {
      st.shape = shape;
      buildGauge(el, st, kind, min, max, bands);
    }
    el.dataset.kind = kind;
    st.label.textContent = str(node.label);
    st.label.hidden = !node.label;
    el.setAttribute("aria-valuemin", String(min));
    el.setAttribute("aria-valuemax", String(max));
    const v = typeof node.value === "number" && Number.isFinite(node.value) ? node.value : undefined;
    if (v === undefined) {
      st.tween++;
      st.at = undefined;
      st.place(min, null);
      st.value.textContent = node.value === undefined || node.value === null || node.value === "" ? "—" : str(node.value);
      el.removeAttribute("aria-valuenow");
      return;
    }
    el.setAttribute("aria-valuenow", String(v));
    st.value.textContent = formatNumber(v, node.format);
    const tone = (bands.find((b) => v <= b.to) || {}).tone || null;
    const from = st.at;
    if (from === undefined || from === v) { st.tween++; st.at = v; st.place(v, tone); return; }
    tween(st, 400, (k) => { st.at = k >= 1 ? v : from + (v - from) * k; st.place(st.at, tone); });
  }

  function buildGauge(el, st, kind, min, max, bands) {
    const frac = (v) => Math.min(Math.max((v - min) / (max - min), 0), 1);
    let pic;
    if (kind === "radial") {
      const cx = 60, cy = 62, r = 50;
      const at = (f) => [cx - r * Math.cos(Math.PI * f), cy - r * Math.sin(Math.PI * f)];
      const arc = (f0, f1, tone) => {
        const [x0, y0] = at(f0), [x1, y1] = at(f1);
        const a = svg("path", { class: "fl-gauge-arc", d: `M ${x0.toFixed(2)} ${y0.toFixed(2)} A ${r} ${r} 0 0 1 ${x1.toFixed(2)} ${y1.toFixed(2)}` });
        if (tone) a.dataset.tone = tone;
        return a;
      };
      pic = svg("svg", { viewBox: "0 0 120 72", "aria-hidden": "true" });
      pic.appendChild(arc(0, 1, null));
      for (const b of bands) pic.appendChild(arc(frac(b.from), frac(b.to), b.tone));
      const needle = svg("line", { class: "fl-gauge-needle", x1: cx, y1: cy, x2: cx, y2: cy - r + 4 });
      pic.append(needle, svg("circle", { class: "fl-gauge-hub", cx, cy, r: 4 }));
      st.place = (v) => needle.setAttribute("transform", `rotate(${(-90 + 180 * frac(v)).toFixed(2)} ${cx} ${cy})`);
    } else {
      pic = svg("svg", { viewBox: "0 0 100 10", preserveAspectRatio: "none", "aria-hidden": "true" });
      pic.appendChild(svg("rect", { class: "fl-gauge-seg", x: 0, y: 0, width: 100, height: 10 }));
      for (const b of bands) {
        const s = svg("rect", { class: "fl-gauge-band", x: (100 * frac(b.from)).toFixed(2), y: 0, width: (100 * (frac(b.to) - frac(b.from))).toFixed(2), height: 10 });
        s.dataset.tone = b.tone;
        pic.appendChild(s);
      }
      const bar = svg("rect", { class: "fl-gauge-bar", x: 0, y: 2, width: 0, height: 6 });
      pic.appendChild(bar);
      st.place = (v, tone) => {
        bar.setAttribute("width", (100 * frac(v)).toFixed(2));
        if (tone) bar.dataset.tone = tone; else delete bar.dataset.tone;
      };
    }
    st.value = document.createElement("span");
    st.value.className = "fl-gauge-value";
    st.label = document.createElement("span");
    st.label.className = "fl-gauge-label";
    st.at = undefined;
    st.tween++;
    el.replaceChildren(pic, st.value, st.label);
  }

  // Clocks tick on one timer for the whole page, each second, with no
  // update from anyone; the timer stops when no clock is left in the page.
  const clocks = new Set();
  let clockTimer = null;

  function tickClocks() {
    for (const el of clocks) {
      if (!el.isConnected || els.get(el.dataset.flId) !== el) { clocks.delete(el); continue; }
      tickClock(el);
    }
    if (!clocks.size) { clearInterval(clockTimer); clockTimer = null; }
  }

  // tickClock shows a clock: the time now (in its tz), the time left until
  // at, or the time since it.
  function tickClock(el) {
    const c = drawn(el).clock;
    const out = el.lastChild;
    if (!c) return;
    const now = Date.now();
    if (c.mode === "time") {
      out.textContent = clockTime(now, c.tz);
      return;
    }
    if (!Number.isFinite(c.at)) { out.textContent = "—"; return; }
    const left = c.mode === "countdown" ? c.at - now : now - c.at;
    if (c.mode === "countdown" && left <= 0) el.dataset.done = ""; else delete el.dataset.done;
    out.textContent = durationText(Math.max(left, 0));
  }

  function clockTime(now, tz) {
    const o = { hour: "2-digit", minute: "2-digit", second: "2-digit" };
    if (tz) o.timeZone = tz;
    for (const loc of [pageLocale(), undefined]) {
      try { return new Intl.DateTimeFormat(loc, o).format(now); } catch (_) { /* an unknown locale or zone: try without */ }
      delete o.timeZone;
    }
    return new Date(now).toLocaleTimeString();
  }

  // durationText writes a duration as [d] [h:]mm:ss.
  function durationText(ms) {
    const s = Math.floor(ms / 1000);
    const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600), m = Math.floor((s % 3600) / 60);
    const two = (n) => String(n).padStart(2, "0");
    return (d ? d + "d " + two(h) + ":" : h ? h + ":" : "") + two(m) + ":" + two(s % 60);
  }

  // --- chart (RFC HR §5) ---------------------------------------------------
  // A chart is drawn in SVG by the page itself (D12): a plot in its own
  // units, stretched to its box, with the axis labels, the legend and the
  // readout as text beside it. A series' points are objects ({t, v}, as a
  // feed's append builds) or numbers. Values only ever become geometry or
  // text. An append slides the line in from the right rather than redrawing
  // it; hovering, touching or arrowing through the plot reads a point, on
  // the page only (no event).

  const CHART_W = 1000, CHART_H = 400, CHART_SERIES = 8, CHART_POINTS = 1000;

  function buildChart() {
    const el = document.createElement("div"); el.className = "fl-chart";
    const label = document.createElement("span"); label.className = "fl-chart-label";
    const body = document.createElement("div"); body.className = "fl-chart-body";
    const hi = document.createElement("span"); hi.className = "fl-chart-y fl-chart-y-hi";
    const lo = document.createElement("span"); lo.className = "fl-chart-y fl-chart-y-lo";
    const plot = svg("svg", { class: "fl-chart-plot", viewBox: `0 0 ${CHART_W} ${CHART_H}`, preserveAspectRatio: "none", role: "img", tabindex: "0" });
    const grid = svg("g", { class: "fl-chart-grid" });
    for (const f of [0.02, 0.5, 0.98]) grid.appendChild(svg("line", { x1: 0, x2: CHART_W, y1: f * CHART_H, y2: f * CHART_H }));
    const lines = svg("g", { class: "fl-chart-lines" });
    const rule = svg("line", { class: "fl-chart-rule", x1: 0, x2: 0, y1: 0, y2: CHART_H, visibility: "hidden" });
    plot.append(grid, lines, rule);
    // The marks and the readout are HTML over the plot, placed by percent:
    // the plot is stretched to its box, so a circle drawn in it would not
    // stay round.
    const canvas = document.createElement("div"); canvas.className = "fl-chart-canvas";
    const marks = document.createElement("div"); marks.className = "fl-chart-marks";
    const readout = document.createElement("div"); readout.className = "fl-chart-readout"; readout.hidden = true;
    canvas.append(plot, marks, readout);
    body.append(hi, lo, canvas);
    const xaxis = document.createElement("div"); xaxis.className = "fl-chart-x";
    const x0 = document.createElement("span"), x1 = document.createElement("span");
    xaxis.append(x0, x1);
    const legend = document.createElement("div"); legend.className = "fl-chart-legend";
    el.append(label, body, xaxis, legend);
    const st = drawn(el);
    st.parts = { label, hi, lo, plot, lines, rule, marks, readout, x0, x1, legend };
    plot.addEventListener("pointermove", (e) => pointChart(el, e));
    plot.addEventListener("pointerdown", (e) => pointChart(el, e));
    plot.addEventListener("pointerleave", (e) => { if (e.pointerType === "mouse") hideReadout(el); });
    plot.addEventListener("blur", () => hideReadout(el));
    plot.addEventListener("keydown", (e) => keyChart(el, e));
    return el;
  }

  // chartModel reads a chart node: its series' points as {x, y, xv} (x the
  // point's place on the x axis: a time in ms, a number, a category's
  // index, or the point's index; xv what the readout calls it), the x
  // axis's type and the y axis's settings.
  function chartModel(node) {
    const xs = node.x && typeof node.x === "object" ? node.x : {};
    const ys = node.y && typeof node.y === "object" ? node.y : {};
    const xkey = typeof xs.key === "string" ? xs.key : "t";
    const ykey = typeof ys.key === "string" ? ys.key : "v";
    const win = Number.isInteger(node.window) && node.window >= 2 ? Math.min(node.window, CHART_POINTS) : CHART_POINTS;
    const series = (Array.isArray(node.series) ? node.series : []).slice(0, CHART_SERIES).map((s) => {
      const pts = [];
      (Array.isArray(s.points) ? s.points : []).slice(-win).forEach((p, j) => {
        const obj = p && typeof p === "object" && !Array.isArray(p);
        const y = toNumber(obj ? (own(p, ykey) ? p[ykey] : undefined) : p);
        if (y !== undefined) pts.push({ xv: obj && own(p, xkey) ? p[xkey] : undefined, y, j });
      });
      return { label: str(s.label), tone: TONES.includes(s.tone) ? s.tone : null, pts };
    });
    let xtype = ["time", "category", "number"].includes(xs.type) ? xs.type : null;
    if (!xtype) {
      let first;
      for (const s of series) for (const p of s.pts) if (first === undefined && p.xv !== undefined && p.xv !== null) first = p.xv;
      xtype = first === undefined ? "index"
        : typeof first === "number" ? "number"
        : typeof first === "string" && /^\d{4}-\d{2}-\d{2}/.test(first) && Number.isFinite(Date.parse(first)) ? "time" : "category";
    }
    const cats = [];
    for (const s of series) {
      for (const p of s.pts) {
        if (xtype === "time") p.x = typeof p.xv === "string" ? Date.parse(p.xv) : toNumber(p.xv);
        else if (xtype === "number") p.x = toNumber(p.xv);
        else if (xtype === "category") {
          p.xv = p.xv === undefined || p.xv === null || typeof p.xv === "object" ? "" : String(p.xv);
          let i = cats.indexOf(p.xv);
          if (i < 0 && cats.length < CHART_POINTS) { cats.push(p.xv); i = cats.length - 1; }
          p.x = i < 0 ? NaN : i;
        } else p.x = p.j;
      }
      s.pts = s.pts.filter((p) => Number.isFinite(p.x));
      if (xtype === "time" || xtype === "number") s.pts.sort((a, b) => a.x - b.x);
    }
    return { xtype, cats, series, ys };
  }

  // linePath is a series' line through points [x, y]: straight segments, or
  // under a design's smooth curve (RFC HM Amendment 4) a Catmull-Rom curve
  // whose control points are held between each segment's ends, so the line
  // never passes above or below the values it joins.
  function linePath(pts, smooth) {
    const f = (v) => v.toFixed(1);
    if (!smooth || pts.length < 3) return pts.map((p, k) => (k ? "L" : "M") + f(p[0]) + " " + f(p[1])).join(" ");
    const clampY = (y, a, b) => Math.min(Math.max(y, Math.min(a, b)), Math.max(a, b));
    let d = "M" + f(pts[0][0]) + " " + f(pts[0][1]);
    for (let i = 0; i < pts.length - 1; i++) {
      const p0 = pts[Math.max(i - 1, 0)], p1 = pts[i], p2 = pts[i + 1], p3 = pts[Math.min(i + 2, pts.length - 1)];
      const c1 = [p1[0] + (p2[0] - p0[0]) / 6, clampY(p1[1] + (p2[1] - p0[1]) / 6, p1[1], p2[1])];
      const c2 = [p2[0] - (p3[0] - p1[0]) / 6, clampY(p2[1] - (p3[1] - p1[1]) / 6, p1[1], p2[1])];
      d += " C" + f(c1[0]) + " " + f(c1[1]) + " " + f(c2[0]) + " " + f(c2[1]) + " " + f(p2[0]) + " " + f(p2[1]);
    }
    return d;
  }

  // drawChart draws a chart node in el: its scales from the points (or the
  // tree's y.min and y.max), each series by its kind, the axis labels and
  // legend as text. A redraw whose x axis moved on (an append) slides the
  // series in from where they were.
  function drawChart(el, node) {
    const st = drawn(el), P = st.parts;
    const kind = ["line", "area", "bar", "sparkline"].includes(node.kind) ? node.kind : "line";
    el.dataset.kind = kind;
    P.label.textContent = str(node.label);
    P.label.hidden = !node.label;
    const m = chartModel(node);
    const all = m.series.flatMap((s) => s.pts);
    const category = m.xtype === "category" || kind === "bar";
    let xmin = Infinity, xmax = -Infinity, ymin = Infinity, ymax = -Infinity;
    for (const p of all) { xmin = Math.min(xmin, p.x); xmax = Math.max(xmax, p.x); ymin = Math.min(ymin, p.y); ymax = Math.max(ymax, p.y); }
    if (kind === "bar" || kind === "area") { ymin = Math.min(ymin, 0); ymax = Math.max(ymax, 0); }
    if (Number.isFinite(Number(m.ys.min)) && m.ys.min !== null) ymin = Number(m.ys.min);
    if (Number.isFinite(Number(m.ys.max)) && m.ys.max !== null) ymax = Number(m.ys.max);
    if (!all.length) { xmin = 0; xmax = 1; if (!Number.isFinite(ymin)) ymin = 0; if (!Number.isFinite(ymax)) ymax = 1; }
    if (!(ymin < ymax)) { const pad = Math.abs(ymin) * 0.1 || 1; ymin -= pad; ymax += pad; }
    // Bars and categories take a slot each: the distinct x places, in order.
    const slots = category ? [...new Set(all.map((p) => p.x))].sort((a, b) => a - b) : null;
    const X = category
      ? (x) => ((slots.indexOf(x) + 0.5) * CHART_W) / Math.max(slots.length, 1)
      : (x) => (xmax > xmin ? ((x - xmin) / (xmax - xmin)) * CHART_W : CHART_W / 2);
    const Y = (v) => CHART_H * 0.98 - ((Math.min(Math.max(v, ymin), ymax) - ymin) / (ymax - ymin)) * CHART_H * 0.96;
    const base = Y(Math.min(Math.max(0, ymin), ymax));

    const groups = m.series.map((s, i) => {
      const g = svg("g", { class: "fl-chart-series" });
      g.style.setProperty("--fl-c", s.tone ? `var(--fl-${s.tone})` : `var(--fl-series-${i + 1})`);
      if (kind === "bar") {
        const slot = CHART_W / Math.max(slots.length, 1), bw = (slot * 0.8) / Math.max(m.series.length, 1);
        for (const p of s.pts) {
          const x = X(p.x) - slot * 0.4 + i * bw, y = Y(p.y);
          g.appendChild(svg("rect", { class: "fl-chart-bar", x: x.toFixed(1), y: Math.min(y, base).toFixed(1), width: Math.max(bw - 2, 1).toFixed(1), height: Math.abs(base - y).toFixed(1) }));
        }
        return g;
      }
      const d = linePath(s.pts.map((p) => [X(p.x), Y(p.y)]), document.documentElement.dataset.flChartCurve === "smooth");
      if (kind === "area" && s.pts.length > 1) {
        g.appendChild(svg("path", { class: "fl-chart-area", d: d + ` L ${X(s.pts[s.pts.length - 1].x).toFixed(1)} ${base.toFixed(1)} L ${X(s.pts[0].x).toFixed(1)} ${base.toFixed(1)} Z` }));
      }
      if (s.pts.length > 1) g.appendChild(svg("path", { class: "fl-chart-line", d }));
      // One point: a zero-length stroke, which its round cap draws as a dot
      // that stays round however the plot is stretched.
      else if (s.pts.length === 1) g.appendChild(svg("path", { class: "fl-chart-dot", d: `M${X(s.pts[0].x).toFixed(1)} ${Y(s.pts[0].y).toFixed(1)} h0` }));
      return g;
    });
    P.lines.replaceChildren(...groups);

    // An append moved the x axis on: start the series where the points
    // stood before (shifted right by how far the axis moved) and slide them
    // to their new places, so the line comes in rather than redrawing.
    const prev = st.axis;
    const slides = !category && kind !== "bar" && (m.xtype === "time" || m.xtype === "number") && prev && prev.xtype === m.xtype &&
      xmax > prev.xmax && prev.xmax >= xmin && xmax > xmin && all.some((p) => p.x === prev.xmax);
    st.axis = { xtype: m.xtype, xmax };
    if (slides && !reducedMotion()) {
      const shift = ((xmax - prev.xmax) / (xmax - xmin)) * CHART_W;
      st.sliding = true;
      P.lines.setAttribute("transform", `translate(${shift.toFixed(1)} 0)`);
      tween(st, 300, (k) => {
        if (k >= 1) { P.lines.removeAttribute("transform"); st.sliding = false; return; }
        P.lines.setAttribute("transform", `translate(${((1 - k) * shift).toFixed(1)} 0)`);
      });
    } else {
      st.tween++;
      P.lines.removeAttribute("transform");
      st.sliding = false;
    }

    const fy = (v) => formatNumber(v, { decimals: Number.isInteger(m.ys.decimals) ? m.ys.decimals : undefined, unit: m.ys.unit });
    const span = xmax - xmin;
    const fx = (p) => m.xtype === "time" ? chartTime(p.x, span) : m.xtype === "number" ? formatNumber(p.x) : m.xtype === "category" ? p.xv : "";
    P.hi.textContent = all.length ? fy(ymax) : "";
    P.lo.textContent = all.length ? fy(ymin) : "";
    // A category axis names each slot, under it, while they fit; any other
    // names its two ends.
    const ends = all.slice().sort((a, b) => a.x - b.x);
    let names = ends.length ? [fx(ends[0]), ends.length > 1 ? fx(ends[ends.length - 1]) : ""] : ["", ""];
    let perSlot = false;
    if (category && slots.length && slots.length <= 12) {
      names = slots.map((x) => { const p = all.find((q) => q.x === x); return p ? fx(p) : ""; });
      perSlot = true;
    }
    const xaxis = P.x0.parentNode;
    xaxis.dataset.slots = perSlot ? "" : null;
    if (perSlot) xaxis.style.gridTemplateColumns = `repeat(${names.length}, minmax(0, 1fr))`;
    else { delete xaxis.dataset.slots; xaxis.style.removeProperty("grid-template-columns"); }
    const labels = names.map((n, i) => { const sp = (i === 0 ? P.x0 : i === 1 ? P.x1 : document.createElement("span")); sp.textContent = n; return sp; });
    xaxis.replaceChildren(...labels);

    const legend = m.series.map((s, i) => [s.label, s.tone ? `var(--fl-${s.tone})` : `var(--fl-series-${i + 1})`]);
    const lsig = JSON.stringify(legend);
    if (st.legend !== lsig) {
      st.legend = lsig;
      P.legend.replaceChildren(...legend.filter(([l]) => l).map(([l, c]) => {
        const item = document.createElement("span"); item.className = "fl-chart-key";
        item.style.setProperty("--fl-c", c);
        item.textContent = l;
        return item;
      }));
    }
    P.legend.hidden = !legend.some(([l]) => l);

    // What a screen reader hears: the chart's name and each series' last value.
    const last = m.series.filter((s) => s.pts.length).map((s) => (s.label ? s.label + " " : "") + fy(s.pts[s.pts.length - 1].y));
    P.plot.setAttribute("aria-label", [str(node.label), last.join(", ")].filter(Boolean).join(": ") || "chart");

    st.chart = { m, X, Y, fx, fy, xs: [...new Set(all.map((p) => X(p.x)))].sort((a, b) => a - b) };
    if (st.hover !== undefined) showReadout(el, st.hover);
  }

  function chartTime(ms, span) {
    const o = span > 36 * 3600 * 1000 ? { month: "short", day: "numeric" } : { hour: "2-digit", minute: "2-digit" };
    for (const loc of [pageLocale(), undefined]) {
      try { return new Intl.DateTimeFormat(loc, o).format(ms); } catch (_) { /* an unknown locale: try without */ }
    }
    return new Date(ms).toISOString();
  }

  // pointChart reads the point nearest where the person points.
  function pointChart(el, e) {
    const st = drawn(el);
    if (!st.chart) return;
    const r = st.parts.plot.getBoundingClientRect();
    if (!r.width) return;
    showReadout(el, ((e.clientX - r.left) / r.width) * CHART_W);
  }

  function keyChart(el, e) {
    const st = drawn(el);
    if (!st.chart || !st.chart.xs.length) return;
    if (e.key === "Escape") { hideReadout(el); return; }
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    const xs = st.chart.xs;
    let i = st.hover === undefined ? (e.key === "ArrowLeft" ? xs.length : -1) : nearestIndex(xs, st.hover);
    i = Math.min(Math.max(i + ((e.key === "ArrowRight") !== isRTL() ? 1 : -1), 0), xs.length - 1);
    showReadout(el, xs[i]);
  }

  function nearestIndex(xs, at) {
    let best = 0;
    for (let i = 1; i < xs.length; i++) if (Math.abs(xs[i] - at) < Math.abs(xs[best] - at)) best = i;
    return best;
  }

  // showReadout shows, at the x place nearest at, each series' value there:
  // a rule, a mark on each line, and the values as text.
  function showReadout(el, at) {
    const st = drawn(el), P = st.parts, c = st.chart;
    if (!c || !c.xs.length) { hideReadout(el); return; }
    const x = c.xs[nearestIndex(c.xs, at)];
    st.hover = x;
    P.rule.setAttribute("x1", x.toFixed(1));
    P.rule.setAttribute("x2", x.toFixed(1));
    P.rule.setAttribute("visibility", "visible");
    const rows = [], marks = [];
    let head = "";
    c.m.series.forEach((s, i) => {
      const p = s.pts.find((q) => Math.abs(c.X(q.x) - x) < 0.05);
      if (!p) return;
      if (!head) head = c.fx(p);
      const row = document.createElement("div");
      row.className = "fl-chart-key";
      row.style.setProperty("--fl-c", s.tone ? `var(--fl-${s.tone})` : `var(--fl-series-${i + 1})`);
      row.textContent = (s.label ? s.label + ": " : "") + c.fy(p.y);
      rows.push(row);
      const mk = document.createElement("span");
      mk.className = "fl-chart-mark";
      mk.style.left = ((x / CHART_W) * 100).toFixed(2) + "%";
      mk.style.top = ((c.Y(p.y) / CHART_H) * 100).toFixed(2) + "%";
      mk.style.setProperty("--fl-c", row.style.getPropertyValue("--fl-c"));
      marks.push(mk);
    });
    P.marks.replaceChildren(...marks);
    if (head) { const h = document.createElement("div"); h.className = "fl-chart-readout-head"; h.textContent = head; rows.unshift(h); }
    P.readout.replaceChildren(...rows);
    P.readout.hidden = !rows.length;
    const pct = (x / CHART_W) * 100;
    P.readout.style.left = pct.toFixed(1) + "%";
    P.readout.style.transform = `translateX(-${pct.toFixed(0)}%)`;
  }

  function hideReadout(el) {
    const st = drawn(el), P = st.parts;
    if (!P) return;
    st.hover = undefined;
    P.rule.setAttribute("visibility", "hidden");
    P.marks.replaceChildren();
    P.readout.hidden = true;
  }

  // --- table (RFC HR §5) ---------------------------------------------------
  // A table's rows are objects, drawn by its columns as text. Rows keep
  // their element by row_key, so a row whose shown values changed flashes
  // once and a new row slides in (neither under reduced motion, nor on the
  // first draw). A header sorts the rows on the page only (no event), unless
  // sortable is false. A selectable table's rows each carry a select
  // control (RFC HM §A5.5): the selection is the page's, sent as select.

  const TABLE_ROWS = 50, TABLE_MAX_ROWS = 1000;

  function drawTable(el, node) {
    const st = drawn(el);
    st.node = node;
    const [caption, thead, tbody] = el.firstChild.children;
    caption.textContent = str(node.label);
    caption.hidden = !node.label;
    const cols = (Array.isArray(node.columns) ? node.columns : []).filter((c) => c && typeof c.key === "string").slice(0, 24);
    // RFC HM §A5.5: sortable false keeps the headers as text; selectable
    // single or multi (with row_key) adds a select control to each row.
    const sortable = node.sortable !== false;
    const sel = (node.selectable === "single" || node.selectable === "multi") && typeof node.row_key === "string" ? node.selectable : "";
    const csig = JSON.stringify([cols, sortable, sel, sel ? node.row_key : ""]);
    if (st.cols !== csig) {
      st.cols = csig;
      st.sort = null;
      st.rows = new Map();
      st.selected = new Set();
      st.first = true;
      tbody.replaceChildren();
      const tr = document.createElement("tr");
      if (sel) { const th = document.createElement("th"); th.className = "fl-select-col"; tr.appendChild(th); }
      cols.forEach((c, i) => {
        const th = document.createElement("th");
        th.scope = "col";
        th.dataset.col = String(i);
        if (c.align) th.dataset.align = c.align;
        const name = str(c.label !== undefined && c.label !== null ? c.label : c.key);
        if (!sortable) {
          th.textContent = name;
          tr.appendChild(th);
          return;
        }
        const b = document.createElement("button");
        b.type = "button";
        b.textContent = name;
        sayShell(b, "aria", "sort", [name]);
        // Sorting is the page's own view: it sends nothing, so any click,
        // the person's or not, may sort.
        b.onclick = () => {
          const cur = st.sort || defaultSort(st.node);
          st.sort = { key: c.key, dir: cur && cur.key === c.key && cur.dir === "asc" ? "desc" : "asc" };
          drawTable(el, st.node);
        };
        th.appendChild(b);
        tr.appendChild(th);
      });
      thead.replaceChildren(tr);
    }
    const sort = st.sort || defaultSort(node);
    [...thead.querySelectorAll("th[data-col]")].forEach((th, i) => {
      const on = sort && cols[i] && sort.key === cols[i].key;
      th.setAttribute("aria-sort", on ? (sort.dir === "desc" ? "descending" : "ascending") : "none");
    });
    // The keys the core holds (its first TABLE_MAX_ROWS rows, lists.go): a
    // selected row that is gone leaves the selection, with no event.
    const held = new Set();
    if (sel) {
      for (const r of Array.isArray(node.rows) ? node.rows.slice(0, TABLE_MAX_ROWS) : []) {
        if (r && typeof r === "object" && !Array.isArray(r) && rowKeyOf(node, r) !== undefined) held.add(JSON.stringify(rowKeyOf(node, r)));
      }
      for (const k of [...st.selected]) if (!held.has(k)) st.selected.delete(k);
    }
    const off = sel ? 1 : 0, picked = new Set();
    let rows = (Array.isArray(node.rows) ? node.rows : []).filter((r) => r && typeof r === "object" && !Array.isArray(r));
    if (sort) {
      const dir = sort.dir === "desc" ? -1 : 1;
      rows = rows.map((r, i) => [r, i])
        .sort((a, b) => compareCells(own(a[0], sort.key) ? a[0][sort.key] : undefined, own(b[0], sort.key) ? b[0][sort.key] : undefined, dir) || a[1] - b[1])
        .map((x) => x[0]);
    }
    const max = Number.isInteger(node.max_rows) && node.max_rows > 0 ? Math.min(node.max_rows, TABLE_MAX_ROWS) : TABLE_ROWS;
    rows = rows.slice(0, max);
    const animate = !st.first && !reducedMotion();
    const next = new Map(), trs = [];
    rows.forEach((r, i) => {
      const k = typeof node.row_key === "string" && own(r, node.row_key) ? r[node.row_key] : undefined;
      let key = typeof k === "string" || typeof k === "number" ? "k:" + k : "i:" + i;
      if (next.has(key)) key = "i:" + i + ":" + key;
      const cells = cols.map((c) => own(r, c.key) ? r[c.key] : undefined);
      const texts = cells.map((v, j) => cellText(v, cols[j].format));
      const sig = JSON.stringify(texts);
      let row = st.rows.get(key);
      if (!row) {
        const tr = document.createElement("tr");
        for (let j = 0; j < cols.length + off; j++) tr.appendChild(document.createElement("td"));
        if (off) tr.firstChild.className = "fl-select-cell";
        row = { tr, sig: null };
        if (animate) replay(tr, "fl-tr-enter");
      } else if (row.sig !== sig && animate) {
        replay(row.tr, "fl-tr-flash");
      }
      if (off) drawRowSelect(el, row.tr.firstChild, node, rowKeyOf(node, r), held, picked);
      if (row.sig !== sig) {
        texts.forEach((t, j) => {
          const td = row.tr.children[j + off];
          td.textContent = t;
          const align = cols[j].align || (toNumber(cells[j]) !== undefined && typeof cells[j] !== "boolean" ? "end" : "");
          if (align) td.dataset.align = align; else delete td.dataset.align;
        });
        row.sig = sig;
      }
      next.set(key, row);
      trs.push(row.tr);
    });
    st.rows = next;
    st.first = false;
    setChildren(tbody, trs);
  }

  // drawRowSelect puts a row's select control in its first cell: a radio
  // (single) or a checkbox (multi), only for the first row of a key the
  // core holds (picked notes the keys given one).
  function drawRowSelect(el, td, node, k, held, picked) {
    const kj = k === undefined ? "" : JSON.stringify(k);
    if (k === undefined || !held.has(kj) || picked.has(kj)) { td.replaceChildren(); return; }
    picked.add(kj);
    const type = node.selectable === "multi" ? "checkbox" : "radio";
    let input = td.firstChild;
    if (!input || input.type !== type) {
      input = document.createElement("input");
      input.type = type;
      input.dataset.flPart = "row";
      td.replaceChildren(input);
    }
    input.name = "fl-select-" + node.id;
    input.dataset.flKey = kj;
    input.checked = drawn(el).selected.has(kj);
    sayShell(input, "aria", "select_row");
    input.onchange = (e) => { if (e.isTrusted) tableSelect(el, k, input.checked); };
  }

  function defaultSort(node) {
    const s = node && node.sort;
    return s && typeof s === "object" && typeof s.key === "string" ? { key: s.key, dir: s.dir === "desc" ? "desc" : "asc" } : null;
  }

  // compareCells orders two cells: numbers by value, other text in the
  // page's collation; an empty cell goes last whichever way the column
  // sorts.
  function compareCells(a, b, dir) {
    const ea = a === undefined || a === null || a === "", eb = b === undefined || b === null || b === "";
    if (ea || eb) return ea === eb ? 0 : ea ? 1 : -1;
    const na = typeof a === "boolean" ? undefined : toNumber(a), nb = typeof b === "boolean" ? undefined : toNumber(b);
    if (na !== undefined && nb !== undefined) return (na - nb) * dir;
    let c;
    try { c = String(a).localeCompare(String(b), pageLocale(), { numeric: true }); } catch (_) { c = String(a).localeCompare(String(b)); }
    return c * dir;
  }

  // cellText is a cell as the person reads it: a number by its column's
  // format, a time or a date in the page's locale, any other scalar as
  // text; an object or nothing is empty.
  function cellText(v, format) {
    if (v === undefined || v === null || typeof v === "object") return "";
    const f = format && typeof format === "object" ? format : {};
    if (f.style === "time" || f.style === "date") {
      const ms = typeof v === "number" ? v : Date.parse(String(v));
      if (!Number.isFinite(ms)) return String(v);
      const o = f.style === "time" ? { hour: "2-digit", minute: "2-digit" } : { year: "numeric", month: "short", day: "numeric" };
      for (const loc of [pageLocale(), undefined]) {
        try { return new Intl.DateTimeFormat(loc, o).format(ms); } catch (_) { /* an unknown locale: try without */ }
      }
      return String(v);
    }
    if (typeof v === "number" && Number.isFinite(v)) return formatNumber(v, f);
    if (typeof v === "string" && (Number.isInteger(f.decimals) || f.unit || f.style)) {
      const n = toNumber(v);
      if (n !== undefined) return formatNumber(n, f);
    }
    return String(v);
  }

  // replay starts a one-off animation class on el again, even when it is
  // still running.
  function replay(el, cls) {
    el.classList.remove(cls);
    void el.offsetWidth;
    el.classList.add(cls);
    el.addEventListener("animationend", () => el.classList.remove(cls), { once: true });
  }

  // --- map (RFC HR §6) -----------------------------------------------------
  // A map places markers by latitude and longitude over tiles the core
  // serves from the page's own origin (./_fluid/tiles/z/x/y, Web Mercator,
  // 256 px), so the page loads nothing from anyone else. Whether tiles are
  // served, and their attribution, the page reads once from ./_fluid/map;
  // without them the markers sit on a plain ground. A marker keeps its
  // element by id and glides to a new place; a trail is a line through its
  // points. The person pans by dragging or with the arrow keys and zooms
  // with the buttons, + and -, or a double click, on the page only (no
  // event). Values become positions and text, never markup or an address.

  const TILE = 256, MAP_MARKERS = 500, MAP_TRAIL = 1000, MAP_MAX_ZOOM = 22, MERC_LAT = 85.0511;
  let mapInfo = null; // the promise of ./_fluid/map's answer
  const maps = new Set();

  function latLon(v) {
    if (!v || typeof v !== "object" || Array.isArray(v)) return null;
    const lat = toNumber(v.lat), lon = toNumber(v.lon);
    if (lat === undefined || lon === undefined || Math.abs(lat) > MERC_LAT || Math.abs(lon) > 180) return null;
    return { lat, lon };
  }

  // worldX and worldY are a place's pixel on the whole world's map at zoom z.
  function worldX(lon, z) { return ((lon + 180) / 360) * TILE * Math.pow(2, z); }
  function worldY(lat, z) {
    const s = Math.sin((lat * Math.PI) / 180);
    return (0.5 - Math.log((1 + s) / (1 - s)) / (4 * Math.PI)) * TILE * Math.pow(2, z);
  }
  function lonOf(x, z) { return (x / (TILE * Math.pow(2, z))) * 360 - 180; }
  function latOf(y, z) {
    const n = Math.PI - (2 * Math.PI * y) / (TILE * Math.pow(2, z));
    return (180 / Math.PI) * Math.atan(Math.sinh(n));
  }

  function readMapInfo() {
    if (!mapInfo) {
      mapInfo = fetch("./_fluid/map", { credentials: "same-origin" })
        .then((res) => (res.ok ? res.json() : { tiles: false }))
        .then((i) => ({
          tiles: !!(i && i.tiles === true),
          attribution: i && typeof i.attribution === "string" ? i.attribution : "",
          maxZoom: i && Number.isInteger(i.max_zoom) ? Math.min(Math.max(i.max_zoom, 0), MAP_MAX_ZOOM) : MAP_MAX_ZOOM,
        }))
        .catch(() => ({ tiles: false, attribution: "", maxZoom: MAP_MAX_ZOOM }));
      mapInfo.then((info) => {
        for (const el of maps) {
          if (!el.isConnected) { maps.delete(el); continue; }
          const st = drawn(el);
          st.info = info;
          if (st.view) { st.view.z = Math.min(st.view.z, info.maxZoom); placeMap(el); }
        }
      });
    }
    return mapInfo;
  }

  function buildMap() {
    const el = document.createElement("div"); el.className = "fl-map";
    const label = document.createElement("span"); label.className = "fl-map-label";
    const view = document.createElement("div"); view.className = "fl-map-view"; view.tabIndex = 0;
    view.setAttribute("role", "img");
    const tiles = document.createElement("div"); tiles.className = "fl-map-tiles";
    const trail = svg("svg", { class: "fl-map-trail", "aria-hidden": "true" });
    trail.appendChild(svg("path", {}));
    const markers = document.createElement("div"); markers.className = "fl-map-markers";
    const zoom = document.createElement("div"); zoom.className = "fl-map-zoom";
    const zin = document.createElement("button"); zin.type = "button"; zin.textContent = "+"; zin.setAttribute("aria-label", "Zoom in");
    const zout = document.createElement("button"); zout.type = "button"; zout.textContent = "−"; zout.setAttribute("aria-label", "Zoom out");
    zoom.append(zin, zout);
    const attr = document.createElement("span"); attr.className = "fl-map-attr"; attr.hidden = true;
    view.append(tiles, trail, markers, zoom, attr);
    el.append(label, view);
    const st = drawn(el);
    st.parts = { label, view, tiles, trail, markers, attr };
    st.tileEls = new Map();
    st.markerEls = new Map();
    st.info = null;
    maps.add(el);
    readMapInfo().then((info) => { st.info = info; });
    zin.addEventListener("click", () => zoomMap(el, 1));
    zout.addEventListener("click", () => zoomMap(el, -1));
    view.addEventListener("dblclick", (e) => { if (!e.target.closest("button")) zoomMap(el, 1); });
    view.addEventListener("keydown", (e) => keyMap(el, e));
    view.addEventListener("pointerdown", (e) => {
      if (e.button !== 0 || e.target.closest("button")) return;
      st.drag = { id: e.pointerId, x: e.clientX, y: e.clientY };
      if (view.setPointerCapture) view.setPointerCapture(e.pointerId);
    });
    view.addEventListener("pointermove", (e) => {
      const d = st.drag;
      if (!d || d.id !== e.pointerId || !st.view) return;
      panMap(el, d.x - e.clientX, d.y - e.clientY);
      d.x = e.clientX; d.y = e.clientY;
    });
    const end = (e) => { if (st.drag && st.drag.id === e.pointerId) st.drag = null; };
    view.addEventListener("pointerup", end);
    view.addEventListener("pointercancel", end);
    // A box that changes size is fitted again while the tree still leads.
    if (typeof ResizeObserver === "function") {
      new ResizeObserver(() => {
        if (!st.view) return;
        if (!st.moved && st.model) {
          const v = fitView(st.model, view, st.info ? st.info.maxZoom : MAP_MAX_ZOOM);
          if (v) st.view = v;
        }
        placeMap(el);
      }).observe(view);
    }
    return el;
  }

  // mapModel reads a map node: its markers (unique ids, placeable, at most
  // 500) and its trail's places (at most 1000). A trail point is {lat, lon},
  // or a feed's append {t, v} with v a {lat, lon}.
  function mapModel(node) {
    const markers = [];
    const ids = new Set();
    for (const m of (Array.isArray(node.markers) ? node.markers : []).slice(0, MAP_MARKERS)) {
      const p = latLon(m);
      if (!p || (typeof m.id !== "string" && typeof m.id !== "number")) continue;
      const id = String(m.id);
      if (ids.has(id)) continue;
      ids.add(id);
      markers.push({ id, lat: p.lat, lon: p.lon, label: typeof m.label === "string" || typeof m.label === "number" ? String(m.label) : "",
        tone: TONES.includes(m.tone) ? m.tone : null });
    }
    const trail = [];
    for (const t of (Array.isArray(node.trail) ? node.trail : []).slice(-MAP_TRAIL)) {
      const p = latLon(t) || (t && typeof t === "object" ? latLon(t.v) : null);
      if (p) trail.push(p);
    }
    return { markers, trail, center: latLon(node.center), zoom: Number.isInteger(node.zoom) ? Math.min(Math.max(node.zoom, 0), MAP_MAX_ZOOM) : null };
  }

  function drawMap(el, node) {
    const st = drawn(el), P = st.parts;
    P.label.textContent = str(node.label);
    P.label.hidden = !node.label;
    const m = mapModel(node);
    st.model = m;
    const maxZoom = st.info ? st.info.maxZoom : MAP_MAX_ZOOM;
    // The view follows the tree until the person moves the map: its center
    // and zoom when it gives them, else the markers and trail fitted once.
    const key = JSON.stringify([m.center, m.zoom]);
    if (!st.moved && (st.viewKey !== key || !st.view || (!m.center && !st.fitted))) {
      st.viewKey = key;
      const v = fitView(m, P.view, maxZoom);
      if (v) { st.view = v; st.fitted = !m.center && (m.markers.length > 0 || m.trail.length > 0); }
    }
    if (!st.view) st.view = { lat: 0, lon: 0, z: 1 };
    // Markers: kept by id; one that moved glides there, a new one appears
    // where it is, one gone is removed.
    const seen = new Set();
    for (const mk of m.markers) {
      seen.add(mk.id);
      let it = st.markerEls.get(mk.id);
      if (!it) {
        const e = document.createElement("div"); e.className = "fl-map-marker";
        const pin = document.createElement("span"); pin.className = "fl-map-pin";
        const lab = document.createElement("span"); lab.className = "fl-map-mlabel";
        e.append(pin, lab);
        P.markers.appendChild(e);
        it = { el: e, at: { lat: mk.lat, lon: mk.lon }, tween: 0 };
        st.markerEls.set(mk.id, it);
      }
      it.el.dataset.markerId = mk.id;
      it.el.lastChild.textContent = mk.label;
      it.el.lastChild.hidden = !mk.label;
      if (mk.tone) it.el.dataset.tone = mk.tone; else delete it.el.dataset.tone;
      it.el.style.setProperty("--fl-c", mk.tone ? `var(--fl-${mk.tone})` : "var(--fl-accent)");
      if (it.at.lat !== mk.lat || it.at.lon !== mk.lon) {
        const from = { lat: it.at.lat, lon: it.at.lon };
        tween(it, 600, (k) => {
          it.at = { lat: from.lat + (mk.lat - from.lat) * k, lon: from.lon + (mk.lon - from.lon) * k };
          placeMarker(el, it);
        });
      }
    }
    for (const [id, it] of st.markerEls) {
      if (!seen.has(id)) { it.tween++; it.el.remove(); st.markerEls.delete(id); }
    }
    const names = m.markers.map((mk) => mk.label).filter(Boolean).slice(0, 20);
    P.view.setAttribute("aria-label", [str(node.label) || "map", m.markers.length + " markers" + (names.length ? ": " + names.join(", ") : "")].join(": "));
    placeMap(el);
  }

  // fitView is the view the tree asks for: its center and zoom, or the
  // markers and trail fitted in the view's box at the deepest zoom that
  // holds them.
  function fitView(m, view, maxZoom) {
    const pts = m.markers.concat(m.trail);
    if (m.center) {
      return { lat: m.center.lat, lon: m.center.lon, z: Math.min(m.zoom !== null ? m.zoom : pts.length ? fitZoom(pts, view, maxZoom) : 10, maxZoom) };
    }
    if (!pts.length) return m.zoom !== null ? { lat: 0, lon: 0, z: Math.min(m.zoom, maxZoom) } : null;
    let lo = Infinity, hi = -Infinity, w = Infinity, e = -Infinity;
    for (const p of pts) { lo = Math.min(lo, p.lat); hi = Math.max(hi, p.lat); w = Math.min(w, p.lon); e = Math.max(e, p.lon); }
    const z = m.zoom !== null ? Math.min(m.zoom, maxZoom) : fitZoom(pts, view, maxZoom);
    // The middle in pixels, so the fit is even on the Mercator map.
    return { lat: latOf((worldY(lo, z) + worldY(hi, z)) / 2, z), lon: (w + e) / 2, z };
  }

  function fitZoom(pts, view, maxZoom) {
    const W = Math.max(view.clientWidth, 64) - 48, H = Math.max(view.clientHeight, 64) - 48;
    let lo = Infinity, hi = -Infinity, w = Infinity, e = -Infinity;
    for (const p of pts) { lo = Math.min(lo, p.lat); hi = Math.max(hi, p.lat); w = Math.min(w, p.lon); e = Math.max(e, p.lon); }
    for (let z = Math.min(maxZoom, 16); z > 0; z--) {
      if (worldX(e, z) - worldX(w, z) <= W && worldY(lo, z) - worldY(hi, z) <= H) return z;
    }
    return 0;
  }

  // placeMap draws the view: its tiles, the trail and every marker.
  function placeMap(el) {
    const st = drawn(el), P = st.parts, v = st.view;
    if (!v) return;
    const W = P.view.clientWidth, H = P.view.clientHeight;
    const cx = worldX(v.lon, v.z), cy = worldY(v.lat, v.z);
    const ox = cx - W / 2, oy = cy - H / 2;
    st.origin = { x: ox, y: oy, z: v.z };
    const info = st.info;
    el.dataset.tiles = info && info.tiles ? "on" : "off";
    P.attr.textContent = info && info.tiles ? info.attribution : "";
    P.attr.hidden = !(info && info.tiles && info.attribution);
    // Tiles: those the view shows, x wrapping round the world, y not.
    const want = new Set();
    if (info && info.tiles) {
      const n = Math.pow(2, v.z);
      for (let ty = Math.floor(oy / TILE); ty <= Math.floor((oy + H) / TILE); ty++) {
        if (ty < 0 || ty >= n) continue;
        for (let tx = Math.floor(ox / TILE); tx <= Math.floor((ox + W) / TILE); tx++) {
          const wx = ((tx % n) + n) % n;
          const k = v.z + "/" + tx + "/" + ty;
          want.add(k);
          let img = st.tileEls.get(k);
          if (!img) {
            img = document.createElement("img");
            img.alt = ""; img.draggable = false; img.decoding = "async";
            img.className = "fl-map-tile";
            img.src = "./_fluid/tiles/" + v.z + "/" + wx + "/" + ty;
            st.tileEls.set(k, img);
            P.tiles.appendChild(img);
          }
          img.style.transform = `translate(${(tx * TILE - ox).toFixed(1)}px, ${(ty * TILE - oy).toFixed(1)}px)`;
        }
      }
    }
    for (const [k, img] of st.tileEls) if (!want.has(k)) { img.remove(); st.tileEls.delete(k); }
    // The trail, in the view's pixels.
    P.trail.setAttribute("viewBox", `0 0 ${Math.max(W, 1)} ${Math.max(H, 1)}`);
    const tr = st.model ? st.model.trail : [];
    P.trail.firstChild.setAttribute("d", tr.length > 1
      ? tr.map((p, i) => (i ? "L" : "M") + (worldX(p.lon, v.z) - ox).toFixed(1) + " " + (worldY(p.lat, v.z) - oy).toFixed(1)).join(" ") : "");
    for (const it of st.markerEls.values()) placeMarker(el, it);
  }

  function placeMarker(el, it) {
    const o = drawn(el).origin;
    if (!o) return;
    it.el.style.transform = `translate(${(worldX(it.at.lon, o.z) - o.x).toFixed(1)}px, ${(worldY(it.at.lat, o.z) - o.y).toFixed(1)}px)`;
  }

  function panMap(el, dx, dy) {
    const st = drawn(el), v = st.view;
    if (!v) return;
    const n = TILE * Math.pow(2, v.z);
    const y = Math.min(Math.max(worldY(v.lat, v.z) + dy, 0), n);
    let lon = lonOf(worldX(v.lon, v.z) + dx, v.z);
    lon = ((((lon + 180) % 360) + 360) % 360) - 180;
    st.view = { lat: Math.max(Math.min(latOf(y, v.z), MERC_LAT), -MERC_LAT), lon, z: v.z };
    st.moved = true;
    placeMap(el);
  }

  function zoomMap(el, by) {
    const st = drawn(el), v = st.view;
    if (!v) return;
    const maxZoom = st.info ? st.info.maxZoom : MAP_MAX_ZOOM;
    const z = Math.min(Math.max(v.z + by, 0), maxZoom);
    if (z === v.z) return;
    st.view = { lat: v.lat, lon: v.lon, z };
    st.moved = true;
    placeMap(el);
  }

  function keyMap(el, e) {
    const step = 64;
    const moves = { ArrowLeft: [-step, 0], ArrowRight: [step, 0], ArrowUp: [0, -step], ArrowDown: [0, step] };
    if (moves[e.key]) { e.preventDefault(); panMap(el, moves[e.key][0], moves[e.key][1]); }
    else if (e.key === "+" || e.key === "=") { e.preventDefault(); zoomMap(el, 1); }
    else if (e.key === "-" || e.key === "_") { e.preventDefault(); zoomMap(el, -1); }
  }

  // --- custom components (RFC HM §6, Amendment 3) ------------------------
  // A node of type x-<name> is drawn in a frame of its own: an opaque origin
  // (sandbox allow-scripts and nothing more) at the core's component
  // host, an address that carries no credential. The page fetches the
  // component's file (./_fluid/component/<name>.js) and hands its source and
  // props to the frame on a MessageChannel of its own, so the agent's code
  // never sees this page's address or its capability. What the component
  // emits comes back on that channel only, and is posted to
  // ./_fluid/component-event: the core publishes it as the component's,
  // never as the person's.

  const COMPONENT_HOST = (() => {
    const at = location.pathname.indexOf("/v1/workspaces/exposures/");
    return (at >= 0 ? location.pathname.slice(0, at) : "") + "/v1/fluid/component-host";
  })();

  // The served policy's frame-src 'self' lets a frame load any page on this
  // origin, a workspace's exposed page among them, and such a page could
  // answer the ping below as the host does. So the page adds a policy of
  // its own, before it draws a frame, that allows the component host's
  // exact address only (a path with no trailing slash matches only
  // itself); a navigation a component makes of its frame is refused. The
  // page builds it because only the page knows the host's address behind a
  // reverse proxy's path prefix. Policies add up: neither can widen the
  // other. A host the policy cannot express (an IPv6 literal) refuses every
  // frame, the component host's too: components are not drawn there.
  if (!snapshotMode) {
    const pin = document.createElement("meta");
    pin.httpEquiv = "Content-Security-Policy";
    pin.content = "frame-src " + location.protocol + "//" + location.host + COMPONENT_HOST;
    document.head.appendChild(pin);
  }
  const frames = new Map(); // node id -> {frame, name, props, ready, verified, nonce, port, pingTimer, loads, loadAt}

  // PONG_WAIT is how long a frame has, after it loads, to answer the page's
  // ping before the page tears it down.
  const PONG_WAIT = 5000;
  const emitBudget = { tokens: 10, at: Date.now() };

  const RESERVED = ["id", "type", "on", "children", "bind", "from"];

  function componentProps(node) {
    const out = {};
    for (const [k, v] of Object.entries(node)) if (!RESERVED.includes(k)) out[k] = v;
    return out;
  }

  function componentType(type) {
    return /^x-[a-z0-9-]{1,48}$/.test(type) ? type.slice(2) : null;
  }

  const component = {
    create: (node) => {
      if (snapshotMode) {
        // A snapshot runs no model-written code (RFC IE §4.4): the
        // component's box, labelled, and a notice that it was skipped.
        const box = document.createElement("div");
        box.className = "fl-component-placeholder";
        box.textContent = "Custom component: " + (componentType(node.type) || str(node.type));
        return box;
      }
      const frame = document.createElement("iframe");
      frame.className = "fl-component";
      frame.setAttribute("sandbox", "allow-scripts");
      frame.setAttribute("referrerpolicy", "no-referrer");
      frame.setAttribute("title", str(node.title || node.alt || node.type));
      frames.set(node.id, { frame, name: componentType(node.type), props: null, ready: false, verified: false, nonce: "", port: null, pingTimer: 0, loads: 0, loadAt: 0 });
      frame.addEventListener("load", () => frameLoaded(node.id, frame));
      frame.src = COMPONENT_HOST;
      return frame;
    },
    update: (el, node) => {
      const c = frames.get(node.id);
      if (!c || c.frame !== el) return;
      const props = componentProps(node);
      const text = JSON.stringify(props);
      if (c.ready && c.props !== text) toComponent(c, { fluidComponent: 1, type: "update", props });
      c.props = text;
    },
  };

  // frameLoaded runs on each load of a component's frame: its first, a
  // reload when the frame moved in the page, or a navigation of the
  // component's own making. The ping hands the frame's new document a
  // MessageChannel port with this load's nonce; the page says nothing more
  // to the frame until it answers on that port, which only the component
  // host does: a document the frame navigated to never gets the
  // component's props, design or updates, and is torn down. Everything
  // after the ping goes on the port, never to the frame's window, so
  // nothing the page says reaches a document the frame moved to before its
  // load event: the port stayed with the document it was handed to.
  //
  // The ping detects a document that does not cooperate; it is no proof of
  // origin. What holds the frame to the component host is the policy the
  // page added above (frame-src the host's exact address): a navigation to
  // any other page, one the agent's own workspace serves here included, is
  // refused, so the frame is left on an error document that cannot answer.
  function frameLoaded(id, frame) {
    const c = frames.get(id);
    if (!c || c.frame !== frame || !frame.contentWindow) return;
    c.ready = false;
    c.verified = false;
    closePort(c);
    const bytes = new Uint8Array(16);
    crypto.getRandomValues(bytes);
    c.nonce = Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
    const ch = new MessageChannel();
    c.port = ch.port1;
    ch.port1.onmessage = (e) => fromComponent(id, c, ch.port1, e.data);
    clearTimeout(c.pingTimer);
    c.pingTimer = setTimeout(() => { if (frames.get(id) === c && !c.verified) tearDownComponent(id, c); }, PONG_WAIT);
    // The frame's origin is opaque, so no target origin can name it; the
    // ping carries only the nonce and the port.
    frame.contentWindow.postMessage({ fluidComponent: 1, type: "ping", nonce: c.nonce }, "*", [ch.port2]);
  }

  function toComponent(c, m) {
    if (c.port) c.port.postMessage(m);
  }

  function closePort(c) {
    if (!c.port) return;
    c.port.onmessage = null;
    c.port.close();
    c.port = null;
  }

  // tearDownComponent ends a component frame that is no longer the
  // component host's: the page forgets it, points it at an empty document
  // and tells the person. A later render that draws the node again builds
  // a new frame.
  function tearDownComponent(id, c) {
    frames.delete(id);
    clearTimeout(c.pingTimer);
    c.ready = false;
    c.verified = false;
    closePort(c);
    c.frame.classList.add("fl-component-gone");
    c.frame.src = "about:blank";
    if (els.get(id) === c.frame) els.delete(id);
    toast("A part of this page stopped working and was removed.");
  }

  async function loadComponent(id, c) {
    let source;
    try {
      const res = await fetch("./_fluid/component/" + encodeURIComponent(c.name) + ".js", { credentials: "same-origin" });
      if (!res.ok) throw new Error(String(res.status));
      source = await res.text();
    } catch (_) {
      toast("A part of this page could not be loaded.");
      return;
    }
    if (frames.get(id) !== c || !c.verified || !c.port) return;
    c.ready = true;
    toComponent(c, { fluidComponent: 1, type: "load", node: id, source, props: JSON.parse(c.props || "{}") });
    const m = designMessage();
    if (m) toComponent(c, m);
  }

  function dropComponent(id) {
    const c = frames.get(id);
    if (!c) return;
    frames.delete(id);
    clearTimeout(c.pingTimer);
    if (c.ready) toComponent(c, { fluidComponent: 1, type: "unmount" });
    closePort(c);
  }

  // takeLoad lets a frame have its component's file again only when it has
  // plausibly reloaded (moved in the page): each load costs a fetch of up to
  // 512 KiB through the worker, and the component's own code can make its
  // frame load again. At most one each two seconds, and twenty in a frame's
  // life.
  function takeLoad(c) {
    const now = Date.now();
    if (c.loads >= 20 || (c.loads > 0 && now - c.loadAt < 2000)) return false;
    c.loads += 1;
    c.loadAt = now;
    return true;
  }

  // takeEmit allows the components ten events at once and one more each
  // 200 ms: the link bounds what is published, this keeps a loop in a
  // component from flooding it.
  function takeEmit() {
    const now = Date.now();
    emitBudget.tokens = Math.min(10, emitBudget.tokens + (now - emitBudget.at) / 200);
    emitBudget.at = now;
    if (emitBudget.tokens < 1) return false;
    emitBudget.tokens -= 1;
    return true;
  }

  // fromComponent takes a message on a component's port: only the port of
  // the frame's current load is heard.
  function fromComponent(id, c, port, m) {
    if (frames.get(id) !== c || c.port !== port) return;
    if (!m || m.fluidComponent !== 1) return;
    if (m.type === "pong") {
      // The answer to this load's ping: the frame is the component host.
      if (c.verified || typeof m.nonce !== "string" || m.nonce !== c.nonce) return;
      c.verified = true;
      clearTimeout(c.pingTimer);
      if (takeLoad(c)) loadComponent(id, c);
      return;
    }
    if (!c.verified) return; // nothing is taken from a frame before it answers
    if (m.type === "size" && Number.isFinite(m.height)) c.frame.style.height = Math.min(Math.max(m.height, 16), 2000) + "px";
    else if (m.type === "emit" && typeof m.name === "string" && !viewer && takeEmit()) {
      // The node is the frame's own, whatever the message says.
      const body = { node: id, name: m.name };
      if (m.value !== null && m.value !== undefined) body.value = m.value;
      post("./_fluid/component-event", body).catch(() => {});
    }
  }

  // --- what the person does ----------------------------------------------

  function bindValue(node, value) {
    if (!node.bind) return;
    local[node.bind] = value;
    localBound = true;
    scheduleState();
  }

  // unbindValue drops a field's bound value while it holds none the core
  // would take (a number out of range, a date half typed): the core refuses
  // a state post whole when one value breaks its input's rule.
  function unbindValue(node) {
    if (!node.bind || !(node.bind in local)) return;
    delete local[node.bind];
    localBound = true;
    scheduleState();
  }

  // The core merges a state post into the stored state: a half the post
  // leaves out is kept. So the page sends local only once the person has
  // bound something since this load (another view of the surface, or this
  // one before a reload, may hold the person's input), and the host
  // context once the client has given one.
  // Throttled, it tries again, so the last state is the one kept: after the
  // core's Retry-After where the browser lets the page read it (a framed
  // page's fetch is cross-origin, and the header is not safelisted), else
  // in 5 seconds.
  function scheduleState(delay) {
    clearTimeout(stateTimer);
    stateTimer = setTimeout(() => {
      const body = {};
      // A viewer posts their host context alone (RFC IH §6.3).
      if (localBound && !viewer) body.local = local;
      const h = hostForState();
      if (h) body.host = h;
      if (!body.local && !body.host) return;
      post("./_fluid/state", body).then((res) => {
        if (res.status !== 429) return;
        const s = parseInt(res.headers.get("Retry-After"), 10);
        scheduleState(Math.min(Math.max(Number.isFinite(s) ? s : 5, 1), 60) * 1000);
      }, () => {});
    }, delay || (snapshotMode ? 50 : 1000));
  }

  // tz, when given, is the page's zone beside a date's value (RFC HM
  // Amendment 5): display context the core passes on, never the value.
  const VIEWER_OWN = new Set(["tabs", "dialog", "video", "audio", "lottie"]);
  async function send(node, h, value, tz, chained) {
    if (viewer) {
      // A tab switched, a dialog closed or a clip played is the viewer's own page's: it
      // happened, so say nothing. Any other gesture did not.
      if (!VIEWER_OWN.has(node.type)) toast("You can view this page, not act on it.");
      else playEffects(h.effects, true, chained);
      return;
    }
    if (Array.isArray(h.effects) && h.effects.length) {
      if (snapshotMode) skipped.add(node.id); else playEffects(h.effects, true, chained);
    }
    const sentRev = rev;
    // A prepared reaction is the next screen already: no waiting line.
    const ahead = Array.isArray(h.then) && react(h.then);
    // A parked surface has no agent to wait for: its event is kept.
    if (h.wake && !ahead && !away) setWaiting(true);
    // seen_rev is the revision this page drew (RFC IH §6.7): the runtime
    // holds an exclusive gesture to it.
    const body = { node: node.id, name: h.event, seen_rev: sentRev };
    if (value !== null && value !== undefined) body.value = value;
    if (tz) body.tz = tz;
    // Back to the runtime's tree when it did not apply the reaction and has
    // sent nothing newer. Its cues change back, which plays nothing.
    const back = () => { if (ahead && rev === sentRev && stored) { cues.clear(); show(stored); } };
    let res;
    try {
      res = await post("./_fluid/event", body);
    } catch (_) {
      back();
      setWaiting(false);
      toast("The agent could not be reached. Try again.");
      return;
    }
    if (ahead) {
      let answer = null;
      try { answer = await res.clone().json(); } catch (_) { /* not JSON: not applied */ }
      if (!answer || answer.reaction !== "applied") {
        back();
        // The event still woke the agent: show that it is working.
        if (h.wake && res.status === 202 && rev === sentRev && !away) setWaiting(true);
      }
    }
    if (away && res.status === 202) {
      // A parked surface whose owner chose on_event start says whether
      // the event started the agent (RFC IH P4b); the action is kept either way.
      let start = "";
      try { start = (await res.clone().json()).start || ""; } catch (_) { /* not JSON */ }
      if (start === "unavailable") toast("The agent is unavailable now. Your action is kept for it.");
      else if (start === "started" || start === "starting") toast("The agent is starting. Your action is kept for it.");
    }
    if (res.status === 429) {
      setWaiting(false);
      let full = false;
      try { full = (await res.clone().json()).error === "queue_full"; } catch (_) { /* not JSON */ }
      toast(full ? "The agent is away and its queue of your actions is full." : "The agent is busy. Try again in a moment.");
    } else if (res.status === 409) {
      // The page is behind the runtime: the stream brings the tree it
      // holds. A node already claimed (by anyone, the person included: a
      // second tap of their own is refused too), or an exclusive gesture on
      // a node that changed, is said (RFC IH §6.7); a plain stale one stays
      // quiet, as before.
      setWaiting(false);
      let error = "";
      try { error = (await res.clone().json()).error || ""; } catch (_) { /* not JSON */ }
      if (error === "claimed") toast("This has already been taken.");
      else if (h.exclusive) toast("This changed while you were looking. Look again.");
    } else if (res.status >= 400) {
      setWaiting(false);
      toast("That did not reach the agent.");
    }
  }

  function post(url, body) {
    return fetch(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), credentials: "same-origin" });
  }

  // A waking event: show the tree's thinking nodes, or the shell's own,
  // until the agent's next revision arrives.
  function setWaiting(on) {
    document.body.classList.toggle("fl-waiting", on);
    const own = on && !(tree && hasType(tree, "thinking"));
    overlay.hidden = !own;
  }

  function hasType(n, type) {
    if (n.type === type) return true;
    return (n.children || []).some((c) => hasType(c, type));
  }

  let toastTimer = null;
  function toast(text) {
    toastEl.textContent = text;
    toastEl.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { toastEl.hidden = true; }, 3500);
  }

  // --- pictures -----------------------------------------------------------

  const SVG_NS = "http://www.w3.org/2000/svg";
  const SVG_TAGS = new Set(["svg", "g", "path", "circle", "ellipse", "rect", "line", "polyline", "polygon", "text", "tspan",
    "defs", "linearGradient", "radialGradient", "stop", "title", "desc", "clipPath", "mask", "pattern", "use", "symbol",
    "animate", "set", "animateTransform", "animateMotion", "mpath"]);
  const SVG_ATTRS = new Set(["viewBox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
    "d", "points", "fill", "fill-opacity", "fill-rule", "stroke", "stroke-width", "stroke-opacity", "stroke-linecap",
    "stroke-linejoin", "stroke-dasharray", "opacity", "transform", "id", "class", "offset", "stop-color", "stop-opacity",
    "gradientUnits", "gradientTransform", "font-size", "font-family", "font-weight", "text-anchor", "dominant-baseline",
    "clip-path", "mask", "preserveAspectRatio", "href", "xlink:href", "xmlns", "xmlns:xlink", "role", "aria-label", "patternUnits",
    "stroke-dashoffset", "attributeName", "begin", "end", "dur", "from", "to", "by", "values", "type", "path", "repeatCount", "repeatDur",
    "calcMode", "keyTimes", "keySplines", "keyPoints", "rotate", "additive", "accumulate", "restart"]);

  // The attributes an animation may change, and when one begins or ends.
  const SVG_ANIMATED = new Set(["x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry", "width", "height", "viewBox", "d", "points",
    "fill", "fill-opacity", "stroke", "stroke-width", "stroke-opacity", "stroke-dasharray", "stroke-dashoffset", "opacity",
    "transform", "gradientTransform", "offset", "stop-color", "stop-opacity", "font-size"]);
  const SVG_CLOCK = String.raw`(?:(?:\d+:)?\d\d:\d\d(?:\.\d+)?|(?:\d+(?:\.\d*)?|\.\d+)(?:h|min|s|ms)?)`;
  const SVG_SPACE = String.raw`[ \t\r\n]*`;
  const SVG_MOMENT_ITEM = String.raw`(?:indefinite|(?:[+-]${SVG_SPACE})?${SVG_CLOCK}|[A-Za-z0-9_]+\.(?:begin|end|click)(?:${SVG_SPACE}[+-]${SVG_SPACE}${SVG_CLOCK})?)`;
  const SVG_MOMENT = new RegExp(`^${SVG_SPACE}${SVG_MOMENT_ITEM}(?:${SVG_SPACE};${SVG_SPACE}${SVG_MOMENT_ITEM})*${SVG_SPACE}(?:;${SVG_SPACE})?$`);

  // imageLayout sets an image's layout choices (RFC IR §4.3), each picked
  // from the lists the core checks them against; a value off the list (a
  // tree stored before the rules) draws as if absent.
  const IMAGE_FITS = ["contain", "cover"];
  const IMAGE_ASPECTS = ["1:1", "4:3", "3:2", "16:9", "21:9", "3:4", "9:16"];
  const IMAGE_WIDTHS = ["xs", "sm", "md", "lg", "xl", "full"];
  const IMAGE_SHAPES = ["rounded", "circle"];
  function imageLayout(el, node) {
    const pick = (v, list) => (list.includes(v) ? v : null);
    const attr = (name, v) => { if (v) el.setAttribute(name, v); else el.removeAttribute(name); };
    attr("data-fit", pick(node.fit, IMAGE_FITS));
    attr("data-width", pick(node.width, IMAGE_WIDTHS));
    attr("data-shape", pick(node.shape, IMAGE_SHAPES));
    const aspect = pick(node.aspect, IMAGE_ASPECTS);
    attr("data-aspect", aspect);
    // The box is reserved before the picture arrives, so the layout does
    // not jump (§4.3).
    if (aspect) el.style.setProperty("--fl-aspect", aspect.replace(":", " / ")); else el.style.removeProperty("--fl-aspect");
  }

  // sourceURL is where the page loads a source from: a pinned one from the
  // media route by its hash, a live workspace file from the file route. A
  // store source the runtime did not pin (no hash) has none, and draws
  // missing.
  const MEDIA_SHA = /^[0-9a-f]{64}$/;
  function sourceURL(src) {
    if (!src || typeof src !== "object") return "";
    if (typeof src.media === "string" && MEDIA_SHA.test(src.media)) return "./_fluid/media/" + src.media;
    if (typeof src.file === "string") return fileURL(src.file);
    return "";
  }

  // fileURL is a workspace file's address under the file route, or "" for a
  // path the core would refuse (fluid.PicturePath): the browser resolves a
  // ".." segment before it asks, so a stored tree's "../../x" would leave the
  // route for another path of the origin. Checked again here because a tree
  // stored before the write-path rules is drawn as it is.
  function fileURL(path) {
    const segs = path.split("/");
    if (!path || path.includes("\\") || segs.some((p) => !p || p.startsWith("."))) return "";
    return "./_fluid/files/" + segs.map(encodeURIComponent).join("/");
  }

  // sourcePicture draws an image's src (RFC IR §4.3): loaded lazily, with
  // its poster behind it until it arrives, and the poster alone under
  // reduced motion (§4.4: a poster stands in for an animated picture; read
  // when the picture is drawn, so a later change of the person's setting
  // shows at its next update). One
  // that cannot load stays an empty img, which the snapshot check reports
  // image_failed, inside a box the stylesheet marks missing.
  function sourcePicture(node) {
    const img = document.createElement("img");
    img.alt = str(node.alt);
    // A snapshot waits for every picture, and a lazy one below the fold
    // would never start: there it loads at once.
    img.loading = snapshotMode ? "eager" : "lazy";
    img.decoding = "async";
    const url = sourceURL(node.src), poster = sourceURL(node.poster);
    const missing = () => { img.dataset.missing = ""; img.style.removeProperty("background-image"); };
    if (poster && reducedMotion()) { img.src = poster; img.addEventListener("error", missing); return img; }
    if (!url) { missing(); return img; }
    if (poster) {
      img.style.backgroundImage = `url("${poster}")`;
      img.addEventListener("load", () => img.style.removeProperty("background-image"));
    }
    img.addEventListener("error", missing);
    img.src = url;
    return img;
  }

  function picture(node) {
    if (node.src && typeof node.src === "object") return sourcePicture(node);
    if (node.svg) {
      const svg = cleanSVG(str(node.svg));
      if (svg) { if (node.alt) svg.setAttribute("aria-label", str(node.alt)); svg.setAttribute("role", "img"); return svg; }
    }
    if (node.file) return sourcePicture(Object.assign({}, node, { src: { file: str(node.file) } }));
    const span = document.createElement("span");
    span.className = "fl-emoji";
    span.textContent = str(node.emoji);
    if (node.alt) span.setAttribute("aria-label", str(node.alt));
    return span;
  }

  // --- gallery (RFC IR §4.3) ----------------------------------------------
  // Tiles of one shape, each an image node's own element in a wrapper the
  // gallery owns, over a button that enlarges it. The enlarged picture is
  // drawn over the page as a dialog is, and is the page's own: it sends no
  // event, and stays open across redraws while its image is there.
  function createGallery() {
    const el = document.createElement("div"); el.className = "fl-gallery";
    const tiles = document.createElement("div"); tiles.className = "fl-gallery-tiles"; tiles.setAttribute("role", "list");
    const viewer = buildDialog(); viewer.classList.add("fl-gallery-viewer");
    const stage = types.image.create(); stage.classList.add("fl-gallery-stage");
    const nav = document.createElement("div"); nav.className = "fl-gallery-nav";
    const step = (key, mark) => {
      const b = document.createElement("button"); b.type = "button"; b.className = "fl-gallery-step";
      const m = document.createElement("span"); m.setAttribute("aria-hidden", "true"); m.textContent = mark;
      b.appendChild(m);
      sayShell(b, "aria", key);
      return b;
    };
    const at = document.createElement("span"); at.className = "fl-gallery-at"; at.setAttribute("aria-live", "polite"); at.setAttribute("aria-atomic", "true");
    // Its place for all, and its name for a screen reader.
    const name = document.createElement("span"); name.className = "fl-gallery-name";
    at.append(document.createElement("span"), name);
    nav.append(step("previous", "\u2039"), at, step("next", "\u203A"));
    viewer.querySelector(".fl-dialog-body").append(stage, nav);
    el.append(tiles, viewer);
    return el;
  }

  function drawGallery(el, node, keep) {
    const st = drawn(el);
    const [tiles, viewer] = el.children;
    if (!st.tiles) { st.tiles = new Map(); st.at = null; }
    st.kids = (Array.isArray(node.children) ? node.children : []).filter((c) => c && c.type === "image").map(withHost);
    el.dataset.layout = node.layout === "row" ? "row" : "grid";
    el.style.setProperty("--fl-cols", String(Number.isInteger(node.columns) ? Math.min(Math.max(node.columns, 1), 6) : 3));
    const label = str(node.label);
    if (label) tiles.setAttribute("aria-label", label); else tiles.removeAttribute("aria-label");
    const aspect = IMAGE_ASPECTS.includes(node.aspect) ? node.aspect : "1:1";
    setChildren(tiles, st.kids.map((c, i) => {
      let t = st.tiles.get(c.id);
      if (!t) {
        t = document.createElement("div"); t.className = "fl-gallery-tile"; t.setAttribute("role", "listitem");
        const b = document.createElement("button"); b.type = "button"; b.className = "fl-gallery-open"; b.dataset.flPart = "tile";
        t.appendChild(b);
        st.tiles.set(c.id, t);
      }
      const b = t.firstChild, name = str(c.alt) || str(c.caption);
      sayShell(b, "aria", name ? "enlarge" : "enlarge_nth", [name || i + 1]);
      b.onclick = (e) => { if (e.isTrusted) enlarge(el, c.id); };
      // The tile's shape is the gallery's to set.
      setChildren(t, [b, build(Object.assign({}, c, { width: "full", shape: null, aspect, fit: IMAGE_FITS.includes(c.fit) ? c.fit : "cover" }), keep)]);
      return t;
    }));
    for (const id of [...st.tiles.keys()]) if (!st.kids.some((c) => c.id === id)) st.tiles.delete(id);

    const vs = drawn(viewer);
    vs.close = () => enlarge(el, null);
    const panel = viewer.firstChild, close = panel.querySelector(".fl-dialog-close");
    const [prev, , next] = panel.querySelector(".fl-gallery-nav").children;
    if (label) panel.setAttribute("aria-label", label); else panel.removeAttribute("aria-label");
    close.setAttribute("aria-label", shellText("close"));
    close.onclick = (e) => { if (e.isTrusted) enlarge(el, null); };
    prev.onclick = (e) => { if (e.isTrusted) stepGallery(el, -1); };
    next.onclick = (e) => { if (e.isTrusted) stepGallery(el, 1); };
    vs.step = (by) => stepGallery(el, by);
    if (st.at !== null) enlarge(el, st.tiles.has(st.at) ? st.at : null);
  }

  // stepGallery enlarges the next picture, the first after the last.
  function stepGallery(el, by) {
    const { kids, at } = drawn(el);
    const i = kids.findIndex((c) => c.id === at);
    if (i >= 0 && kids.length > 1) enlarge(el, kids[(i + by + kids.length) % kids.length].id);
  }

  // enlarge shows the picture of image id over the page, or closes it (null).
  function enlarge(el, id) {
    const st = drawn(el), viewer = el.lastChild;
    const stage = viewer.querySelector(".fl-gallery-stage"), nav = viewer.querySelector(".fl-gallery-nav");
    const i = st.kids.findIndex((c) => c.id === id);
    if (i < 0) {
      // The focus goes to the picture the person stopped at, else back to
      // where it was.
      const tile = st.tiles.get(st.at);
      if (tile) drawn(viewer).returnTo = tile.firstChild;
      st.at = null;
      setDialogOpen(viewer, false);
      if (tile && document.activeElement === document.body) tile.firstChild.focus({ preventScroll: true });
      releaseMoving(stage);
      stage.replaceChildren();
      delete stage.dataset.flPicture;
      return;
    }
    st.at = id;
    const was = !viewer.hidden;
    types.image.update(stage, Object.assign({}, st.kids[i], { width: null, shape: null, aspect: null, fit: null }));
    nav.hidden = st.kids.length < 2;
    const said = nav.children[1], [place, name] = said.children;
    sayShell(place, "text", "rating_of", [i + 1, st.kids.length]);
    const alt = str(st.kids[i].alt);
    if (name.textContent !== alt) name.textContent = alt;
    setDialogOpen(viewer, true);
    // The control in use may have gone with the last picture.
    const a = document.activeElement;
    if (was && (!viewer.contains(a) || (nav.hidden && nav.contains(a))) && topDialog() === viewer) viewer.firstChild.focus({ preventScroll: true });
  }

  // --- moving pictures ----------------------------------------------------
  //
  // A GIF, APNG, WebP or AVIF that moves gets a button that pauses it, and
  // under reduced motion waits for the person (RFC IR §4.4). An <img> can do
  // neither, so once the first bytes say that a picture moves, the page
  // decodes its frames into a canvas. Where the browser has no ImageDecoder
  // (a page not served over https has none), or cannot decode the file, the
  // <img> plays and a canvas holding its first frame, which is all a canvas
  // is ever given of an <img>, stands in while it is paused. A drawing file
  // that moves is always shown that way. One written in the tree is in the
  // page, and is paused as it stands (watchDrawing).
  const moving = new Map(); // an image's figure -> its state
  const MOVING_FILE = /\.(gif|png|webp|avif|svg)$/i;
  const MAX_CANVAS = 4096; // Safari draws nothing in a larger one
  const MAX_HEAD = 1 << 20; // as far as a file is read to see if it moves
  // How long the page waits for a file that sends nothing, and for one look
  // in all: the next picture's look waits for it.
  const LOOK_IDLE_MS = 8000, LOOK_MS = 60000;
  let looking = Promise.resolve(), movingSight = null;

  // watchPicture looks whether el's picture moves, once it has loaded.
  function watchPicture(el, node) {
    const src = node.src && typeof node.src === "object" ? node.src : !node.svg && node.file ? { file: str(node.file) } : null;
    const img = el.firstElementChild, url = sourceURL(src);
    if (!snapshotMode && img instanceof SVGSVGElement) { watchDrawing(el, img); return; }
    if (snapshotMode || !url || img.tagName !== "IMG" || (!src.media && !MOVING_FILE.test(src.file))) return;
    const still = reducedMotion(), poster = still && !!sourceURL(node.poster);
    const st = { el, img, url, alt: str(node.alt), poster, wrap: null, button: null, canvas: null, pic: poster ? null : img,
      dec: null, count: 0, repeats: Infinity, on: !still, asked: false, seen: true, at: 0, loops: 0, turn: 0, running: false, look: new AbortController() };
    moving.set(el, st);
    // It must not move before the page knows: it is drawn, still, as soon
    // as it has loaded.
    const loaded = () => {
      if (moving.get(el) !== st) return;
      if (still && !st.poster) holdMoving(st);
      // One at a time: a member of a shared surface has few connections.
      looking = looking.then(() => lookAt(st)).catch(() => stays(st));
    };
    const watch = () => {
      if (still && !st.poster) st.img.style.visibility = "hidden";
      if (st.img.complete && st.img.naturalWidth) loaded(); else st.img.addEventListener("load", loaded, { once: true });
      st.img.addEventListener("error", () => {
        if (moving.get(el) !== st || st.wrap) return;
        if (!st.poster) { stays(st); return; }
        // Without its poster it is its own first frame.
        const own = new Image();
        own.alt = st.alt;
        own.src = url;
        st.img.replaceWith(own);
        st.img = st.pic = own;
        st.poster = false;
        watch();
      }, { once: true });
    };
    watch();
  }

  // watchDrawing gives the drawing of el its button when it holds an
  // animation. Under reduced motion it stands at its first moment.
  function watchDrawing(el, drawing) {
    if (!drawing.querySelector("animate, set, animateTransform, animateMotion")) return;
    const st = { el, drawing, wrap: null, button: null, on: !reducedMotion(), asked: false, seen: true, turn: 0, look: new AbortController(), stood: null };
    moving.set(el, st);
    wrapMoving(st, drawing);
    st.wrap.className = "fl-drawing";
    st.wrap.prepend(drawing);
    st.button.hidden = false;
  }

  // settleDrawing runs or stops st's drawing, afresh each time: Chrome does
  // not start one put in during a view transition, and one the page moves
  // plays on or goes back to its beginning, whatever it says of itself.
  function settleDrawing(st, run) {
    const d = st.drawing;
    if (!d.isConnected) return;
    if (run) {
      d.pauseAnimations();
      if (st.stood !== null) d.setCurrentTime(st.stood);
      st.stood = null;
      d.unpauseAnimations();
      return;
    }
    if (st.stood === null) st.stood = !st.asked && reducedMotion() ? 0 : d.getCurrentTime();
    d.unpauseAnimations();
    d.pauseAnimations();
    d.setCurrentTime(st.stood);
  }

  // settleDrawings does so once the page has drawn a tree.
  function settleDrawings() {
    for (const st of moving.values()) if (st.drawing) settleDrawing(st, mayMove(st));
  }

  // stays: the picture is drawn as it is.
  function stays(st) {
    if (moving.get(st.el) !== st) return;
    st.img.style.visibility = "";
    if (st.wrap) st.wrap.replaceWith(st.img);
    releaseMoving(st.el);
  }

  function releaseMoving(el) {
    const st = moving.get(el);
    if (!st) return;
    moving.delete(el);
    st.turn++;
    st.look.abort(); // closes its decoder too
    if (st.wrap && movingSight) movingSight.unobserve(st.wrap);
  }

  async function lookAt(st) {
    if (moving.get(st.el) !== st) return;
    const { signal } = st.look;
    const end = setTimeout(() => st.look.abort(), LOOK_MS);
    let moves = null; // null: not known
    try {
      moves = await Promise.race([inspect(st, signal), new Promise((_, no) => signal.addEventListener("abort", () => no(signal.reason), { once: true }))]);
    } catch { /* it could not be read */ }
    clearTimeout(end);
    if (moving.get(st.el) !== st) return;
    // One not known is drawn as it is, but for a person who asked for less
    // motion, who gets it still, and a button.
    if (moves === false || (moves === null && !reducedMotion())) { stays(st); return; }
    holdMoving(st);
    st.button.hidden = false;
    settleMoving();
  }

  // inspect is whether st's picture moves, and sets its decoder when the
  // browser can decode it.
  async function inspect(st, signal) {
    const bytes = await movingBytes(st.url, signal);
    if (!bytes) return false;
    const type = pictureType(bytes);
    if (type === "image/gif" && !gifMoves(bytes)) return false;
    if (type === "image/svg+xml") {
      const root = /<svg\b[^>]*/.exec(new TextDecoder().decode(bytes));
      st.vector = root && /\swidth\s*=\s*["']\s*[\d.]+(px)?\s*["']/.test(root[0]) ? "sized" : "fills";
      if (!st.wrap) return true;
      // Drawn anew, now that it is known to be one, from a copy at its first
      // moment.
      const first = new Image();
      first.src = st.url;
      await first.decode();
      if (!st.poster && !st.asked) { st.pic = first; first.alt = st.alt; }
      drawFirst(st);
      return true;
    }
    // A GIF without a loop extension plays once. A value, not a function: that
    // would keep the file in memory as long as the picture stands.
    const loops = type !== "image/gif" || /NETSCAPE2\.0|ANIMEXTS1\.0/.test(new TextDecoder("latin1").decode(bytes));
    if (window.ImageDecoder) {
      let dec = null;
      try {
        dec = new ImageDecoder({ data: bytes, type, preferAnimation: true });
        signal.addEventListener("abort", () => dec.close(), { once: true });
        // Firefox counts one frame until it has gone through the file.
        await Promise.all([dec.tracks.ready, dec.completed]);
        const track = dec.tracks.selectedTrack;
        if (signal.aborted) return null;
        // A damaged file may count as one frame here and yet move in an
        // <img>.
        if (!track.animated || track.frameCount < 2) { dec.close(); return reducedMotion(); }
        st.dec = dec;
        st.count = track.frameCount;
        // Safari 27 says -1 for ever, and counts the plays, not the repeats:
        // one named in the file is played once more there.
        st.repeats = !loops ? 0 : track.repetitionCount < 0 ? Infinity : track.repetitionCount;
        return true;
      } catch { if (dec) dec.close(); }
    }
    // A GIF that plays once is soon still by itself.
    return reducedMotion() || loops;
  }

  const ascii = (b, from, to) => String.fromCharCode(...b.subarray(from, to));

  function pictureType(b) {
    if (ascii(b, 0, 4) === "GIF8") return "image/gif";
    if (ascii(b, 1, 4) === "PNG") return "image/png";
    if (ascii(b, 8, 12) === "WEBP") return "image/webp";
    if (ascii(b, 4, 8) === "ftyp") return "image/avif";
    return /^(\xEF\xBB\xBF)?\s*</.test(ascii(b, 0, 64)) ? "image/svg+xml" : "";
  }

  // gifMoves is whether a GIF has a second frame.
  function gifMoves(b) {
    const table = (flags) => (flags & 128 ? 3 << ((flags & 7) + 1) : 0);
    let at = 13 + table(b[10]), frames = 0;
    const skip = () => { while (at < b.length && b[at]) at += b[at] + 1; at++; };
    while (at < b.length) {
      if (b[at] === 0x21) at += 2;
      else if (b[at] === 0x2c) { if (++frames > 1) return true; at += 11 + table(b[at + 9]); }
      else break;
      skip();
    }
    return false;
  }

  // canMove is whether a picture beginning with b may move by its headers,
  // or null when more of it is needed to say. walk keeps how far a PNG's
  // chunks were read, for the next call with more of the file.
  function canMove(b, walk) {
    if (b.length < 32) return null;
    const view = new DataView(b.buffer, b.byteOffset, b.length);
    switch (pictureType(b)) {
      case "image/gif":
        return true; // only its frames say
      case "image/svg+xml":
        // A workspace's own file may move by its style sheet too.
        return /<(?:[\w-]+:)?(?:animate|set\b)|@(?:-\w+-)?keyframes/.test(new TextDecoder("latin1").decode(b)) || null;
      case "image/webp":
        return ascii(b, 12, 16) === "VP8X" && (b[20] & 2) !== 0;
      case "image/avif":
        return ascii(b, 8, Math.min(view.getUint32(0), 256)).includes("avis");
      case "image/png":
        for (; walk.at + 8 <= b.length; walk.at += 12 + view.getUint32(walk.at)) {
          const type = view.getUint32(walk.at + 4);
          if (type === 0x6163544c) return true; // acTL
          if (type === 0x49444154) return false; // IDAT
        }
        return null;
    }
    return false;
  }

  // movingBytes is the file at url when it may move, or null, having read
  // no more than it takes to say.
  async function movingBytes(url, signal) {
    let idle = 0, reader = null;
    const stop = new AbortController();
    const end = () => { stop.abort(); if (reader) reader.cancel().catch(() => {}); };
    const wait = () => { clearTimeout(idle); idle = setTimeout(end, LOOK_IDLE_MS); };
    signal.addEventListener("abort", end, { once: true });
    try {
      wait();
      const res = await fetch(url, { credentials: "same-origin", signal: stop.signal });
      if (!res.ok || !res.body) throw new Error("the picture could not be read");
      reader = res.body.getReader();
      const parts = [], walk = { at: 8 };
      let size = 0, moves = null;
      const joined = () => {
        const all = new Uint8Array(size);
        let at = 0;
        for (const p of parts) { all.set(p, at); at += p.length; }
        return all;
      };
      for (;;) {
        wait();
        const { done, value } = await reader.read();
        if (stop.signal.aborted) throw new Error("the picture stopped coming");
        if (done) break;
        parts.push(value);
        size += value.length;
        if (moves !== null) continue;
        moves = canMove(joined().subarray(0, MAX_HEAD), walk);
        if (moves === false) return null;
        if (moves === null && size >= MAX_HEAD) throw new Error("the picture does not say whether it moves");
      }
      return moves ? joined() : null;
    } finally {
      clearTimeout(idle);
      signal.removeEventListener("abort", end);
      end();
    }
  }

  function drawInto(canvas, picture, w, h) {
    const scale = Math.min(1, MAX_CANVAS / Math.max(w, h));
    const cw = Math.max(1, Math.round(w * scale)), ch = Math.max(1, Math.round(h * scale));
    if (canvas.width !== cw || canvas.height !== ch) { canvas.width = cw; canvas.height = ch; }
    const g = canvas.getContext("2d");
    g.clearRect(0, 0, cw, ch);
    g.drawImage(picture, 0, 0, cw, ch);
  }

  // drawFrame draws the frame st stands at and answers how long it shows, in
  // milliseconds, or -1 when turn is over.
  async function drawFrame(st, turn) {
    const { image } = await st.dec.decode({ frameIndex: st.at });
    const ms = (image.duration || 0) / 1000;
    if (st.turn === turn) drawInto(st.canvas, image, image.displayWidth, image.displayHeight);
    image.close();
    if (st.turn !== turn) return -1;
    return ms > 10 ? ms : 100; // as browsers show a frame that names no time
  }

  // holdMoving puts the canvas and the button in the place of st's <img>.
  // The button shows once the picture is known to move.
  function holdMoving(st) {
    if (st.wrap) return;
    st.canvas = document.createElement("canvas");
    if (st.alt) { st.canvas.setAttribute("role", "img"); st.canvas.setAttribute("aria-label", st.alt); }
    st.img.style.visibility = "";
    wrapMoving(st, st.img);
    drawFirst(st);
    st.wrap.prepend(st.poster ? st.img : st.canvas);
    settleMoving();
  }

  // wrapMoving puts a box with the button, hidden, in the place of shown.
  function wrapMoving(st, shown) {
    const wrap = st.wrap = document.createElement("div"), b = st.button = document.createElement("button");
    wrap.className = "fl-moving";
    b.type = "button";
    b.className = "fl-moving-button";
    b.hidden = true;
    b.onclick = (e) => {
      e.stopPropagation();
      st.asked = true;
      st.on = !st.on;
      settleMoving();
    };
    shown.replaceWith(wrap);
    wrap.append(b);
    if (!movingSight && typeof IntersectionObserver === "function") {
      movingSight = new IntersectionObserver((entries) => {
        for (const e of entries) for (const x of moving.values()) if (x.wrap === e.target) x.seen = e.isIntersecting;
        settleMoving();
      });
    }
    if (movingSight) movingSight.observe(wrap);
  }

  // drawFirst draws the first frame from the <img>, which needs no decoder.
  function drawFirst(st) {
    if (!st.pic || !st.pic.naturalWidth) return;
    let w = st.pic.naturalWidth, h = st.pic.naturalHeight;
    if (st.vector) {
      // Its own size says nothing of the size it is shown at.
      if (st.vector === "sized") st.wrap.style.setProperty("--fl-natural", w + "px"); else { st.wrap.dataset.fill = ""; st.wrap.style.setProperty("--fl-ratio", w / h); }
      const k = Math.max(1, 1440 / Math.max(w, h));
      w *= k; h *= k;
    }
    drawInto(st.canvas, st.pic, w, h);
  }

  function mayMove(st) { return st.on && st.seen && host.visible !== false; }

  // settleMoving starts and stops the moving pictures: each moves while the
  // person lets it and can see it.
  function settleMoving() {
    for (const st of moving.values()) {
      if (!st.wrap) continue;
      if (!st.asked && st.on && reducedMotion()) st.on = false;
      const word = st.on ? "pause_picture" : "play_picture";
      if (st.button.dataset.flText !== word) {
        sayShell(st.button, "aria", word);
        st.button.textContent = st.on ? "\u275A\u275A" : "\u25B6\uFE0E";
      }
      if (st.drawing) { settleDrawing(st, mayMove(st)); continue; }
      // Its poster stands for it until the person first plays it.
      if (st.on) st.poster = false;
      if (!st.dec && !st.pic && !st.poster) {
        st.pic = new Image();
        st.pic.alt = st.alt;
        st.pic.src = st.url;
      }
      const show = st.poster ? st.img : st.dec || !st.on ? st.canvas : st.pic;
      if (st.wrap.firstChild !== show) {
        if (!st.dec && show === st.canvas) drawFirst(st);
        // The button stays where it is, and keeps the focus.
        st.wrap.firstChild.replaceWith(show);
      }
      const run = !!st.dec && mayMove(st);
      if (run && !st.running) playMoving(st);
      if (!run && st.running) { st.turn++; st.running = false; }
    }
  }

  async function playMoving(st) {
    const turn = ++st.turn;
    st.running = true;
    for (let due = performance.now(); ;) {
      let ms;
      try {
        ms = await drawFrame(st, turn);
      } catch {
        if (st.turn !== turn) return;
        // The browser's own player takes a file whose first frame does not
        // decode; one that breaks off later ends there.
        if (!st.at) { st.dec.close(); st.dec = null; st.running = false; settleMoving(); return; }
        st.count = st.at;
        ms = 0;
      }
      if (ms < 0) return;
      due = Math.max(due + ms, performance.now());
      await new Promise((r) => setTimeout(r, due - performance.now()));
      if (st.turn !== turn) return;
      if (st.at + 1 < st.count) { st.at++; continue; }
      st.at = 0;
      // The last frame stays when it has repeated as often as it says.
      if (++st.loops > st.repeats) { st.loops = 0; st.running = st.on = false; settleMoving(); return; }
    }
  }

  // --- Lottie animations --------------------------------------------------
  //
  // A lottie node (RFC IR §4.9) is drawn as SVG by lottie-web's light build,
  // which the page loads only once a tree has one. The library draws the
  // frame it is told; the page keeps the time, so an animation plays only
  // while the person can see it and lets it, and a part of it can be played
  // as an effect. Under reduced motion it stands still until the person
  // plays it (lottieRest).
  const LOTTIE_PLAYER = "lottie_light-5.13.0.9588432bec30.js";
  const LOTTIE_WAIT_MS = 20000, LOTTIE_RETRY_MS = 5000;
  const lotties = new Map(); // node id -> its state
  let lottiePlayer = null, lottieSight = null, lottieFrame = 0;

  function createLottie() {
    const el = document.createElement("figure"), box = document.createElement("div"), b = document.createElement("button");
    el.className = "fl-lottie";
    box.className = "fl-lottie-box";
    b.type = "button";
    b.className = "fl-moving-button";
    b.hidden = true;
    el.append(box, b);
    return el;
  }

  function updateLottie(el, node) {
    imageLayout(el, node);
    const box = el.firstElementChild, url = sourceURL(node.src);
    if (node.label) { box.setAttribute("role", "img"); box.setAttribute("aria-label", str(node.label)); box.removeAttribute("aria-hidden"); }
    else { box.removeAttribute("role"); box.removeAttribute("aria-label"); box.setAttribute("aria-hidden", "true"); }
    const way = JSON.stringify([node.autoplay !== false, node.loop !== false]);
    let st = lotties.get(node.id);
    if (st && st.el === el && st.url === url) {
      st.node = node;
      if (st.way !== way && st.anim) { st.play = null; startLottie(st); drawLottie(st); }
      st.way = way;
      fitLottie(st);
      askLottie(st);
      settleLotties();
      return;
    }
    if (st) dropLottie(st);
    st = { el, box, button: el.lastElementChild, node, url, way, anim: null, ip: 0, op: 0, fr: 0, marks: [],
      svg: null, play: null, at: 0, last: 0, paused: false, asked: false, seen: true, tries: 0, next: 0, loading: null };
    lotties.set(node.id, st);
    delete el.dataset.missing;
    st.button.onclick = (e) => {
      e.stopPropagation();
      const playing = lottieOn(st) && !!st.play;
      st.asked = true;
      st.paused = playing;
      if (!playing && !st.play) playOwn(st);
      settleLotties();
    };
    st.button.onblur = () => settleLotties();
    if (!snapshotMode && typeof IntersectionObserver === "function") {
      lottieSight = lottieSight || new IntersectionObserver((entries) => {
        for (const e of entries) for (const x of lotties.values()) if (x.box === e.target) x.seen = e.isIntersecting;
        settleLotties();
      });
      lottieSight.observe(box);
    }
    askLottie(st);
  }

  function dropLottie(st) {
    if (lotties.get(st.node.id) === st) lotties.delete(st.node.id);
    if (lottieSight) lottieSight.unobserve(st.box);
    if (st.anim) st.anim.destroy();
    st.anim = st.svg = st.play = null;
    st.box.replaceChildren();
  }

  function loadPlayer() {
    return lottiePlayer = lottiePlayer || new Promise((yes, no) => {
      const s = document.createElement("script");
      s.src = "./_fluid/lottie/" + LOTTIE_PLAYER;
      s.onload = () => (window.lottie ? yes(window.lottie) : s.onerror());
      s.onerror = () => { lottiePlayer = null; s.remove(); no(new Error("the Lottie player did not load")); };
      document.head.append(s);
    });
  }

  // askLottie loads an animation the page does not hold; one that could not
  // be loaded, once more by itself and then as the page redraws, less often
  // each time.
  function askLottie(st) {
    if (!st.url) { st.el.dataset.missing = ""; return; }
    if (st.anim || st.loading || performance.now() < st.next) return;
    st.loading = loadLottie(st).catch(() => {
      if (lotties.get(st.node.id) !== st) return;
      st.el.dataset.missing = "";
      st.box.replaceChildren();
      const wait = Math.min(LOTTIE_RETRY_MS * 2 ** st.tries, 60000);
      st.next = performance.now() + wait;
      if (!st.tries++) setTimeout(() => { if (lotties.get(st.node.id) === st) askLottie(st); }, wait + 50);
    }).then(() => { st.loading = null; });
  }

  async function loadLottie(st) {
    const res = await fetch(st.url, { credentials: "same-origin", signal: AbortSignal.timeout(LOTTIE_WAIT_MS) });
    if (!res.ok) throw new Error("animation " + res.status);
    const data = await res.json(), player = await loadPlayer();
    if (lotties.get(st.node.id) !== st) return;
    Object.assign(st, { ip: data.ip, op: data.op, fr: data.fr, marks: data.markers || [] });
    // A place of its own: destroying it empties that, and by then another
    // file may be drawn beside it.
    const place = document.createElement("div");
    st.box.append(place);
    const anim = player.loadAnimation({ container: place, renderer: "svg", loop: false, autoplay: false, animationData: data,
      rendererSettings: { focusable: false } });
    // It reports a file it cannot draw before anyone can listen: then this
    // event, which waits for the script to end, never comes.
    try {
      await new Promise((yes, no) => { anim.addEventListener("DOMLoaded", yes); setTimeout(() => no(new Error("the animation cannot be drawn")), 1000); });
    } catch (err) { anim.destroy(); place.remove(); throw err; }
    if (lotties.get(st.node.id) !== st) { anim.destroy(); place.remove(); return; }
    st.anim = anim;
    st.svg = place.firstElementChild;
    delete st.el.dataset.missing;
    st.el.style.setProperty("--fl-lottie", data.w + " / " + data.h);
    fitLottie(st);
    st.at = st.ip;
    startLottie(st);
    drawLottie(st);
    settleLotties();
  }

  function fitLottie(st) {
    if (st.svg) st.svg.setAttribute("preserveAspectRatio", st.node.fit === "cover" ? "xMidYMid slice" : "xMidYMid meet");
  }

  function drawLottie(st) {
    if (st.anim) st.anim.goToAndStop(st.at - st.ip, true);
  }

  function speedOf(v, or) { return typeof v === "number" && v >= .1 && v <= 10 ? v : or; }

  // playOwn plays the whole file as its node says; startLottie does when the
  // node plays by itself.
  function playOwn(st) {
    st.play = { from: st.ip, to: st.op, loop: st.node.loop !== false, own: true };
    st.at = st.ip;
  }
  function startLottie(st) { if (st.node.autoplay !== false) playOwn(st); }

  // lottiePart is the frames an effect's segment names: the whole file, a
  // range of it, or a marker's part, which without a length of its own ends
  // where the next begins. Null for a marker the file does not have.
  function lottiePart(st, segment) {
    const within = (f) => Math.min(Math.max(Number(f) || 0, st.ip), st.op);
    if (segment === undefined || segment === null) return [st.ip, st.op];
    if (Array.isArray(segment)) return [within(segment[0]), within(segment[1])];
    const mark = st.marks.find((m) => m.cm === segment);
    if (!mark) return null;
    const next = Math.min(st.op, ...st.marks.map((m) => m.tm).filter((t) => t > mark.tm));
    return [within(mark.tm), within(mark.dr > 0 ? mark.tm + mark.dr : next)];
  }

  // lottieOn is whether the person lets it move.
  function lottieOn(st) { return !st.paused && (st.asked || !reducedMotion()); }

  // lottieRest is the frame it stands at under reduced motion: what plays
  // once by itself, at its last, the picture it leaves; the rest at the first.
  function lottieRest(st) {
    const once = st.node.autoplay !== false && st.node.loop === false;
    return once ? Math.max(st.op - 1, st.ip) : st.ip;
  }

  // playLottie says whether the effect did something. A node the person
  // paused, or one still for reduced motion, plays none.
  function playLottie(e, chained) {
    const st = lotties.get(e.lottie);
    if (!st.anim) { askLottie(st); return false; }
    if (e.stop === true) { const was = !!st.play; st.play = null; settleLotties(); return was; }
    if (!lottieOn(st) || !st.seen || !st.box.getClientRects().length) return false;
    const part = lottiePart(st, e.segment);
    if (!part || part[0] === part[1]) return false;
    // Its own loop goes on afterwards, when it was running.
    const resume = !!st.play && (st.play.resume || (st.play.own && st.play.loop));
    st.play = { from: part[0], to: part[1], resume, loop: e.loop === true, speed: speedOf(e.speed, 0), chained: !!chained };
    st.at = part[0];
    drawLottie(st);
    settleLotties();
    return true;
  }

  function lottieRuns(st) { return !!st.anim && !!st.play && lottieOn(st) && st.seen && host.visible !== false && !snapshotMode; }

  function settleLotties() {
    let some = false;
    for (const st of lotties.values()) {
      // What only plays as a short effect needs no button, so a pause ends
      // with what was paused.
      const wants = st.node.autoplay !== false || (!!st.play && st.play.loop);
      if (!wants) st.paused = false;
      // Less motion was asked for: an effect ends, a loop waits to play by
      // itself, and what plays once is as if it had.
      const rest = lottieRest(st);
      if (st.anim && !st.paused && !lottieOn(st) && (st.at !== rest || (st.play && !st.play.own))) {
        st.play = null;
        if (rest === st.ip) startLottie(st);
        st.at = rest;
        drawLottie(st);
      }
      const runs = lottieRuns(st), playing = lottieOn(st) && !!st.play, word = playing ? "pause_picture" : "play_picture";
      some = some || runs;
      if (!runs) st.last = 0;
      if (st.button.dataset.flText !== word) {
        sayShell(st.button, "aria", word);
        st.button.textContent = playing ? "\u275A\u275A" : "\u25B6\uFE0E";
      }
      st.button.hidden = snapshotMode || !st.anim || (!wants && document.activeElement !== st.button);
    }
    if (some && !lottieFrame) lottieFrame = requestAnimationFrame(tickLotties);
  }

  function tickLotties(now) {
    lottieFrame = 0;
    for (const st of [...lotties.values()]) if (lottieRuns(st)) stepLottie(st, now);
    settleLotties();
  }

  function stepLottie(st, now) {
    // A page that was held up goes on from where it was.
    const p = st.play, ms = st.last ? Math.min(Math.max(now - st.last, 0), 250) : 0;
    st.last = now;
    const back = p.to < p.from, span = Math.abs(p.to - p.from);
    let gone = Math.abs(st.at - p.from) + ms / 1000 * st.fr * (p.speed || speedOf(st.node.speed, 1));
    // The frame a part ends at is the next one's first.
    const last = back ? span : Math.max(span - 1, 0), over = gone >= (p.loop ? span : last);
    if (over) gone = p.loop ? gone % span : last;
    st.at = p.from + (back ? -gone : gone);
    if (st.at >= st.op) st.at = Math.max(st.op - 1, st.ip);
    drawLottie(st);
    if (!over || p.loop) return;
    st.play = null;
    // What an effect played over goes on, when it is one that never ends.
    if (p.resume) startLottie(st);
    const h = (st.node.on || {}).complete;
    if (h && !p.chained) send(st.node, h, null, undefined, true);
  }

  // --- video and audio ----------------------------------------------------
  //
  // A clip (RFC IR §4.5) is drawn as the browser's own player. What the page
  // adds:
  //   loading   nothing is asked for before the clip is near the screen or
  //             the person plays it, and at most CLIP_SLOTS clips hold a
  //             connection (settleClips), but for those the person plays: a
  //             member of a shared surface has few, and the stream and the
  //             person's next action need theirs.
  //   autoplay  a video, muted and on screen; a sound only once the person
  //             has acted on the page; neither under reduced motion. What the
  //             page started it also pauses, off screen or in a hidden
  //             client, until the person takes the player over.
  //   events    what the person did (play, pause, seek), with the position,
  //             and that the clip ended. What the page did by itself is not
  //             the person's, and is not sent.
  const CLIP_SLOTS = 2;
  const CLIP_SETTLE_MS = 300; // a drag along the bar pauses, seeks and plays again
  const CLIP_RESTART_S = 0.3; // how far a clip played again still counts as starting
  const clips = new Set(); // the state of every clip drawn
  let acted = false; // the person has acted on the page
  let plays = 0; // counts plays, so the last clip played is known
  let clipSight = null, clipNear = null;

  const clipOf = new WeakMap(); // a clip's figure -> its state

  function createClip(node) {
    const el = document.createElement("figure");
    el.className = "fl-clip";
    el.dataset.kind = node.type;
    const st = { el, node, media: null, key: "", near: false, seen: false, primed: false, slot: false, ours: false,
      auto: false, taken: false, shown: false, again: false, told: "pause", ended: false, atEnd: false, last: 0, from: 0, at: 0, played: 0,
      starts: 0, ownSeek: false, restart: false, ownVolume: false, timer: null, seekTimer: null, retry: null };
    clipOf.set(el, st);
    clips.add(st);
    if (!snapshotMode) {
      watchClips();
      if (clipSight) { clipSight.observe(el); clipNear.observe(el); } else { st.near = st.seen = true; }
    }
    return el;
  }

  function updateClip(el, node) {
    const st = clipOf.get(el);
    const was = st.node;
    st.node = node;
    imageLayout(el, node);
    // The same sources keep the player, so a patch to anything else neither
    // stops the clip nor asks for it again.
    const key = JSON.stringify([node.src, node.sources, node.captions]);
    if (st.key !== key) {
      st.key = key;
      st.again = false;
      loadClip(st);
      return;
    }
    if (!st.media) { if (snapshotMode) loadClip(st); return; }
    // The sound is the person's once they took the player over, and off in a
    // video the page plays.
    if (!!was.muted !== !!node.muted && !st.taken && !(st.ours && node.type === "video") && st.media.muted !== !!node.muted) {
      st.ownVolume = true;
      st.media.muted = !!node.muted;
    }
    if (!was.autoplay && node.autoplay) st.auto = true;
    if (!node.autoplay) st.auto = false;
    clipProps(st);
    settleClips();
  }

  // loadClip draws st's player anew, or what stands for one.
  function loadClip(st) {
    const { el, node } = st;
    releaseClip(st);
    delete el.dataset.missing;
    const label = str(node.label);
    if (snapshotMode) {
      // A snapshot holds no clip: its poster, or a frame with its label.
      const poster = node.type === "video" ? sourceURL(node.poster) : "";
      if (poster) { el.replaceChildren(sourcePicture({ src: node.poster, alt: label })); return; }
      const still = document.createElement("div");
      still.className = "fl-clip-still";
      still.textContent = "▶ " + (label || (node.type === "video" ? "Video" : "Audio"));
      el.replaceChildren(still);
      return;
    }
    const list = node.src ? [{ src: node.src }] : Array.isArray(node.sources) ? node.sources : [];
    const sources = list.map((s) => ({ url: sourceURL(s && s.src), type: str(s && s.type) })).filter((s) => s.url);
    if (!sources.length) { clipMissing(st, false); return; }
    const media = document.createElement(node.type === "video" ? "video" : "audio");
    st.media = media;
    // A track is fetched in the player's own mode, and the page's origin is
    // opaque: without this no caption loads (RFC IR Amendment 1).
    media.crossOrigin = "anonymous";
    media.preload = "none";
    media.playsInline = true;
    media.muted = !!node.muted;
    // Casting would hand the clip's address, which carries the page's
    // capability, to another device; and a sandboxed frame cannot download.
    media.disableRemotePlayback = true;
    media.setAttribute("controlslist", "nodownload noremoteplayback");
    for (const s of sources) {
      const source = document.createElement("source");
      source.src = s.url;
      if (s.type) source.type = s.type;
      media.append(source);
    }
    // The last source's failure is the clip's; a failure after one was
    // picked is the player's own.
    media.lastElementChild.addEventListener("error", () => clipFailed(st, media));
    media.addEventListener("error", () => { if (media.error) clipFailed(st, media); });
    for (const c of node.type === "video" && Array.isArray(node.captions) ? node.captions : []) {
      const url = sourceURL(c && c.src);
      if (!url) continue;
      const track = document.createElement("track");
      track.kind = "captions";
      track.src = url;
      track.srclang = str(c.lang);
      track.label = str(c.label) || str(c.lang);
      track.default = !!c.default;
      media.append(track);
    }
    Object.assign(st, { auto: !!node.autoplay, taken: false, shown: false, told: "pause", ended: false, atEnd: false, last: 0, at: 0, played: 0,
      primed: false, ownSeek: false, restart: false, ownVolume: false });
    listenClip(st, media);
    clipProps(st);
    el.replaceChildren(media);
    settleClips();
  }

  // clipProps sets what may change while the clip plays.
  function clipProps(st) {
    const { media, node } = st;
    const label = str(node.label);
    if (label) media.setAttribute("aria-label", label); else media.removeAttribute("aria-label");
    clipControls(st);
    media.loop = !!node.loop && !clipSpan(st).set;
    clipPoster(st);
  }

  // clipControls: without its own controls a clip that will not start by
  // itself, has ended or is the person's could not be played at all.
  function clipControls(st) {
    st.media.controls = st.node.controls !== false || !st.node.autoplay || st.shown || st.taken || reducedMotion();
  }

  // takeClip: the player is the person's, and the page leaves it alone.
  function takeClip(st) {
    st.ours = false;
    st.taken = true;
    clipControls(st);
  }

  function clipPoster(st) {
    if (st.node.type !== "video" || !st.near) return;
    const poster = sourceURL(st.node.poster);
    if (st.media.getAttribute("poster") === (poster || null)) return;
    if (poster) st.media.poster = poster; else st.media.removeAttribute("poster");
  }

  // clipSpan is the part of the clip that plays, in seconds. A start past
  // the clip's own length is none.
  function clipSpan({ node, media }) {
    let start = typeof node.start === "number" && node.start > 0 ? node.start : 0;
    const end = typeof node.end === "number" && node.end > start ? node.end : Infinity;
    if (media && start >= media.duration) start = 0;
    return { start, end, set: start > 0 || end < Infinity };
  }

  // clipAt is where the clip stands, also while it is let go.
  function clipAt(st) {
    return st.media.readyState > 0 ? st.media.currentTime : st.at || clipSpan(st).start;
  }

  // clipFailed: a clip loaded ahead may have been refused only because the
  // person's other pages hold their connections, so it is asked for once
  // more before it is drawn missing.
  function clipFailed(st, media) {
    if (st.media !== media) return;
    if (!st.slot || st.again) { clipMissing(st, true); return; }
    st.again = true;
    st.slot = false;
    st.retry = setTimeout(() => loadClip(st), 3000);
    settleClips();
  }

  function clipMissing(st, again) {
    const { el, node } = st;
    releaseClip(st);
    el.dataset.missing = "";
    const box = document.createElement("div");
    box.className = "fl-clip-still";
    const p = document.createElement("p");
    p.textContent = (node.label ? str(node.label) + ": " : "") + (node.type === "video" ? "this video" : "this audio") + " could not be loaded.";
    box.append(p);
    if (again) {
      const b = document.createElement("button");
      b.type = "button";
      b.className = "fl-button";
      b.textContent = "Try again";
      b.onclick = () => { st.again = false; loadClip(st); st.near = true; settleClips(); };
      box.append(b);
    }
    el.replaceChildren(box);
    settleClips();
  }

  // releaseClip lets st's player go: one merely dropped would keep loading.
  function releaseClip(st) {
    const media = st.media;
    st.media = null;
    st.slot = st.ours = false;
    clearTimeout(st.timer);
    clearTimeout(st.seekTimer);
    clearTimeout(st.retry);
    if (!media) return;
    media.pause();
    media.replaceChildren();
    media.removeAttribute("src");
    media.load();
  }

  // dropClips lets go of every clip and moving picture the tree no longer
  // has.
  function dropClips() {
    for (const el of [...moving.keys()]) {
      const stage = el.classList.contains("fl-gallery-stage"); // an enlarged picture is no node's element
      if (stage ? !el.isConnected : els.get(el.dataset.flId) !== el) releaseMoving(el);
    }
    for (const st of [...lotties.values()]) if (els.get(st.node.id) !== st.el) dropLottie(st);
    for (const st of [...clips]) {
      if (els.get(st.el.dataset.flId) === st.el) continue;
      clips.delete(st);
      if (clipSight) { clipSight.unobserve(st.el); clipNear.unobserve(st.el); }
      releaseClip(st);
    }
    settleClips();
  }

  function watchClips() {
    if (clipSight || typeof IntersectionObserver !== "function") return;
    const each = (fn) => (entries) => {
      for (const e of entries) { const st = clipOf.get(e.target); if (st) fn(st, e); }
      settleClips();
    };
    clipSight = new IntersectionObserver(each((st, e) => {
      st.seen = e.isIntersecting && e.intersectionRatio >= 0.25;
      // In a closed dialog or another tab the person can neither see nor
      // stop it.
      if (!e.isIntersecting && st.media && !st.media.paused && !st.el.getClientRects().length) pauseClip(st);
    }), { threshold: [0, 0.25] });
    clipNear = new IntersectionObserver(each((st, e) => {
      st.near = e.isIntersecting;
      if (st.near && st.media) clipPoster(st);
    }), { rootMargin: "300px 0px" });
    // A sound waits for the person to act on the page, and is started inside
    // their act: Safari refuses it a moment later. Moving the focus is no
    // act, and a player acted on itself is left to them: their Space would
    // pause what the page had just started.
    const passing = new Set(["Tab", "Shift", "Control", "Alt", "Meta", "CapsLock", "Escape"]);
    for (const type of ["pointerdown", "pointerup", "click", "keydown"]) {
      document.addEventListener(type, (e) => {
        if (!e.isTrusted || (type === "keydown" && passing.has(e.key))) return;
        const el = e.target instanceof Element && e.target.closest(".fl-clip");
        const st = el && clipOf.get(el);
        if (st && st.media && st.media.paused) st.auto = false;
        if (type === "pointerdown") return;
        acted = true;
        settleClips();
      }, true);
    }
  }

  // replayClips follows a client shown or hidden, or a change of the
  // person's motion setting.
  function replayClips() {
    settleMoving();
    settleLotties();
    for (const st of clips) if (st.media) clipProps(st);
    settleClips();
  }

  function clipMayStart(st) {
    return !!st.media && st.auto && !st.taken && st.seen && host.visible !== false && !reducedMotion() &&
      (st.node.type === "video" || acted);
  }

  // settleClips shares out CLIP_SLOTS connections. The clips the person plays
  // come first and are never stopped here; then the last one played and
  // paused, whose frame the person may be looking at (Chrome keeps such a
  // clip's connection for as long as the player has more to load); then those
  // that start by themselves, in the order the page reads; then those that
  // load ahead. The rest are let go.
  function settleClips() {
    if (snapshotMode || !clips.size) return;
    const all = [...clips].filter((st) => st.media)
      .sort((a, b) => (a.el.compareDocumentPosition(b.el) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1));
    for (const st of all) if (st.ours && !clipMayStart(st)) pauseClip(st);
    let free = CLIP_SLOTS - all.filter((st) => !st.media.paused && !st.ours).length;
    const take = () => free > 0 && free-- > 0;
    const held = all.filter((st) => st.media.paused && st.played && !clipWhole(st.media)).sort((a, b) => b.played - a.played);
    const resting = held.filter((st) => !clipMayStart(st));
    const kept = resting.find((st) => st.seen) || resting[0];
    const keep = new Set(kept && take() ? [kept] : []);
    const auto = all.filter(clipMayStart);
    for (const st of [...auto.filter((x) => x.ours), ...auto.filter((x) => !x.ours && x.media.paused)]) {
      if (take()) { keep.add(st); if (!st.ours) startClip(st); } else if (st.ours) pauseClip(st);
    }
    for (const st of all) {
      if (st.slot && st.media.paused && !keep.has(st) && !take()) parkClip(st);
    }
    for (const st of held) if (st.media.paused && !keep.has(st)) parkClip(st);
    // One frame and the length, for a player at rest.
    for (const st of all) {
      if (st.primed || !st.near || !st.media.paused || st.media.readyState > 0) continue;
      if (!take()) break;
      primeClip(st);
    }
  }

  function clipWhole(m) {
    return m.buffered.length === 1 && m.buffered.start(0) < 0.1 && m.buffered.end(0) >= m.duration - 0.1;
  }

  // parkClip lets go of what a paused clip loads. It keeps its place, and
  // loads ahead again when there is room.
  function parkClip(st) {
    st.at = st.ended || st.atEnd ? 0 : clipAt(st);
    st.ended = st.atEnd = st.primed = st.slot = false;
    st.ownSeek = st.restart = false; // a load drops a seek under way
    st.played = 0;
    st.media.preload = "none";
    st.media.load();
  }

  function primeClip(st) {
    const media = st.media;
    st.primed = st.slot = true;
    media.preload = "metadata";
    // A browser that saves data may not load ahead at all.
    setTimeout(() => { if (st.media === media && media.networkState !== HTMLMediaElement.NETWORK_LOADING) unslotClip(st); }, 5000);
  }

  function unslotClip(st) {
    if (st.slot) { st.slot = false; settleClips(); }
  }

  function startClip(st) {
    const media = st.media, n = ++st.starts;
    clearTimeout(st.timer);
    st.ours = true;
    st.slot = false;
    // An autoplaying video is silent whatever the tree says; the person
    // turns the sound on.
    if (st.node.type === "video") media.muted = true;
    media.play().catch((e) => {
      if (st.media !== media || st.starts !== n) return;
      st.ours = false;
      // Refused by the browser: the person plays it. A sound may still
      // start at their next act.
      if (e && e.name === "NotAllowedError") { st.shown = true; clipControls(st); if (st.node.type === "video") st.auto = false; }
    });
  }

  function pauseClip(st) {
    st.ours = false;
    st.told = "pause";
    st.media.pause();
  }

  function seekClip(st, t) {
    st.ownSeek = true;
    st.media.currentTime = t;
  }

  function listenClip(st, media) {
    const on = (type, fn) => media.addEventListener(type, () => { if (st.media === media) fn(); });
    on("loadedmetadata", () => {
      const to = st.at < media.duration && st.at || clipSpan(st).start;
      st.at = 0;
      // On a slow page it may be playing already.
      if (to && to < media.duration && media.currentTime < Math.min(to, CLIP_RESTART_S)) seekClip(st, to);
    });
    on("loadeddata", () => unslotClip(st));
    // Safari stops at the length and draws no frame ahead.
    on("loadedmetadata", () => setTimeout(() => { if (st.media === media) unslotClip(st); }, 1000));
    on("play", () => {
      st.played = ++plays;
      // The browser takes a clip at its end back to 0 by itself. When it is
      // done before the page's own seek, two seeks end, neither the person's.
      const over = st.ended || st.atEnd;
      if (over) st.restart = true;
      if (media.paused) return; // paused again before this was told
      const { start, end } = clipSpan(st);
      if (media.readyState > 0 && (over || media.currentTime >= end)) seekClip(st, start);
      st.ended = st.atEnd = false;
      if (st.ours) { st.told = "play"; settleClips(); return; }
      takeClip(st);
      st.slot = false;
      settleClips();
      tellClip(st);
    });
    on("pause", () => {
      setTimeout(() => { if (media.paused && !media.seeking) st.restart = false; }, CLIP_SETTLE_MS);
      if (st.ended || media.ended || !media.paused) return;
      // A pause the page did not make is the person's, or the browser's own
      // for a clip off screen, which the page would have paused as well.
      if (st.ours) { if (clipMayStart(st)) takeClip(st); else { st.ours = false; st.told = "pause"; settleClips(); return; } }
      tellClip(st);
      settleClips();
    });
    on("volumechange", () => {
      // Sound turned on in a clip the page started: the person watches it.
      if (st.ownVolume) { st.ownVolume = false; return; }
      if (st.ours && !media.muted) takeClip(st);
    });
    on("enterpictureinpicture", () => { if (st.ours) takeClip(st); });
    on("timeupdate", () => {
      if (media.seeking) return;
      st.last = media.currentTime;
      if (st.last > clipSpan(st).start + CLIP_RESTART_S) st.restart = false;
      // Safari tells no "ended" when a WebM clip played again comes to its end,
      // and says that it still plays.
      if (!media.paused && (media.ended || media.currentTime >= clipSpan(st).end)) endClip(st);
    });
    on("ended", () => endClip(st));
    // Where a seek left from: the player reports its new place before it
    // says the seek is done.
    on("seeking", () => {
      st.from = st.last;
      // Taken back from the end: a play before the seek is done goes on there.
      if (media.currentTime > clipSpan(st).start + CLIP_RESTART_S && !clipOver(media)) st.ended = st.atEnd = false;
    });
    on("seeked", () => {
      st.atEnd = clipOver(media);
      if (st.ownSeek) { st.ownSeek = false; return; }
      if (st.restart && media.currentTime <= clipSpan(st).start + CLIP_RESTART_S) {
        if (media.paused) st.atEnd = true; // the play was taken back: the next one starts over
        return;
      }
      // A clip dragged to its end while it plays may have ended before this.
      if (!st.atEnd) st.ended = false;
      // The browser's own loop goes back to the start by itself.
      if (media.loop && media.currentTime < 0.5 && media.duration - st.from < 1) return;
      if (st.ours) takeClip(st);
      clearTimeout(st.seekTimer);
      const at = clipAt(st);
      st.seekTimer = setTimeout(() => sendClip(st, "seek", at), CLIP_SETTLE_MS);
    });
  }

  // clipOver: the clip stands at the end of its file. Taken there while paused
  // it tells no "ended", and the player may say so a moment after the seek.
  function clipOver(media) {
    return media.ended || media.currentTime >= media.duration - 0.05;
  }

  // endClip is the end of the clip, or of the part of it that plays.
  function endClip(st) {
    const { media, node } = st;
    if (node.loop) {
      seekClip(st, clipSpan(st).start);
      if (media.paused) media.play().catch(() => {});
      return;
    }
    if (st.ended) return;
    st.ended = true;
    st.restart = st.ours = st.auto = false;
    st.told = "pause";
    clearTimeout(st.timer);
    st.shown = true; // so the person can play it again
    clipControls(st);
    media.pause();
    sendClip(st, "ended");
    settleClips();
  }

  // tellClip sends play or pause once the player has settled, and only when
  // it differs from what was last told: with the place they did it at, since
  // the clip may be let go before this is sent.
  function tellClip(st) {
    clearTimeout(st.timer);
    const at = clipAt(st);
    st.timer = setTimeout(() => {
      if (!st.media || st.ended) return;
      const now = st.media.paused ? "pause" : "play";
      if (now === st.told) return;
      st.told = now;
      sendClip(st, now, at);
    }, CLIP_SETTLE_MS);
  }

  function sendClip(st, gesture, at) {
    const h = handler(st.node, gesture);
    if (!h || !st.media) return;
    send(st.node, h, gesture === "ended" ? null : Math.round(at * 1000) / 1000);
  }

  // cleanSVG rebuilds an SVG from an allowlist of elements and attributes:
  // no script, no foreignObject, no event attribute, no reference outside
  // the picture, no url() but a local one. internal/svg is the core's copy of
  // these rules; one fixture set runs against both.
  function cleanSVG(text) {
    const doc = new DOMParser().parseFromString(text, "image/svg+xml");
    const src = doc.documentElement;
    if (!src || src.localName !== "svg" || doc.getElementsByTagName("parsererror").length) return null;
    return copy(src);
  }

  function copy(src) {
    if (!SVG_TAGS.has(src.localName)) return null;
    const el = document.createElementNS(SVG_NS, src.localName);
    let follows = 0;
    for (const a of src.attributes) {
      const name = a.name;
      const v = a.value;
      if (!SVG_ATTRS.has(name) || !keepSVGValue(name, v)) continue;
      if (name === "begin" || name === "end") {
        // Each may follow one other animation. Two that follow each other
        // twice over begin more often without end, and Chrome's tab dies.
        const n = (v.match(/\.(?:begin|end)/g) || []).length;
        if (follows + n > 1) continue;
        follows += n;
      }
      el.setAttribute(name === "xlink:href" ? "href" : name, v);
    }
    for (const c of src.childNodes) {
      if (c.nodeType === Node.TEXT_NODE || c.nodeType === Node.CDATA_SECTION_NODE) el.appendChild(document.createTextNode(c.nodeValue));
      else if (c.nodeType === Node.ELEMENT_NODE) { const k = copy(c); if (k) el.appendChild(k); }
    }
    return el;
  }

  // keepSVGValue reports whether an allowed attribute's value is safe to keep.
  function keepSVGValue(name, v) {
    const local = /^url\(\s*#[A-Za-z0-9_-]+\s*\)$/i.test(v.trim());
    if ((name === "href" || name === "xlink:href") && !/^#[A-Za-z0-9_-]+$/.test(v)) return false;
    if (name === "attributeName") return SVG_ANIMATED.has(v);
    if (name === "begin" || name === "end") return SVG_MOMENT.test(v);
    if (["from", "to", "by", "values"].includes(name) && /url\s*\(|inherit|unset|revert/i.test(v)) return false;
    // These attributes are read as CSS, where \75rl( is url(.
    if (v.includes("\\")) return false;
    if (/url\s*\(/i.test(v) && !local) return false;
    // mask takes any CSS image, and image-set("https://…") needs no url().
    if (name === "mask" && !local && v.trim().toLowerCase() !== "none") return false;
    return !/javascript:|data:/i.test(v);
  }

  // --- Markdown, built node by node --------------------------------------

  function markdown(text) {
    const out = [];
    let list = null;
    for (const block of text.replace(/\r\n/g, "\n").split(/\n{2,}/)) {
      const lines = block.split("\n");
      if (lines.every((l) => /^\s*[-*] /.test(l))) {
        list = document.createElement("ul");
        for (const l of lines) { const li = document.createElement("li"); inline(li, l.replace(/^\s*[-*] /, "")); list.appendChild(li); }
        out.push(list);
        continue;
      }
      const h = /^(#{1,3}) (.*)$/.exec(lines[0]);
      if (h && lines.length === 1) {
        const el = document.createElement("h" + (h[1].length + 1));
        inline(el, h[2]);
        out.push(el);
        continue;
      }
      const p = document.createElement("p");
      lines.forEach((l, i) => { if (i) p.appendChild(document.createElement("br")); inline(p, l); });
      out.push(p);
    }
    return out;
  }

  function inline(parent, text) {
    const re = /(\*\*[^*]+\*\*|\*[^*]+\*|`[^`]+`|\[[^\]]+\]\([^)\s]+\))/g;
    let at = 0;
    for (const m of text.matchAll(re)) {
      if (m.index > at) parent.appendChild(document.createTextNode(text.slice(at, m.index)));
      const t = m[0];
      let el;
      if (t.startsWith("**")) { el = document.createElement("strong"); el.textContent = t.slice(2, -2); }
      else if (t.startsWith("*")) { el = document.createElement("em"); el.textContent = t.slice(1, -1); }
      else if (t.startsWith("`")) { el = document.createElement("code"); el.textContent = t.slice(1, -1); }
      else {
        const lm = /^\[([^\]]+)\]\(([^)\s]+)\)$/.exec(t);
        if (/^https?:\/\//i.test(lm[2])) {
          el = document.createElement("a"); el.href = lm[2]; el.target = "_blank"; el.rel = "noopener noreferrer";
        } else {
          el = document.createElement("span");
        }
        el.textContent = lm[1];
      }
      parent.appendChild(el);
      at = m.index + t.length;
    }
    if (at < text.length) parent.appendChild(document.createTextNode(text.slice(at)));
  }

  // --- the host channel (RFC HM §7, Amendment 3; P3) ----------------------
  //
  // The client that frames the page (loomboard) and the page exchange a
  // small fixed set of postMessage messages, each {fluidHost: 1, type}:
  // in, context and visibility, only from the parent window; out, ready,
  // size, title and attention, to the parent. Everything is display data:
  // nothing here runs, opens or posts what a message says, and no
  // credential travels. The parent's origin cannot be known from the
  // page's opaque one, so the page posts to "*"; it says nothing secret.

  // host is the client's context as the page holds it: what $host.* reads
  // and what goes on state (tokens are applied, never kept here).
  const host = {};
  const HOST_KEYS = ["color_scheme", "locale", "width", "height", "reduced_motion", "visible"];
  const LOCALE = /^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8}){0,4}$/; // as the core's check (fluid.hostLocale)
  const MAX_SIZE = 100000;
  let tokenNames = [];
  let hostTokens = {}; // the client's tokens as applied, for a blend
  let hostAttention = false; // attention sent in this hidden period
  let hostTitle = null;

  function toHost(msg) {
    if (window.parent !== window) window.parent.postMessage(msg, "*");
  }

  function hostListen() {
    window.addEventListener("message", (e) => {
      if (!e.isTrusted || e.source !== window.parent || window.parent === window) return;
      const d = e.data;
      if (!d || typeof d !== "object" || d.fluidHost !== 1) return;
      if (d.type === "context") onContext(d);
      else if (d.type === "visibility") onVisibility(d);
    });
    watchSize();
    toHost({ fluidHost: 1, type: "ready" });
  }

  // hostContext keeps of a context message only the fields it may hold,
  // each checked; a bad field is left out, not the message.
  function hostContext(d) {
    const out = {};
    if (d.color_scheme === "light" || d.color_scheme === "dark") out.color_scheme = d.color_scheme;
    if (typeof d.locale === "string" && d.locale.length <= 35 && LOCALE.test(d.locale)) out.locale = d.locale;
    for (const k of ["width", "height"]) {
      if (typeof d[k] === "number" && Number.isFinite(d[k]) && d[k] >= 0 && d[k] <= MAX_SIZE) out[k] = d[k];
    }
    if (typeof d.reduced_motion === "boolean") out.reduced_motion = d.reduced_motion;
    return out;
  }

  // cleanTokens keeps the client's design tokens that pass the rules of the
  // host channel: at most 64, a name of [a-z0-9-]{1,48}, a value of at most
  // 200 characters with no ; { } < > \ or control character, and no url(,
  // expression( or @import, nor another function that loads (image-set(,
  // image(, src(, element(, cross-fade(). A token that breaks one is
  // dropped; the rest are kept.
  function cleanTokens(t) {
    const out = {};
    if (!t || typeof t !== "object" || Array.isArray(t)) return out;
    let n = 0;
    for (const [name, value] of Object.entries(t)) {
      if (n >= 64) break;
      if (!/^[a-z0-9-]{1,48}$/.test(name) || typeof value !== "string" || value.length > 200) continue;
      if (/[;{}<>\\\u0000-\u001f\u007f]/.test(value)) continue;
      if (/url\(|expression\(|@import|image-set\(|image\(|src\(|element\(|cross-fade\(/i.test(value)) continue;
      out[name] = value;
      n++;
    }
    return out;
  }

  function onContext(d) {
    const next = hostContext(d);
    const before = Object.assign({}, host);
    for (const k of ["color_scheme", "locale", "width", "height", "reduced_motion"]) {
      if (k in next) host[k] = next[k]; else delete host[k];
    }
    const docEl = document.documentElement;
    if (host.color_scheme) { docEl.dataset.theme = host.color_scheme; docEl.style.colorScheme = host.color_scheme; }
    else { delete docEl.dataset.theme; docEl.style.removeProperty("color-scheme"); }
    docEl.lang = host.locale || "en";
    if (typeof host.reduced_motion === "boolean") docEl.dataset.motion = host.reduced_motion ? "reduce" : "full";
    else delete docEl.dataset.motion;
    // What the client says again is no new choice: the person may have
    // pressed the page's button since.
    if (typeof d.muted === "boolean" && d.muted !== hostMuted) { hostMuted = d.muted; setMuted(d.muted); }
    applyTokens(cleanTokens(d.tokens));
    // A design draws its own theme over the client's scheme (§A4.5), and
    // a blend reads the client's tokens: both follow the new context.
    if (design) applyDesign();
    hostContextChanged(before);
  }

  // applyTokens sets each token as --lc-<name> on the root, and takes back
  // the ones the client no longer sends: a context is whole.
  function applyTokens(tokens) {
    const style = document.documentElement.style;
    for (const name of tokenNames) if (!(name in tokens)) style.removeProperty("--lc-" + name);
    for (const [name, value] of Object.entries(tokens)) style.setProperty("--lc-" + name, value);
    tokenNames = Object.keys(tokens);
    hostTokens = tokens;
  }

  function onVisibility(d) {
    if (typeof d.visible !== "boolean" || d.visible === host.visible) return;
    const before = Object.assign({}, host);
    host.visible = d.visible;
    if (d.visible) hostAttention = false;
    hostContextChanged(before);
  }

  // A new context: the agent's state, and the tree's $host text. The tree
  // is rebuilt only when a value its text names has changed: a rebuild
  // blurs a focused input, and on a phone focusing one opens the keyboard,
  // which resizes the client and sends a new height.
  function hostContextChanged(before) {
    const changed = HOST_KEYS.filter((k) => before[k] !== host[k]);
    if (!changed.length) return;
    scheduleState();
    hostSendTitle();
    if (changed.includes("visible") || changed.includes("reduced_motion")) replayClips();
    if (!tree) return;
    if (changed.includes("locale")) { redraw(tree, (n) => DISPLAY.has(n.type)); relabel(); }
    const named = hostNames(tree, new Set());
    if (changed.some((k) => named.has(k))) {
      const keep = new Set();
      setChildren(root, [build(tree, keep)]);
      for (const id of [...els.keys()]) if (!keep.has(id)) { els.delete(id); dropComponent(id); }
      dropClips();
    }
  }

  // hostForState is the context the agent reads on state, without tokens;
  // null before the client said anything.
  function hostForState() {
    const out = {};
    for (const k of HOST_KEYS) if (k in host) out[k] = host[k];
    if (design && drawnTheme) out.theme = drawnTheme;
    if (design && blendRejected.length) out.blend_rejected = blendRejected.slice();
    return Object.keys(out).length ? out : null;
  }

  // --- design systems and themes (RFC HM Amendment 4) ---------------------
  //
  // The core sends the surface's design resolved: tokens the page sets as
  // --fl-<name>, attrs it sets as data-fl-<name>, and themes, each a set of
  // colour tokens. The core has checked and rewritten every value; the page
  // holds them to the host channel's rules all the same, so a value that
  // could load or break out of a declaration is never set. With no design
  // the page keeps its own look and the client's tokens, as before.

  let design = null; // the design drawn: the last frame, or a person's pick ahead of it
  let storedDesign = null; // the last design frame the core sent
  let designVars = []; // custom properties the design set
  let designAttrs = []; // data attributes the design set
  let drawnTheme = "";
  let blendRejected = [];
  let themingTimer = null;
  const DESIGN_KEY = /^[a-z0-9-]{1,40}$/;
  const DESIGN_ENUM = /^[a-z0-9-]{1,32}$/;
  // The stylesheet's names for a few of the design's tokens.
  const DESIGN_ALIAS = { surface: "card", "font-body": "font" };
  // The client's tokens a blend keeps (§A4.6), by the design token each
  // stands for.
  const BLEND = { bg: "bg", fg: "fg", muted: "muted", card: "surface", border: "border", accent: "accent", "accent-fg": "accent-fg", "font-body": "font-body", "font-heading": "font-heading", radius: "radius" };
  // The text pairs held to the contrast floor when the client's colours
  // are blended in, as the core holds a design's (fluid.checkContrast).
  const BLEND_PAIRS = [["fg", "bg"], ["fg", "surface"], ["muted", "bg"], ["accent", "bg"], ["accent-fg", "accent"]];

  function safeDesignValue(v) {
    return typeof v === "string" && v.length <= 300 && !/[;{}<>\\\u0000-\u001f\u007f]/.test(v) &&
      !/url\(|expression\(|@import|image-set\(|image\(|src\(|element\(|cross-fade\(/i.test(v);
  }

  function media(q) {
    return !!(window.matchMedia && window.matchMedia(q).matches);
  }

  // pickTheme is the theme to draw: the one set, or for auto the first of
  // the client's scheme (the browser's when the client said none), a
  // contrast- one first when the browser asks for more contrast.
  function pickTheme(r) {
    const themes = r.themes || {};
    const order = Array.isArray(r.theme_order) ? r.theme_order.filter((t) => themes[t]) : Object.keys(themes);
    if (design.theme !== "auto" && themes[design.theme]) return design.theme;
    const scheme = host.color_scheme || (media("(prefers-color-scheme: dark)") ? "dark" : "light");
    const of = (t) => themes[t] && themes[t].scheme === scheme;
    if (media("(prefers-contrast: more)")) {
      const hi = order.find((t) => t.startsWith("contrast-") && of(t));
      if (hi) return hi;
    }
    return order.find(of) || order[0] || "";
  }

  // rgbOf reads a colour as the browser draws it, over an opaque base: a 1x1
  // canvas, filled with base and then the colour. null when the canvas
  // cannot say.
  let probe = null;
  function rgbOf(colour, base) {
    try {
      if (!probe) probe = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
      if (!probe) return null;
      probe.globalCompositeOperation = "copy";
      probe.fillStyle = "#000";
      probe.fillStyle = base || "#fff";
      probe.fillRect(0, 0, 1, 1);
      probe.globalCompositeOperation = "source-over";
      probe.fillStyle = "#000";
      probe.fillStyle = colour;
      probe.fillRect(0, 0, 1, 1);
      const d = probe.getImageData(0, 0, 1, 1).data;
      return [d[0] / 255, d[1] / 255, d[2] / 255];
    } catch (_) { return null; }
  }

  function contrastOf(a, b) {
    const lum = (c) => {
      const l = c.map((v) => (v <= 0.04045 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)));
      return 0.2126 * l[0] + 0.7152 * l[1] + 0.0722 * l[2];
    };
    const x = lum(a), y = lum(b);
    return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05);
  }

  // blend lays the client's tokens over the theme's colours and fonts, and
  // takes back both colours of any text pair that falls below the floor,
  // until none does: the design's own pairs pass, so it ends.
  function blend(colours, floor) {
    const mine = Object.assign({}, colours);
    const out = Object.assign({}, colours);
    const fromHost = new Set();
    for (const [lc, role] of Object.entries(BLEND)) {
      if (role in out && hostTokens[lc] && safeDesignValue(hostTokens[lc])) { out[role] = hostTokens[lc]; fromHost.add(role); }
    }
    const rejected = [];
    for (let i = 0; i < BLEND_PAIRS.length + 1; i++) {
      const bg = rgbOf(out.bg, "#fff");
      let bad = null;
      for (const [fg, on] of BLEND_PAIRS) {
        if (!fromHost.has(fg) && !fromHost.has(on)) continue;
        const base = on === "bg" ? bg : rgbOf(out[on], out.bg);
        const front = rgbOf(out[fg], on === "bg" ? out.bg : out[on]);
        if (!bg || !base || !front || contrastOf(front, base) < floor) { bad = [fg, on]; break; }
      }
      if (!bad) break;
      for (const role of bad) { out[role] = mine[role]; fromHost.delete(role); }
      rejected.push(bad[0].replace("-", "_") + "/" + bad[1]);
    }
    return { colours: out, rejected };
  }

  // Tenant fonts (RFC HM Amendment 5 §A5.2): the faces the design pins,
  // loaded by hash from the surface's own path under font-src 'self'. Each
  // is a FontFace with checked descriptors, never stylesheet text, and its
  // family is the core's own name (fl-t-<name>-v<n>), which the design's
  // font tokens list first. The set is replaced only when it changes, so a
  // theme switch loads nothing again.
  let tenantFaces = [];
  let tenantFacesKey = "[]";
  const FONT_SHA = /^[0-9a-f]{64}$/;
  const FONT_FAMILY = /^fl-t-[a-z0-9-]{1,40}-v[0-9]{1,9}$/;
  const FONT_RANGE = /^U\+[0-9A-Fa-f?]{1,6}(-[0-9A-Fa-f]{1,6})?( *, *U\+[0-9A-Fa-f?]{1,6}(-[0-9A-Fa-f]{1,6})?)*$/i;

  function loadTenantFonts(list) {
    const faces = (Array.isArray(list) ? list : []).filter((f) => f && typeof f === "object" &&
      FONT_FAMILY.test(f.family) && FONT_SHA.test(f.sha256) && Number.isInteger(f.weight) && f.weight >= 100 && f.weight <= 900 &&
      (f.style === "normal" || f.style === "italic") &&
      (!f.unicode_range || (typeof f.unicode_range === "string" && f.unicode_range.length <= 1024 && FONT_RANGE.test(f.unicode_range))));
    const key = JSON.stringify(faces.map((f) => [f.family, f.weight, f.style, f.unicode_range || "", f.sha256]));
    if (key === tenantFacesKey) return;
    tenantFacesKey = key;
    if (document.fonts) for (const ff of tenantFaces) document.fonts.delete(ff);
    tenantFaces = [];
    if (typeof FontFace !== "function" || !document.fonts) return;
    for (const f of faces) {
      const desc = { weight: String(f.weight), style: f.style, display: "swap" };
      if (f.unicode_range) desc.unicodeRange = f.unicode_range;
      try {
        const ff = new FontFace(f.family, 'url("./_fluid/fonts/t/' + f.sha256 + '.woff2") format("woff2")', desc);
        document.fonts.add(ff);
        tenantFaces.push(ff);
      } catch (_) { /* a face the browser refuses: that text draws by its fallback */ }
    }
  }

  function applyDesign() {
    const docEl = document.documentElement;
    const style = docEl.style;
    for (const name of designVars) style.removeProperty("--fl-" + name);
    for (const name of designAttrs) docEl.removeAttribute("data-fl-" + name);
    designVars = [];
    designAttrs = [];
    designMs = DEFAULT_MS;
    if (!design) {
      delete docEl.dataset.flDesign;
      drawnTheme = "";
      blendRejected = [];
      loadTenantFonts(null);
      return;
    }
    const r = design.resolved;
    loadTenantFonts(r.fonts);
    const theme = pickTheme(r);
    const t = (r.themes || {})[theme];
    if (!t || typeof t !== "object") return;
    const vars = {};
    const set = (k, v) => {
      if (!DESIGN_KEY.test(k) || !safeDesignValue(v)) return;
      vars[DESIGN_ALIAS[k] || k] = v;
    };
    for (const [k, v] of Object.entries(r.tokens || {})) set(k, v);
    let colours = Object.assign({}, t.tokens || {});
    blendRejected = [];
    if (design.blend_host) {
      colours["font-body"] = (r.tokens || {})["font-body"];
      colours["font-heading"] = (r.tokens || {})["font-heading"];
      colours.radius = (r.tokens || {}).radius;
      const b = blend(colours, theme.startsWith("contrast-") ? 7 : 4.5);
      colours = b.colours;
      blendRejected = b.rejected;
    }
    for (const [k, v] of Object.entries(colours)) set(k, v);
    for (const [k, v] of Object.entries(vars)) style.setProperty("--fl-" + k, v);
    designVars = Object.keys(vars);
    const ms = parseFloat(vars.duration);
    if (Number.isFinite(ms)) designMs = ms;
    for (const [k, v] of Object.entries(r.attrs || {})) {
      if (!DESIGN_KEY.test(k) || typeof v !== "string" || !DESIGN_ENUM.test(v)) continue;
      docEl.setAttribute("data-fl-" + k, v);
      designAttrs.push(k);
    }
    docEl.dataset.flDesign = "on";
    const scheme = t.scheme === "dark" ? "dark" : "light";
    docEl.dataset.theme = scheme;
    style.colorScheme = scheme;
    // A switch of theme cross-fades the colours, unless the person asked
    // for less motion; the first draw does not.
    if (drawnTheme && drawnTheme !== theme && !reducedMotion()) {
      const ms = Math.min(Math.max(parseFloat(vars.duration) || DEFAULT_MS, 0), 800);
      docEl.dataset.flTheming = "on";
      clearTimeout(themingTimer);
      themingTimer = setTimeout(() => { delete docEl.dataset.flTheming; }, ms + 50);
    }
    const changed = drawnTheme !== theme;
    drawnTheme = theme;
    themeComponents();
    if (changed) scheduleState();
    if (tree) redraw(tree, (n) => n.type === "chart" || n.type === "theme_switch");
  }

  // designMessage is what a custom component is told of the look: the theme
  // drawn, its scheme, and the tokens set, so its own CSS can read
  // var(--fl-bg) as the page's does. It never carries the client's tokens.
  function designMessage() {
    if (!design || !drawnTheme) return null;
    const tokens = {};
    for (const name of designVars) tokens[name] = document.documentElement.style.getPropertyValue("--fl-" + name);
    if (design.blend_host) for (const role of Object.values(BLEND)) delete tokens[DESIGN_ALIAS[role] || role];
    const t = (design.resolved.themes || {})[drawnTheme] || {};
    return { fluidComponent: 1, type: "theme", theme: drawnTheme, scheme: t.scheme === "dark" ? "dark" : "light", tokens };
  }

  function themeComponents() {
    const m = designMessage();
    if (!m) return;
    for (const c of frames.values()) if (c.ready) toComponent(c, m);
  }

  // auto follows the browser's scheme and contrast as they change.
  function watchDesignMedia() {
    if (!window.matchMedia) return;
    for (const q of ["(prefers-color-scheme: dark)", "(prefers-contrast: more)"]) {
      const mq = window.matchMedia(q);
      const on = () => { if (design && design.theme === "auto") applyDesign(); };
      if (mq.addEventListener) mq.addEventListener("change", on);
    }
    const still = window.matchMedia("(prefers-reduced-motion: reduce)");
    if (still.addEventListener) still.addEventListener("change", replayClips);
  }

  // --- $host in the tree's text --------------------------------------------
  //
  // A text prop of a node (text, label, title, placeholder, alt,
  // submit_label) may hold $host.locale, $host.color_scheme, $host.width,
  // $host.height, $host.reduced_motion or $host.visible. Each such whole
  // token is replaced by the value as text (empty while the client has not
  // said it); any other $host.<name> stays as written. The result is set
  // as text, as every prop is: never HTML.
  const HOST_TEXT_PROPS = ["text", "label", "title", "placeholder", "alt", "submit_label"];
  const HOST_VAR = /\$host\.(locale|color_scheme|width|height|reduced_motion|visible)(?![A-Za-z0-9_])/g;

  function hostText(s) {
    return s.replace(HOST_VAR, (_, k) => (k in host ? String(host[k]) : ""));
  }

  function withHost(node) {
    let out = node;
    for (const k of HOST_TEXT_PROPS) {
      const v = node[k];
      if (typeof v !== "string" || v.indexOf("$host.") < 0) continue;
      if (out === node) out = Object.assign({}, node);
      out[k] = hostText(v);
    }
    return out;
  }

  // hostNames collects into out the $host keys the tree's text names.
  function hostNames(n, out) {
    for (const k of HOST_TEXT_PROPS) {
      if (typeof n[k] !== "string") continue;
      for (const m of n[k].matchAll(HOST_VAR)) out.add(m[1]);
    }
    for (const c of n.children || []) hostNames(c, out);
    return out;
  }

  // --- what the page tells its client -------------------------------------

  // hostTreeChanged follows each new revision: the title, when the tree's
  // root names one, and attention, once per period the surface is hidden
  // (not for the page's first tree, which is no change).
  function hostTreeChanged(first) {
    hostSendTitle();
    if (!first && host.visible === false && !hostAttention) {
      hostAttention = true;
      toHost({ fluidHost: 1, type: "attention" });
    }
  }

  // hostSendTitle tells the client the surface's title when it changes:
  // after a new tree, or a context its $host text names.
  function hostSendTitle() {
    const t = tree && typeof tree.title === "string" ? Array.from(hostText(tree.title).trim()).slice(0, 200).join("") : "";
    if (t && t !== hostTitle) {
      hostTitle = t;
      document.title = t;
      toHost({ fluidHost: 1, type: "title", title: t });
    }
  }

  // watchSize tells the client the height the page wants, in whole pixels,
  // when it changes: for an inline card that grows with its content.
  function watchSize() {
    if (typeof ResizeObserver !== "function" || window.parent === window) return;
    let last = -1, timer = null;
    const report = () => {
      const h = Math.ceil(document.body.getBoundingClientRect().height);
      if (h !== last) { last = h; toHost({ fluidHost: 1, type: "size", height: h }); }
    };
    new ResizeObserver(() => { clearTimeout(timer); timer = setTimeout(report, 100); }).observe(document.body);
  }

  // --- a snapshot ----------------------------------------------------------

  // startSnapshot draws the surface the bundle carries: the host context it
  // gives (with no motion), the design, the tree and the data, in the order
  // the stream sends them. Once fonts and pictures have loaded (or 10 s have
  // passed) it reports, for the driver, what it noticed and the errors it
  // hit.
  async function startSnapshot() {
    const errors = [];
    const err = (e) => { if (errors.length < 10) errors.push(String((e && e.message) || e || "an error").slice(0, 1000)); };
    window.addEventListener("error", (e) => err(e.error || e.message));
    window.addEventListener("unhandledrejection", (e) => err(e.reason));
    let snap = {};
    try { snap = JSON.parse(snapshotEl.textContent) || {}; } catch (e) { err(e); }
    try {
      onContext(Object.assign({}, snap.host || {}, { reduced_motion: true }));
      if (snap.tree) apply(Object.assign({}, snap.tree, { transition: "none" }));
      if (snap.data) applyData(snap.data);
      if (snap.design && typeof snap.design === "object" && snap.design.resolved) { design = storedDesign = snap.design; applyDesign(); }
    } catch (e) { err(e); }
    await settle();
    let notices = [];
    try { notices = snapshotNotices(snap); } catch (e) { err(e); }
    // The driver counts again after it acts on the page (RFC IE §4.9).
    window.__fluidSnapshotNotices = () => snapshotNotices(snap);
    window.__fluidSnapshot = { done: true, notices, errors };
  }

  // settle waits for the page's fonts and pictures, at most 10 s, then two
  // frames, so what is drawn is what the shot takes.
  function settle() {
    const loads = [...root.querySelectorAll("img")].filter((img) => !img.complete).map((img) => new Promise((r) => {
      img.addEventListener("load", r, { once: true });
      img.addEventListener("error", r, { once: true });
    }));
    for (const st of lotties.values()) if (st.loading) loads.push(st.loading);
    const fonts = document.fonts && document.fonts.ready ? document.fonts.ready : Promise.resolve();
    const frames2 = () => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
    return Promise.race([Promise.all([fonts].concat(loads)), new Promise((r) => setTimeout(r, 10000))]).then(frames2);
  }

  // snapshotNotices checks the page as drawn (RFC IE §4.3): at most 50,
  // each {node, kind} by the tree's node id.
  function snapshotNotices(snap) {
    const out = [];
    const add = (node, kind) => {
      if (out.length < 50 && !out.some((n) => n.node === node && n.kind === kind)) out.push({ node, kind });
    };
    const vw = document.documentElement.clientWidth, vh = window.innerHeight;
    const all = [...root.querySelectorAll("[data-fl-id]")];
    // First, so that a long list of the others does not push it out.
    for (const id of skipped) add(id, "effects_skipped");
    const bound = new Set();
    const tree = snap.tree && snap.tree.tree;
    (function walk(n) {
      if (!n || typeof n !== "object") return;
      if (n.from && typeof n.from === "object" && Object.keys(n.from).length) bound.add(n.id);
      (Array.isArray(n.children) ? n.children : []).forEach(walk);
    })(tree);
    const wide = new Set();
    for (const el of all) if (el.getBoundingClientRect().right > vw + 1) wide.add(el);
    let fold = false;
    for (const el of all) {
      const id = el.dataset.flId;
      if (componentType(el.dataset.flType || "")) { add(id, "skipped"); continue; }
      const r = el.getBoundingClientRect();
      if (r.width === 0 && r.height === 0) continue;
      // A row gallery scrolls sideways: its tiles are meant to pass the edge.
      if (el.closest('.fl-gallery[data-layout="row"] > .fl-gallery-tiles')) wide.delete(el);
      const leaf = !el.querySelector("[data-fl-id]");
      // The deepest node that is too wide: its own fault, not its parent's.
      if (wide.has(el) && ![...el.querySelectorAll("[data-fl-id]")].some((k) => wide.has(k))) add(id, "overflow_x");
      if (leaf && el.textContent.trim()) {
        const cs = getComputedStyle(el);
        const cut = cs.overflowX !== "visible" || cs.overflowY !== "visible" || cs.textOverflow === "ellipsis" || Number(cs.webkitLineClamp) > 0;
        if (cut && (el.scrollWidth > el.clientWidth + 1 || el.scrollHeight > el.clientHeight + 1)) add(id, "text_clipped");
      }
      for (const img of el.querySelectorAll("img")) {
        if (img.closest("[data-fl-id]") === el && img.complete && img.naturalWidth === 0) add(id, "image_failed");
      }
      if (el.dataset.flType === "lottie" && "missing" in el.dataset) add(id, "image_failed");
      if (bound.has(id) && !el.textContent.trim() && !el.querySelector("img, svg, canvas")) add(id, "empty");
      if (!snap.full_height && !fold && leaf && r.top >= vh) { fold = true; add(id, "below_fold"); }
    }
    return out;
  }

  watchDialogs();
  if (snapshotMode) {
    startSnapshot();
  } else {
    hostListen();
    watchDesignMedia();
    connect();
    setInterval(markStale, 5000);
  }
})();
