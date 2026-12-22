// @vitest-environment happy-dom
// The frame's containment (the sandbox attribute), the client half of the
// fluidHost channel (nothing before `ready`, a whole context on every change,
// only four message types taken, only from the frame's own window), and the
// lease held while mounted.
import { act, StrictMode, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SurfaceFrame, type SurfaceFrameClient, type SurfaceFrameProps } from "./SurfaceFrame";
import { RELEASE_GRACE_MS } from "./lease";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
// happy-dom loads a frame's page only when told to; the page here is an empty
// document served by this interceptor, so no request leaves the test.
const happy = (
  window as unknown as {
    happyDOM: {
      settings: {
        enableIframePageLoading: boolean;
        fetch: { interceptor: unknown };
      };
    };
  }
).happyDOM.settings;
happy.enableIframePageLoading = true;
happy.fetch.interceptor = {
  beforeAsyncRequest: async () =>
    new Response("<!doctype html><title></title>", { headers: { "content-type": "text/html" } }),
};

const FRAME_PATH = "/v1/workspaces/exposures/exp_1/~f/cap/";

function fakeClient() {
  return {
    exposureFrame: vi.fn<SurfaceFrameClient["exposureFrame"]>(async () => ({
      frame_path: FRAME_PATH,
      expires_at: "",
    })),
    leaseExposure: vi.fn<SurfaceFrameClient["leaseExposure"]>(async () => ({
      lease_expires_at: "",
    })),
    releaseExposureLease: vi.fn<SurfaceFrameClient["releaseExposureLease"]>(async () => {}),
  };
}

/** Stands for the page's window: what the client posts lands in `posted`. */
interface FakeWindow {
  postMessage: ReturnType<typeof vi.fn>;
  posted: () => Array<Record<string, unknown>>;
}

let root: Root | undefined;
let host: HTMLElement | undefined;
let observers: Array<(entries: Array<{ isIntersecting: boolean }>) => void> = [];

beforeEach(() => {
  observers = [];
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(cb: (entries: Array<{ isIntersecting: boolean }>) => void) {
        observers.push(cb);
      }
      observe() {}
      disconnect() {}
    },
  );
});

afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 3; i++) await act(async () => {});
}

async function render(node: ReactNode) {
  if (!root) {
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
  }
  act(() => root!.render(node));
  await settle();
}

function iframe(): HTMLIFrameElement {
  const el = host!.querySelector("iframe");
  if (!el) throw new Error("no iframe");
  return el;
}

/** Gives the frame a window of ours, so posts to it can be read and messages
 *  can claim it as their source. */
function pageWindow(el: HTMLIFrameElement = iframe()): FakeWindow {
  const postMessage = vi.fn();
  const win: FakeWindow = {
    postMessage,
    posted: () => postMessage.mock.calls.map((c) => c[0] as Record<string, unknown>),
  };
  Object.defineProperty(el, "contentWindow", { configurable: true, get: () => win });
  return win;
}

function fromPage(source: unknown, data: unknown) {
  act(() => {
    const ev = new MessageEvent("message", { data });
    Object.defineProperty(ev, "source", { value: source });
    window.dispatchEvent(ev);
  });
}

function props(client: SurfaceFrameClient, more: Partial<SurfaceFrameProps> = {}) {
  return {
    client,
    baseUrl: "https://lc.example/",
    exposureId: "exp_1",
    colorScheme: "light" as const,
    locale: "en-GB",
    reducedMotion: false,
    ...more,
  };
}

describe("SurfaceFrame: the frame", () => {
  it("carries exactly sandbox=allow-scripts and the minted path", async () => {
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client)} />);
    const el = iframe();
    expect(el.getAttribute("sandbox")).toBe("allow-scripts");
    expect(el.getAttribute("src")).toBe("https://lc.example" + FRAME_PATH);
    expect(el.getAttribute("referrerpolicy")).toBe("no-referrer");
    expect(client.exposureFrame).toHaveBeenCalledWith("exp_1", expect.anything());
  });

  it("allows the page's videos full screen and picture-in-picture, and nothing else", async () => {
    await render(<SurfaceFrame {...props(fakeClient())} />);
    expect(iframe().getAttribute("allow")).toBe("fullscreen; picture-in-picture");
  });

  it("takes the exposure id from a surface event's payload", async () => {
    const client = fakeClient();
    await render(
      <SurfaceFrame {...props(client, { exposureId: undefined, surface: { exposure_id: "exp_9" } })} />,
    );
    expect(client.exposureFrame).toHaveBeenCalledWith("exp_9", expect.anything());
  });

  it("draws the fallback and reports a mint that failed", async () => {
    const client = fakeClient();
    const boom = new Error("frame_unavailable");
    client.exposureFrame.mockRejectedValue(boom);
    const onError = vi.fn();
    await render(<SurfaceFrame {...props(client, { onError, fallback: <p>no page</p> })} />);
    expect(host!.querySelector("iframe")).toBeNull();
    expect(host!.textContent).toBe("no page");
    expect(onError).toHaveBeenCalledWith(boom, "frame");
  });
});

