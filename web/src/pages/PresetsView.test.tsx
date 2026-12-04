// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// The editor is CodeMirror; a textarea stands in for it, so the test reads the
// text the page hands it.
vi.mock("@loomcycle/code-editor", () => ({
  CodeEditor: (p: { value: string; ariaLabel?: string; readOnly?: boolean }) => (
    <textarea className="stub-editor" aria-label={p.ariaLabel} readOnly={p.readOnly} value={p.value} onChange={() => {}} />
  ),
}));

import PresetsView from "./PresetsView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const UNITS = [
  { name: "personal", kind: "preset", description: "One person on one machine." },
  { name: "base", kind: "preset", description: "Providers and tiers." },
  { name: "chat", kind: "bundle", description: "Two conversational agents." },
];

function stubServer(): string[] {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      urls.push(url);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_presets") return json({ units: UNITS });
      if (url === "/v1/_env_template") return json({ env: "LOOMCYCLE_LISTEN_ADDR=127.0.0.1:8787\n" });
      const m = url.match(/^\/v1\/_presets\/(.+)$/);
      if (m) return json({ name: m[1], yaml: `# ${m[1]}\nagents: {}\n` });
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return urls;
}

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function names(el: HTMLElement): string[] {
  return [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
}

function row(el: HTMLElement, name: string): HTMLElement {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => x.textContent === name);
  if (!n) throw new Error(`no "${name}" row`);
  return n.closest(".etree-row") as HTMLElement;
}

const editor = (el: HTMLElement) => el.querySelector<HTMLTextAreaElement>(".stub-editor");
const grid = (el: HTMLElement) => el.querySelector(".console-detail .console-meta-grid")?.textContent ?? "";

describe("PresetsView", () => {
  let root: Root | null = null;
  let el: HTMLElement;
  beforeEach(() => {
    localStorage.clear();
    el = document.createElement("div");
    document.body.appendChild(el);
  });
  afterEach(() => {
    if (root) act(() => root!.unmount());
    root = null;
    el.remove();
    vi.unstubAllGlobals();
  });

  async function mount() {
    root = createRoot(el);
    await act(async () => root!.render(<PresetsView />));
    await settle();
  }

  it("groups the units by kind and opens the first with its YAML", async () => {
    stubServer();
    await mount();
    expect(names(el)).toEqual(["presets", "base", "personal", "bundles", "chat", "env template", ".env.insecure.example"]);
    expect(grid(el)).toContain("kindpreset");
    expect(grid(el)).toContain("selectpresets: [base]");
    expect(editor(el)?.value).toBe("# base\nagents: {}\n");
    expect(editor(el)?.readOnly).toBe(true);
  });

  it("shows a bundle after base and the env template as text to copy", async () => {
    const urls = stubServer();
    await mount();
    await act(async () => row(el, "chat").click());
    await settle();
    expect(grid(el)).toContain("selectpresets: [base, chat]");
    await act(async () => row(el, ".env.insecure.example").click());
    await settle();
    expect(urls).toContain("/v1/_env_template");
    expect(grid(el)).toContain("kindenv template");
    expect(grid(el)).not.toContain("select");
    expect(editor(el)?.value).toBe("LOOMCYCLE_LISTEN_ADDR=127.0.0.1:8787\n");
  });

  it("reads each unit once and copies the one shown", async () => {
    const urls = stubServer();
    const writeText = vi.fn(async () => {});
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    await mount();
    await act(async () => row(el, "chat").click());
    await settle();
    await act(async () => row(el, "base").click());
    await settle();
    expect(urls.filter((u) => u === "/v1/_presets/base")).toHaveLength(1);
    const copy = [...el.querySelectorAll("button")].find((b) => b.textContent === "Copy")!;
    await act(async () => copy.click());
    expect(writeText).toHaveBeenCalledWith("# base\nagents: {}\n");
    expect(copy.textContent).toBe("Copied");
  });

  it("folds a group", async () => {
    stubServer();
    await mount();
    await act(async () => row(el, "presets").click());
    expect(names(el)).toEqual(["presets", "bundles", "chat", "env template", ".env.insecure.example"]);
  });
});
