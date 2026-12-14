// The host of a FluidUI custom component (RFC HM §6, Amendment 3). This
// document is the core's, the same for every surface, and is served from an
// address that carries no credential: the component, the agent's own code,
// runs here in an opaque origin of its own and cannot reach the page's
// document. Its source arrives from the surface's page by postMessage and is
// loaded from a blob, so neither its document nor its module address holds
// the page's frame capability. The policy allows no fetch, frame or form,
// and this script removes WebRTC before the component runs (below). CSP
// does not govern preconnect or DNS prefetch, nor the name a navigation
// looks up, so a component can still leak what it holds (its props, what
// the person types into it) in the names and addresses it has the browser
// look up and connect to, but it holds no capability or credential, and
// no live data. After each load of its
// frame the page sends a ping with a fresh nonce and a MessageChannel port,
// and loads the component only once this host answers on that port: a
// document the frame navigated to cannot, and the page then tears the
// frame down. Everything after the ping, both ways, goes on the port.
//
// The module exports (default, or as Component) a class with mount(el,
// props, api), update(props) and unmount(); api.emit(name, value) sends an
// event to the page, which posts it to the core as the component's.
//
// The page's design (RFC HM Amendment 4) arrives as a theme message: its
// tokens are set as --fl-<name> on this document's root, so a component's
// CSS can read var(--fl-bg) as the page's does, and an optional
// theme({theme, scheme, tokens}) is called on each switch.
"use strict";
(function () {
  // WebRTC is the one way to reach any address that no policy governs here:
  // no engine enforces CSP's webrtc directive (Chrome 158 tested; Firefox
  // and Safari have not built it), and no header or sandbox flag covers it.
  // So its constructors leave this document before the component's module
  // runs, and the component cannot get them back: a frame it makes is a
  // document of another opaque origin (this host's sandbox), so it cannot
  // reach that frame's constructors; the only script that frame can run is
  // this one (the policy allows no other inline script, and a blob made
  // here is not its origin's), which removes them there too; and a worker
  // has none. shell_leak_browser_test.go tries each way.
  for (const n of Object.getOwnPropertyNames(window)) {
    if (/^(webkit)?RTC/.test(n)) {
      try { delete window[n]; } catch (_) { /* not configurable: none is */ }
    }
  }
  const root = document.getElementById("fluid-component");
  let started = false;
  let node = "";
  let inst = null;
  let look = null; // the last theme message
  let lookVars = [];
  let port = null; // the page's channel, from its ping

  // applyLook sets the page's tokens on this document: only names and
  // values the page's own rules let through (the core resolved them).
  function applyLook(m) {
    const style = document.documentElement.style;
    for (const n of lookVars) style.removeProperty("--fl-" + n);
    lookVars = [];
    const tokens = m.tokens && typeof m.tokens === "object" ? m.tokens : {};
    for (const [n, v] of Object.entries(tokens)) {
      if (!/^[a-z0-9-]{1,40}$/.test(n) || typeof v !== "string" || v.length > 300) continue;
      if (/[;{}<>\\\u0000-\u001f\u007f]/.test(v) || /url\(|expression\(|@import|image-set\(|image\(|src\(|element\(|cross-fade\(/i.test(v)) continue;
      style.setProperty("--fl-" + n, v);
      lookVars.push(n);
    }
    document.documentElement.style.colorScheme = m.scheme === "dark" ? "dark" : "light";
    look = { theme: String(m.theme || ""), scheme: m.scheme === "dark" ? "dark" : "light", tokens: Object.assign({}, tokens) };
    tellLook();
  }

  function tellLook() {
    if (!look || !inst || typeof inst.theme !== "function") return;
    try { inst.theme(Object.assign({}, look, { tokens: Object.assign({}, look.tokens) })); } catch (_) { /* the component's own */ }
  }

  function toParent(msg) {
    if (!port) return;
    msg.fluidComponent = 1;
    port.postMessage(msg);
  }

  function size() {
    toParent({ type: "size", height: Math.ceil(document.documentElement.scrollHeight) });
  }

  async function load(source, props) {
    const url = URL.createObjectURL(new Blob([source], { type: "text/javascript" }));
    try {
      const mod = await import(url);
      const C = mod.default || mod.Component;
      inst = typeof C === "function" ? new C() : C;
      if (!inst || typeof inst.mount !== "function") throw new Error("the component exports no class with mount()");
      const api = {
        emit(name, value) {
          let v = value === undefined ? null : value;
          try { v = JSON.parse(JSON.stringify(v)); } catch (_) { return; }
          toParent({ type: "emit", node, name: String(name), value: v });
        },
      };
      await inst.mount(root, props || {}, api);
      tellLook();
      size();
    } catch (err) {
      toParent({ type: "error", message: String((err && err.message) || err).slice(0, 500) });
    } finally {
      URL.revokeObjectURL(url);
    }
  }

  // The page's ping is the one message taken on the window: it hands this
  // document its port, once.
  window.addEventListener("message", (e) => {
    if (port || e.source !== window.parent || !e.ports || e.ports.length !== 1) return;
    const m = e.data;
    if (!m || m.fluidComponent !== 1 || m.type !== "ping" || typeof m.nonce !== "string") return;
    port = e.ports[0];
    port.onmessage = (ev) => fromPage(ev.data);
    toParent({ type: "pong", nonce: m.nonce });
  });

  function fromPage(m) {
    if (!m || m.fluidComponent !== 1) return;
    if (m.type === "load" && !started && typeof m.source === "string") {
      started = true;
      node = String(m.node || "");
      load(m.source, m.props);
    } else if (m.type === "update" && inst && typeof inst.update === "function") {
      try { inst.update(m.props || {}); size(); } catch (_) { /* the component's own */ }
    } else if (m.type === "theme") {
      applyLook(m);
    } else if (m.type === "unmount" && inst && typeof inst.unmount === "function") {
      try { inst.unmount(); } catch (_) { /* the component's own */ }
      inst = null;
    }
  }

  if (window.ResizeObserver) new ResizeObserver(size).observe(document.documentElement);
})();