describe("SurfaceFrame: client to page", () => {
  it("sends nothing before ready, then the whole context and the visibility", async () => {
    const client = fakeClient();
    const onReady = vi.fn();
    await render(<SurfaceFrame {...props(client, { tokens: { accent: "#0b6e4f" }, onReady })} />);
    const win = pageWindow();
    await render(<SurfaceFrame {...props(client, { tokens: { accent: "#123456" }, onReady })} />);
    expect(win.postMessage).not.toHaveBeenCalled();

    fromPage(win, { fluidHost: 1, type: "ready" });
    expect(onReady).toHaveBeenCalledTimes(1);
    expect(win.posted()).toEqual([
      {
        fluidHost: 1,
        type: "context",
        color_scheme: "light",
        locale: "en-GB",
        width: 0,
        height: 0,
        reduced_motion: false,
        tokens: { accent: "#123456" },
      },
      { fluidHost: 1, type: "visibility", visible: true },
    ]);
    // The page's origin is opaque, so the target is "*".
    expect(win.postMessage.mock.calls.every((c) => c[1] === "*")).toBe(true);
  });

  it("resends the whole context when a field changes, and not otherwise", async () => {
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client, { tokens: { accent: "red", bg: "white" } })} />);
    const win = pageWindow();
    fromPage(win, { fluidHost: 1, type: "ready" });
    win.postMessage.mockClear();

    // The same values in a new object: nothing to say.
    await render(<SurfaceFrame {...props(client, { tokens: { bg: "white", accent: "red" } })} />);
    expect(win.postMessage).not.toHaveBeenCalled();

    await render(
      <SurfaceFrame {...props(client, { colorScheme: "dark", tokens: { accent: "red" } })} />,
    );
    expect(win.posted()).toEqual([
      {
        fluidHost: 1,
        type: "context",
        color_scheme: "dark",
        locale: "en-GB",
        width: 0,
        height: 0,
        reduced_motion: false,
        tokens: { accent: "red" },
      },
    ]);

    // Tokens taken away: the context goes whole, without them.
    win.postMessage.mockClear();
    await render(<SurfaceFrame {...props(client, { colorScheme: "dark" })} />);
    expect(win.posted()).toHaveLength(1);
    expect(win.posted()[0]).not.toHaveProperty("tokens");
  });

  it("tells a page that loaded again everything again", async () => {
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client)} />);
    const win = pageWindow();
    fromPage(win, { fluidHost: 1, type: "ready" });
    win.postMessage.mockClear();
    fromPage(win, { fluidHost: 1, type: "ready" });
    expect(win.posted().map((m) => m.type)).toEqual(["context", "visibility"]);
  });

  it("says hidden for a frame kept mounted, and keeps the frame", async () => {
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client)} />);
    const el = iframe();
    const win = pageWindow();
    fromPage(win, { fluidHost: 1, type: "ready" });
    win.postMessage.mockClear();

    await render(<SurfaceFrame {...props(client, { hidden: true })} />);
    expect(iframe()).toBe(el);
    expect(el.getAttribute("aria-hidden")).toBe("true");
    expect(el.style.visibility).toBe("hidden");
    expect(win.posted()).toEqual([{ fluidHost: 1, type: "visibility", visible: false }]);

    win.postMessage.mockClear();
    await render(<SurfaceFrame {...props(client)} />);
    expect(win.posted()).toEqual([{ fluidHost: 1, type: "visibility", visible: true }]);
    expect(client.exposureFrame).toHaveBeenCalledTimes(1);
  });

  it("says hidden when the frame leaves the viewport or the document hides", async () => {
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client)} />);
    const win = pageWindow();
    fromPage(win, { fluidHost: 1, type: "ready" });
    win.postMessage.mockClear();

    act(() => observers.forEach((cb) => cb([{ isIntersecting: false }])));
    expect(win.posted()).toEqual([{ fluidHost: 1, type: "visibility", visible: false }]);
    act(() => observers.forEach((cb) => cb([{ isIntersecting: true }])));

    win.postMessage.mockClear();
    const state = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(win.posted()).toEqual([{ fluidHost: 1, type: "visibility", visible: false }]);
    state.mockRestore();
  });
});

