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
  const els = new Map(); // node id -> element
  let tree = null;
  let rev = 0;
  let local = {};
  let stateTimer = null;
  let localBound = false; // the person bound a value since this load

  // --- the stream ---------------------------------------------------------

  function connect() {
    const es = new EventSource("./_fluid/stream");
    es.addEventListener("snapshot", (e) => {
      let snap;
      try { snap = JSON.parse(e.data); } catch (_) { return; }
      apply(snap);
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
    for (const [k, v] of Object.entries(snap.local || {})) if (!(k in local)) local[k] = v;
    if (changed) setWaiting(false);
    if (snap.closed || !snap.tree) {
      // No tree binds anything: a later host-only post must not carry a
      // value the core would refuse against the next tree.
      tree = null;
      stored = null;
      local = {};
      els.clear();
      frames.clear();
      const p = document.createElement("p");
      p.className = "fl-closed";
      p.textContent = snap.closed ? "This surface is closed." : "Waiting for the agent…";
      root.replaceChildren(p);
      if (changed) hostTreeChanged(first);
      return;
    }
    stored = tree = snap.tree;
    // Local values are pruned against the runtime's tree, never a reaction
    // shown ahead of it: the core checks state posts against its own.
    pruneLocal(tree);
    // The hint is the revision's: a snapshot of the revision already shown
    // (a reconnect) is drawn without motion.
    show(tree, changed ? snap.transition : "none");
    if (changed) hostTreeChanged(first);
  }

  function show(t, hint) {
    tree = t;
    transition(hint, () => {
      const keep = new Set();
      setChildren(root, [build(tree, keep)]);
      for (const id of [...els.keys()]) if (!keep.has(id)) { els.delete(id); dropComponent(id); }
    });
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
    // A revision without ms falls back to the stylesheet's duration, not
    // to the last hint's.
    if (ms !== null) document.documentElement.style.setProperty("--fl-duration", ms + "ms");
    else document.documentElement.style.removeProperty("--fl-duration");
    // A render the fallback still holds goes in first, without motion: this
    // one starts from the screen it makes.
    if (held) held(false);
    const focus = focusState();
    // The person is typing in a field the new tree keeps: the field stays
    // where it is rather than leave with the whole surface.
    if ((kind === "fade" || kind === "slide") && focus && focus.kept) kind = "morph";
    const draw = () => { render(); restoreFocus(focus); };
    if (kind === "none" || reducedMotion()) return draw();
    const dur = ms === null ? DEFAULT_MS : ms;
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
    vt.finished.then(clear, clear);
  }

  // staggerEntering starts each new node's entrance a beat after the one
  // before it, in the order the page reads, so a list builds up rather than
  // appearing at once. It overrides shell.css's entrance only in its delay.
  function staggerEntering(before, ms) {
    let i = 0;
    for (const el of root.querySelectorAll("[data-fl-id]")) {
      if (before.has(el.dataset.flId)) continue;
      const delay = Math.min(i++, 8) * 40;
      if (!delay) continue;
      try {
        document.documentElement.animate(ENTER, {
          duration: ms, delay, easing: EASE, fill: "backwards",
          pseudoElement: "::view-transition-new(fl-" + el.dataset.flId + ")",
        });
      } catch (_) { return; /* the browser animates no transition pseudo-element */ }
    }
  }

  const EASE = "cubic-bezier(.2,.8,.2,1)";
  const ENTER = [{ opacity: 0, transform: "scale(.92)" }, { opacity: 1, transform: "none" }];
  const LEAVE = [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "scale(.96)" }];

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
        if (up && !moved.has(up)) continue;
        el.animate(ENTER, { duration: ms, delay: Math.min(i++, 8) * 40, easing: EASE, fill: "backwards" });
        continue;
      }
      const now = last.get(el);
      let dx = b.rect.left - now.left, dy = b.rect.top - now.top;
      moved.set(el, [dx, dy]);
      // A node moves with its parent: only its own part of the move is its.
      const p = up && moved.get(up);
      if (p) { dx -= p[0]; dy -= p[1]; }
      // A leaf resizes too; a container only moves, or its children would
      // stretch with it.
      const leaf = !el.querySelector("[data-fl-id]");
      const sx = leaf && now.width ? b.rect.width / now.width : 1;
      const sy = leaf && now.height ? b.rect.height / now.height : 1;
      if (Math.abs(dx) < 0.5 && Math.abs(dy) < 0.5 && Math.abs(sx - 1) < 0.01 && Math.abs(sy - 1) < 0.01) continue;
      el.animate([{ transformOrigin: "0 0", transform: `translate(${dx}px, ${dy}px) scale(${sx}, ${sy})` },
                  { transformOrigin: "0 0", transform: "none" }], { duration: ms, easing: EASE });
    }
  }

  // ghost shows a removed node fading out where it was: a copy, inert and
  // out of the page's flow, with no frame in it (a copied frame would load
  // its component again) and no form names (a copied radio button would
  // join the person's group).
  function ghost(el, rect, ms) {
    if (!rect.width || !rect.height) return;
    const g = el.tagName === "IFRAME" ? document.createElement("div") : el.cloneNode(true);
    for (const f of g.querySelectorAll("iframe")) f.replaceWith(document.createElement("div"));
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
    typeOf(node).update(el, withHost(node), keep);
    return el;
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
        const submit = document.createElement("button");
        submit.type = "submit";
        submit.className = "fl-button fl-form-submit";
        submit.textContent = str(node.submit_label) || "Send";
        setChildren(el, [...(node.children || []).map((c) => build(c, keep)), submit]);
        el.onsubmit = (e) => {
          e.preventDefault();
          if (!e.isTrusted) return;
          const h = handler(node, "submit");
          if (!h) return;
          const value = {};
          for (const k of bindsUnder(node)) if (k in local) value[k] = local[k];
          send(node, h, value);
        };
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
    image: {
      create: () => { const el = document.createElement("figure"); el.className = "fl-image"; el.style.margin = "0"; return el; },
      update: (el, node) => { el.replaceChildren(picture(node)); },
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
        if (node.tone) el.dataset.tone = str(node.tone); else delete el.dataset.tone;
        el.disabled = !!node.disabled;
        el.onclick = (e) => { if (!e.isTrusted) return; const h = handler(node, "press"); if (h) send(node, h, null); };
      },
    },
    choices: {
      create: () => { const el = document.createElement("fieldset"); el.className = "fl-choices"; return el; },
      update: (el, node) => {
        const multi = !!node.multiple;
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
      create: (node) => {
        const label = document.createElement("label"); label.className = "fl-field";
        label.append(document.createElement("span"), document.createElement(node.multiline ? "textarea" : "input"));
        return label;
      },
      update: (el, node) => {
        el.firstChild.textContent = str(node.label);
        const input = el.lastChild;
        if (input.tagName === "INPUT") input.type = "text";
        input.placeholder = str(node.placeholder);
        input.maxLength = Number.isInteger(node.max_length) ? node.max_length : 2000;
        if (document.activeElement !== input) input.value = node.bind && node.bind in local ? str(local[node.bind]) : str(node.value);
        input.oninput = (e) => { if (e.isTrusted) bindValue(node, input.value); };
        input.onchange = (e) => { if (!e.isTrusted) return; const h = handler(node, "change"); if (h) send(node, h, input.value); };
        input.onkeydown = (e) => {
          if (!e.isTrusted || e.key !== "Enter" || node.multiline) return;
          const h = handler(node, "submit");
          if (h) { e.preventDefault(); send(node, h, input.value); }
        };
      },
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
        input.checked = node.bind && node.bind in local ? !!local[node.bind] : !!node.value;
        input.onchange = (e) => {
          if (!e.isTrusted) return;
          bindValue(node, input.checked);
          const h = handler(node, "change");
          if (h) send(node, h, input.checked);
        };
      },
    },
  };

  function same(a, b) { return JSON.stringify(a) === JSON.stringify(b); }

  function bindsUnder(node) {
    const out = [];
    (function walk(n) {
      if (n !== node && n.bind) out.push(n.bind);
      for (const c of n.children || []) walk(c);
    })(node);
    return out;
  }

  // --- custom components (RFC HM §6, Amendment 3) ------------------------
  // A node of type x-<name> is drawn in a frame of its own: an opaque origin
  // (sandbox allow-scripts and nothing more) at the core's component
  // host, an address that carries no credential. The page fetches the
  // component's file (./_fluid/component/<name>.js) and hands its source and
  // props to the frame by postMessage, so the agent's code never sees this
  // page's address or its capability. What the component emits comes back
  // by postMessage, taken only from that node's own frame, and is posted to
  // ./_fluid/component-event: the core publishes it as the component's,
  // never as the person's.

  const COMPONENT_HOST = (() => {
    const at = location.pathname.indexOf("/v1/workspaces/exposures/");
    return (at >= 0 ? location.pathname.slice(0, at) : "") + "/v1/fluid/component-host";
  })();
  const frames = new Map(); // node id -> {frame, name, props, ready}
  const emitBudget = { tokens: 10, at: Date.now() };

  function componentProps(node) {
    const out = {};
    for (const [k, v] of Object.entries(node)) if (!["id", "type", "on", "children", "bind"].includes(k)) out[k] = v;
    return out;
  }

  function componentType(type) {
    return /^x-[a-z0-9-]{1,48}$/.test(type) ? type.slice(2) : null;
  }

  const component = {
    create: (node) => {
      const frame = document.createElement("iframe");
      frame.className = "fl-component";
      frame.setAttribute("sandbox", "allow-scripts");
      frame.setAttribute("referrerpolicy", "no-referrer");
      frame.setAttribute("title", str(node.title || node.alt || node.type));
      frames.set(node.id, { frame, name: componentType(node.type), props: null, ready: false, hellos: 0, helloAt: 0 });
      frame.src = COMPONENT_HOST;
      return frame;
    },
    update: (el, node) => {
      const c = frames.get(node.id);
      if (!c || c.frame !== el) return;
      const props = componentProps(node);
      const text = JSON.stringify(props);
      if (c.ready && c.props !== text) el.contentWindow.postMessage({ fluidComponent: 1, type: "update", props }, "*");
      c.props = text;
    },
  };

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
    if (frames.get(id) !== c || !c.frame.contentWindow) return;
    c.ready = true;
    c.frame.contentWindow.postMessage({ fluidComponent: 1, type: "load", node: id, source, props: JSON.parse(c.props || "{}") }, "*");
  }

  function dropComponent(id) {
    const c = frames.get(id);
    if (!c) return;
    frames.delete(id);
    if (c.ready && c.frame.contentWindow) c.frame.contentWindow.postMessage({ fluidComponent: 1, type: "unmount" }, "*");
  }

  // takeHello lets a frame ask for its component's file again only when it
  // has plausibly reloaded (moved in the page): each hello costs a fetch of
  // up to 512 KiB through the worker, and the component's own code can post
  // one. At most one each two seconds, and twenty in a frame's life.
  function takeHello(c) {
    const now = Date.now();
    if (c.hellos >= 20 || (c.hellos > 0 && now - c.helloAt < 2000)) return false;
    c.hellos += 1;
    c.helloAt = now;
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

  window.addEventListener("message", (e) => {
    let id = null, c = null;
    for (const [k, v] of frames) if (e.source && v.frame.contentWindow === e.source) { id = k; c = v; break; }
    if (!c) return; // only a component's own frame is heard
    const m = e.data;
    if (!m || m.fluidComponent !== 1) return;
    if (m.type === "hello") { if (takeHello(c)) { c.ready = false; loadComponent(id, c); } } // again after the frame reloads
    else if (m.type === "size" && Number.isFinite(m.height)) c.frame.style.height = Math.min(Math.max(m.height, 16), 2000) + "px";
    else if (m.type === "emit" && typeof m.name === "string" && takeEmit()) {
      // The node is the frame's own, whatever the message says.
      const body = { node: id, name: m.name };
      if (m.value !== null && m.value !== undefined) body.value = m.value;
      post("./_fluid/component-event", body).catch(() => {});
    }
  });

  // --- what the person does ----------------------------------------------

  function bindValue(node, value) {
    if (!node.bind) return;
    local[node.bind] = value;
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
      if (localBound) body.local = local;
      const h = hostForState();
      if (h) body.host = h;
      if (!body.local && !body.host) return;
      post("./_fluid/state", body).then((res) => {
        if (res.status !== 429) return;
        const s = parseInt(res.headers.get("Retry-After"), 10);
        scheduleState(Math.min(Math.max(Number.isFinite(s) ? s : 5, 1), 60) * 1000);
      }, () => {});
    }, delay || 1000);
  }

  async function send(node, h, value) {
    const sentRev = rev;
    // A prepared reaction is the next screen already: no waiting line.
    const ahead = Array.isArray(h.then) && react(h.then);
    if (h.wake && !ahead) setWaiting(true);
    const body = { node: node.id, name: h.event };
    if (value !== null && value !== undefined) body.value = value;
    // Back to the runtime's tree when it did not apply the reaction and has
    // sent nothing newer.
    const back = () => { if (ahead && rev === sentRev && stored) show(stored); };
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
        if (h.wake && res.status === 202 && rev === sentRev) setWaiting(true);
      }
    }
    if (res.status === 429) {
      setWaiting(false);
      toast("The agent is busy. Try again in a moment.");
    } else if (res.status >= 400 && res.status !== 409) {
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
    "defs", "lineargradient", "radialgradient", "stop", "title", "desc", "clippath", "mask", "pattern", "use", "symbol"]);
  const SVG_ATTRS = new Set(["viewbox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
    "d", "points", "fill", "fill-opacity", "fill-rule", "stroke", "stroke-width", "stroke-opacity", "stroke-linecap",
    "stroke-linejoin", "stroke-dasharray", "opacity", "transform", "id", "class", "offset", "stop-color", "stop-opacity",
    "gradientunits", "gradienttransform", "font-size", "font-family", "font-weight", "text-anchor", "dominant-baseline",
    "clip-path", "mask", "preserveaspectratio", "href", "xlink:href", "xmlns", "xmlns:xlink", "role", "aria-label", "patternunits"]);

  function picture(node) {
    if (node.svg) {
      const svg = cleanSVG(str(node.svg));
      if (svg) { if (node.alt) svg.setAttribute("aria-label", str(node.alt)); svg.setAttribute("role", "img"); return svg; }
    }
    if (node.file) {
      const img = document.createElement("img");
      img.alt = str(node.alt);
      img.src = "./_fluid/files/" + str(node.file).split("/").map(encodeURIComponent).join("/");
      return img;
    }
    const span = document.createElement("span");
    span.className = "fl-emoji";
    span.textContent = str(node.emoji);
    if (node.alt) span.setAttribute("aria-label", str(node.alt));
    return span;
  }

  // cleanSVG rebuilds an SVG from an allowlist of elements and attributes:
  // no script, no foreignObject, no event attribute, no reference outside
  // the picture, no url() but a local one.
  function cleanSVG(text) {
    const doc = new DOMParser().parseFromString(text, "image/svg+xml");
    const src = doc.documentElement;
    if (!src || src.localName !== "svg" || doc.getElementsByTagName("parsererror").length) return null;
    return copy(src);
  }

  function copy(src) {
    if (!SVG_TAGS.has(src.localName.toLowerCase())) return null;
    const el = document.createElementNS(SVG_NS, src.localName);
    for (const a of src.attributes) {
      const name = a.name.toLowerCase();
      const v = a.value;
      if (!SVG_ATTRS.has(name)) continue;
      if ((name === "href" || name === "xlink:href") && !v.startsWith("#")) continue;
      if (/url\s*\(/i.test(v) && !/^url\(\s*#[A-Za-z0-9_-]+\s*\)$/i.test(v.trim())) continue;
      if (/javascript:|data:/i.test(v)) continue;
      el.setAttribute(name === "xlink:href" ? "href" : a.name, v);
    }
    for (const c of src.childNodes) {
      if (c.nodeType === Node.TEXT_NODE) el.appendChild(document.createTextNode(c.nodeValue));
      else if (c.nodeType === Node.ELEMENT_NODE) { const k = copy(c); if (k) el.appendChild(k); }
    }
    return el;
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
    applyTokens(cleanTokens(d.tokens));
    hostContextChanged(before);
  }

  // applyTokens sets each token as --lc-<name> on the root, and takes back
  // the ones the client no longer sends: a context is whole.
  function applyTokens(tokens) {
    const style = document.documentElement.style;
    for (const name of tokenNames) if (!(name in tokens)) style.removeProperty("--lc-" + name);
    for (const [name, value] of Object.entries(tokens)) style.setProperty("--lc-" + name, value);
    tokenNames = Object.keys(tokens);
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
    if (!tree) return;
    const named = hostNames(tree, new Set());
    if (changed.some((k) => named.has(k))) {
      const keep = new Set();
      setChildren(root, [build(tree, keep)]);
      for (const id of [...els.keys()]) if (!keep.has(id)) { els.delete(id); dropComponent(id); }
    }
  }

  // hostForState is the context the agent reads on state, without tokens;
  // null before the client said anything.
  function hostForState() {
    const out = {};
    for (const k of HOST_KEYS) if (k in host) out[k] = host[k];
    return Object.keys(out).length ? out : null;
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

  hostListen();
  connect();
})();
