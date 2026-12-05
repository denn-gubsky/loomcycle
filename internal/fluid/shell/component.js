// The host of a FluidUI custom component (RFC HM §6, Amendment 3). This
// document is the core's, the same for every surface, and is served from an
// address that carries no credential: the component, the agent's own code,
// runs here in an opaque origin of its own and cannot reach the page's
// document. Its source arrives from the surface's page by postMessage and is
// loaded from a blob, so neither its document nor its module address holds
// the page's frame capability. The policy allows no fetch, frame or form;
// CSP does not govern WebRTC, DNS prefetch or the frame navigating itself,
// so a component can still leak what it holds (its props, what the person
// types into it), but it holds no capability or credential.
//
// The module exports (default, or as Component) a class with mount(el,
// props, api), update(props) and unmount(); api.emit(name, value) sends an
// event to the page, which posts it to the core as the component's.
"use strict";
(function () {
  const root = document.getElementById("fluid-component");
  let started = false;
  let node = "";
  let inst = null;

  function toParent(msg) {
    msg.fluidComponent = 1;
    window.parent.postMessage(msg, "*");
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
      size();
    } catch (err) {
      toParent({ type: "error", message: String((err && err.message) || err).slice(0, 500) });
    } finally {
      URL.revokeObjectURL(url);
    }
  }

  window.addEventListener("message", (e) => {
    if (e.source !== window.parent) return;
    const m = e.data;
    if (!m || m.fluidComponent !== 1) return;
    if (m.type === "load" && !started && typeof m.source === "string") {
      started = true;
      node = String(m.node || "");
      load(m.source, m.props);
    } else if (m.type === "update" && inst && typeof inst.update === "function") {
      try { inst.update(m.props || {}); size(); } catch (_) { /* the component's own */ }
    } else if (m.type === "unmount" && inst && typeof inst.unmount === "function") {
      try { inst.unmount(); } catch (_) { /* the component's own */ }
      inst = null;
    }
  });

  if (window.ResizeObserver) new ResizeObserver(size).observe(document.documentElement);
  toParent({ type: "hello" });
})();