describe("SurfaceFrame: page to client", () => {
  it("ignores a message from any window but the frame's", async () => {
    const client = fakeClient();
    const onReady = vi.fn();
    const onTitle = vi.fn();
    await render(<SurfaceFrame {...props(client, { onReady, onTitle })} />);
    const win = pageWindow();

    fromPage(window, { fluidHost: 1, type: "ready" });
    fromPage({ postMessage() {} }, { fluidHost: 1, type: "ready" });
    fromPage(null, { fluidHost: 1, type: "title", title: "x" });
    expect(onReady).not.toHaveBeenCalled();
    expect(onTitle).not.toHaveBeenCalled();
    expect(win.postMessage).not.toHaveBeenCalled();
  });

  it("ignores a message without fluidHost: 1 or of another type", async () => {
    const client = fakeClient();
    const cb = { onReady: vi.fn(), onTitle: vi.fn(), onAttention: vi.fn(), onSize: vi.fn() };
    await render(<SurfaceFrame {...props(client, cb)} />);
    const win = pageWindow();

    fromPage(win, { type: "ready" });
    fromPage(win, { fluidHost: 2, type: "ready" });
    fromPage(win, { fluidHost: "1", type: "ready" });
    fromPage(win, "ready");
    fromPage(win, null);
    fromPage(win, { fluidHost: 1, type: "navigate", url: "https://evil.example/" });
    fromPage(win, { fluidHost: 1, type: "context", color_scheme: "dark" });
    fromPage(win, { fluidHost: 1, type: "size", height: "900" });
    fromPage(win, { fluidHost: 1, type: "size", height: Number.NaN });
    fromPage(win, { fluidHost: 1, type: "title", title: { html: "<b>x</b>" } });
    for (const f of Object.values(cb)) expect(f).not.toHaveBeenCalled();
    expect(win.postMessage).not.toHaveBeenCalled();
  });

  it("clamps the height a page asks for and follows it in auto mode", async () => {
    const client = fakeClient();
    const onSize = vi.fn();
    await render(<SurfaceFrame {...props(client, { minHeight: 100, maxHeight: 600, onSize })} />);
    const win = pageWindow();
    expect(iframe().style.height).toBe("100px");

    fromPage(win, { fluidHost: 1, type: "size", height: 321.4 });
    expect(onSize).toHaveBeenLastCalledWith(321);
    expect(iframe().style.height).toBe("321px");

    fromPage(win, { fluidHost: 1, type: "size", height: 100000 });
    expect(onSize).toHaveBeenLastCalledWith(600);
    expect(iframe().style.height).toBe("600px");

    fromPage(win, { fluidHost: 1, type: "size", height: 3 });
    expect(onSize).toHaveBeenLastCalledWith(100);
    expect(iframe().style.height).toBe("100px");
  });

  it("keeps a fixed height whatever the page asks for", async () => {
    const client = fakeClient();
    const onSize = vi.fn();
    await render(<SurfaceFrame {...props(client, { height: 240, onSize })} />);
    const win = pageWindow();
    fromPage(win, { fluidHost: 1, type: "size", height: 900 });
    expect(iframe().style.height).toBe("240px");
    expect(onSize).toHaveBeenCalledWith(900);
  });

  it("passes the title on as bounded plain text, and attention", async () => {
    const client = fakeClient();
    const onTitle = vi.fn();
    const onAttention = vi.fn();
    await render(<SurfaceFrame {...props(client, { onTitle, onAttention })} />);
    const win = pageWindow();

    fromPage(win, { fluidHost: 1, type: "title", title: "  Match\u0000 board  " });
    expect(onTitle).toHaveBeenLastCalledWith("Match  board");
    expect(iframe().getAttribute("title")).toBe("Match  board");

    fromPage(win, { fluidHost: 1, type: "title", title: "x".repeat(500) });
    expect(onTitle.mock.lastCall![0]).toHaveLength(200);

    fromPage(win, { fluidHost: 1, type: "attention", url: "https://evil.example/" });
    expect(onAttention).toHaveBeenCalledWith();
  });
});

describe("SurfaceFrame: the page's sounds", () => {
  it("sends the host's choice, takes the person's, and does not undo it", async () => {
    const client = fakeClient();
    const onMuted = vi.fn();
    const ui = (more: Partial<SurfaceFrameProps>) => <SurfaceFrame {...props(client, { onMuted, ...more })} />;
    await render(ui({ muted: false }));
    const win = pageWindow();
    const last = () => win.posted().filter((m) => m.type === "context").at(-1);
    fromPage(win, { fluidHost: 1, type: "ready" });
    expect(last()).toMatchObject({ muted: false });

    fromPage(win, { fluidHost: 1, type: "mute", muted: "yes" });
    expect(onMuted).not.toHaveBeenCalled();
    fromPage(win, { fluidHost: 1, type: "mute", muted: true });
    expect(onMuted).toHaveBeenCalledExactlyOnceWith(true);

    await render(ui({ muted: false, locale: "uk" }));
    expect(last()).toMatchObject({ locale: "uk", muted: true });
    await render(ui({ muted: true, locale: "uk" }));
    await render(ui({ muted: false, locale: "uk" }));
    expect(last()).toMatchObject({ muted: false });
  });
});

describe("SurfaceFrame: the lease", () => {
  it("is taken at mount, renewed at half its length and released at unmount", async () => {
    vi.useFakeTimers();
    const client = fakeClient();
    await render(<SurfaceFrame {...props(client, { lease: { ttlS: 60 } })} />);
    expect(client.leaseExposure).toHaveBeenCalledTimes(1);
    expect(client.leaseExposure).toHaveBeenCalledWith("exp_1", 60);

    await act(async () => {
      vi.advanceTimersByTime(30_000);
    });
    expect(client.leaseExposure).toHaveBeenCalledTimes(2);

    act(() => root!.unmount());
    root = undefined;
    expect(client.releaseExposureLease).not.toHaveBeenCalled();
    vi.advanceTimersByTime(RELEASE_GRACE_MS);
    expect(client.releaseExposureLease).toHaveBeenCalledTimes(1);
    expect(client.releaseExposureLease).toHaveBeenCalledWith("exp_1");

    vi.advanceTimersByTime(120_000);
    expect(client.leaseExposure).toHaveBeenCalledTimes(2);
  });

  it("is not released between StrictMode's unmount and mount", async () => {
    vi.useFakeTimers();
    const client = fakeClient();
    await render(
      <StrictMode>
        <SurfaceFrame {...props(client)} />
      </StrictMode>,
    );
    vi.advanceTimersByTime(RELEASE_GRACE_MS * 4);
    expect(client.leaseExposure).toHaveBeenCalled();
    expect(client.releaseExposureLease).not.toHaveBeenCalled();
  });

  it("is one lease for two frames of one page, released with the last", async () => {
    vi.useFakeTimers();
    const client = fakeClient();
    await render(
      <>
        <SurfaceFrame {...props(client)} />
        <SurfaceFrame {...props(client)} />
      </>,
    );
    expect(client.leaseExposure).toHaveBeenCalledTimes(1);

    await render(<SurfaceFrame {...props(client)} />);
    vi.advanceTimersByTime(RELEASE_GRACE_MS * 4);
    expect(client.releaseExposureLease).not.toHaveBeenCalled();

    act(() => root!.unmount());
    root = undefined;
    vi.advanceTimersByTime(RELEASE_GRACE_MS);
    expect(client.releaseExposureLease).toHaveBeenCalledTimes(1);
  });

  it("is left to lapse with releaseOnUnmount: false, and not taken with lease: false", async () => {
    vi.useFakeTimers();
    const kept = fakeClient();
    await render(<SurfaceFrame {...props(kept, { lease: { releaseOnUnmount: false } })} />);
    act(() => root!.unmount());
    root = undefined;
    vi.advanceTimersByTime(RELEASE_GRACE_MS * 4);
    expect(kept.leaseExposure).toHaveBeenCalledTimes(1);
    expect(kept.releaseExposureLease).not.toHaveBeenCalled();

    const none = fakeClient();
    await render(<SurfaceFrame {...props(none, { lease: false })} />);
    expect(none.leaseExposure).not.toHaveBeenCalled();
    expect(iframe().getAttribute("sandbox")).toBe("allow-scripts");
  });

  it("stops asking once the server refuses it for good, and still shows the page", async () => {
    vi.useFakeTimers();
    const client = fakeClient();
    const off = Object.assign(new Error("leases_off"), { status: 403 });
    client.leaseExposure.mockRejectedValue(off);
    const onError = vi.fn();
    await render(<SurfaceFrame {...props(client, { lease: { ttlS: 60 }, onError })} />);
    expect(onError).toHaveBeenCalledWith(off, "lease");
    expect(iframe()).toBeTruthy();

    await act(async () => {
      vi.advanceTimersByTime(300_000);
    });
    expect(client.leaseExposure).toHaveBeenCalledTimes(1);

    act(() => root!.unmount());
    root = undefined;
    vi.advanceTimersByTime(RELEASE_GRACE_MS);
    expect(client.releaseExposureLease).not.toHaveBeenCalled();
  });
});

describe("SurfaceFrame: the person's role (RFC IH)", () => {
  function wrapper(): HTMLElement {
    const el = host!.querySelector("[data-fluid-host]");
    if (!el) throw new Error("no wrapper");
    return el as HTMLElement;
  }

  it("takes the role prop as given and reads nothing", async () => {
    const client = Object.assign(fakeClient(), { getExposure: vi.fn() });
    const onRole = vi.fn();
    await render(<SurfaceFrame {...props(client, { role: "viewer", onRole })} />);
    expect(wrapper().getAttribute("data-role")).toBe("viewer");
    expect(onRole).toHaveBeenCalledWith("viewer");
    expect(client.getExposure).not.toHaveBeenCalled();
  });

  it("reads a member's role through getExposure", async () => {
    const client = Object.assign(fakeClient(), {
      getExposure: vi.fn(async () => ({ exposure_id: "exp_1", role: "participant", owner: "alice" })),
    });
    const onRole = vi.fn();
    await render(<SurfaceFrame {...props(client as unknown as SurfaceFrameClient, { onRole })} />);
    expect(client.getExposure).toHaveBeenCalledWith("exp_1", expect.anything());
    expect(wrapper().getAttribute("data-role")).toBe("participant");
    expect(onRole).toHaveBeenCalledWith("participant");
  });

  it("reads a page with no role but its run and workspace as its owner's", async () => {
    const client = Object.assign(fakeClient(), {
      getExposure: vi.fn(async () => ({ exposure_id: "exp_1", state: "live", run_id: "r1", workspace: "plan" })),
    });
    await render(<SurfaceFrame {...props(client as unknown as SurfaceFrameClient)} />);
    expect(wrapper().getAttribute("data-role")).toBe("owner");
  });

  it("names no role when the answer has none and no run or workspace (an older server's, to a member)", async () => {
    const client = Object.assign(fakeClient(), {
      getExposure: vi.fn(async () => ({ exposure_id: "exp_1", state: "live", run_id: "", workspace: "" })),
    });
    const onRole = vi.fn();
    await render(<SurfaceFrame {...props(client as unknown as SurfaceFrameClient, { onRole })} />);
    expect(client.getExposure).toHaveBeenCalled();
    expect(wrapper().hasAttribute("data-role")).toBe(false);
    expect(onRole).not.toHaveBeenCalled();
  });

  it("names no role when it cannot read one, and still shows the page", async () => {
    const failing = Object.assign(fakeClient(), {
      getExposure: vi.fn(async () => {
        throw Object.assign(new Error("not_found"), { status: 404 });
      }),
    });
    const onRole = vi.fn();
    await render(<SurfaceFrame {...props(failing as unknown as SurfaceFrameClient, { onRole })} />);
    expect(wrapper().hasAttribute("data-role")).toBe(false);
    expect(onRole).not.toHaveBeenCalled();
    expect(iframe()).toBeTruthy();

    const plain = fakeClient();
    act(() => root!.unmount());
    root = undefined;
    await render(<SurfaceFrame {...props(plain)} />);
    expect(wrapper().hasAttribute("data-role")).toBe(false);
  });
});
