// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import FontsPanel, { woff2Problem } from "./FontsPanel";

// The panel is mounted for real against a stubbed POST /v1/_fontdef: its list,
// its upload and its versions are all answers of that one route, told apart by
// op.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Call = { op: string; body: Record<string, unknown> };

const ok = (body: unknown) => new Response(JSON.stringify(body), { status: 200 });

function stubServer(answer: (body: Record<string, unknown>) => Response): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(String(input)).toBe("/v1/_fontdef");
      const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
      calls.push({ op: String(body.op), body });
      return answer(body);
    }),
  );
  return calls;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function woff2Bytes(): Uint8Array<ArrayBuffer> {
  const b = new Uint8Array(new ArrayBuffer(64));
  b.set([0x77, 0x4f, 0x46, 0x32]); // "wOF2"
  return b;
}

function setInput(input: HTMLInputElement, value: string) {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  setter.call(input, value);
  input.dispatchEvent(new Event("input", { bubbles: true }));
}

function inputByLabel(el: HTMLElement, label: string): HTMLInputElement {
  const l = [...el.querySelectorAll("label")].find((x) => x.textContent?.startsWith(label));
  const input = l?.querySelector("input");
  if (!input) throw new Error(`no "${label}" input in: ${el.textContent}`);
  return input;
}

async function pick(el: HTMLElement, files: File[]) {
  const input = el.querySelector<HTMLInputElement>('input[type="file"]')!;
  Object.defineProperty(input, "files", { value: files, configurable: true });
  await act(async () => {
    input.dispatchEvent(new Event("change", { bubbles: true }));
  });
  await settle();
}

describe("FontsPanel", () => {
  let mounted: { root: Root; el: HTMLElement } | null = null;
  afterEach(() => {
    if (mounted) act(() => mounted!.root.unmount());
    mounted?.el.remove();
    mounted = null;
    vi.unstubAllGlobals();
  });

  async function mount() {
    const el = document.createElement("div");
    document.body.appendChild(el);
    const root = createRoot(el);
    await act(async () => root.render(<FontsPanel />));
    await settle();
    mounted = { root, el };
    return el;
  }

  it("uploads a picked WOFF2 face as base64 with its weight, style and license", async () => {
    const calls = stubServer((body) => {
      if (body.op === "list" && !body.name) return ok({ names: [], used_bytes: 0, limit_bytes: 33554432 });
      if (body.op === "list") return ok({ name: body.name, versions: [] });
      return ok({ def_id: "fnt_1", name: body.name, version: 1, content_sha256: "x", created_at: "", retired: false,
        definition: { family: "Acme Sans", license: "OFL-1.1", faces: [] } });
    });
    const el = await mount();
    expect(el.textContent).toContain("No fonts uploaded yet.");
    await act(async () => {
      setInput(inputByLabel(el, "Name"), "acme-sans");
      setInput(inputByLabel(el, "Family name"), "Acme Sans");
      setInput(inputByLabel(el, "License"), "OFL-1.1");
    });
    await pick(el, [new File([woff2Bytes()], "AcmeSans-BoldItalic.woff2", { type: "font/woff2" })]);
    expect(el.textContent).toContain("AcmeSans-BoldItalic.woff2");
    const save = [...el.querySelectorAll("button")].find((b) => b.textContent === "Save version")!;
    expect(save.disabled).toBe(false);
    await act(async () => save.click());
    await settle();
    const create = calls.find((c) => c.op === "create");
    expect(create?.body).toMatchObject({
      name: "acme-sans",
      family: "Acme Sans",
      license: "OFL-1.1",
      promote: true,
      faces: [{ weight: 700, style: "italic", data: btoa(String.fromCharCode(...woff2Bytes())) }],
    });
    expect(el.textContent).toContain("Stored version 1.");
  });

  it("refuses a file that is not WOFF2 before anything is sent", async () => {
    const calls = stubServer(() => ok({ names: [], used_bytes: 0, limit_bytes: 33554432 }));
    const el = await mount();
    await act(async () => {
      setInput(inputByLabel(el, "Name"), "acme-sans");
      setInput(inputByLabel(el, "Family name"), "Acme Sans");
      setInput(inputByLabel(el, "License"), "OFL-1.1");
    });
    await pick(el, [new File([new Uint8Array([0, 1, 0, 0, 9, 9])], "acme.ttf")]);
    expect(el.textContent).toContain("Not a WOFF2 file");
    const save = [...el.querySelectorAll("button")].find((b) => b.textContent === "Save version")!;
    expect(save.disabled).toBe(true);
    expect(calls.every((c) => c.op === "list")).toBe(true);
  });

  it("lists the tenant's fonts with their stored bytes and retires a version", async () => {
    const version = {
      def_id: "fnt_1", name: "acme-sans", version: 1, content_sha256: "x", created_at: "", retired: false,
      definition: { family: "Acme Sans", license: "OFL-1.1", faces: [{ weight: 400, style: "normal", sha256: "a".repeat(64), size: 64 }] },
    };
    const calls = stubServer((body) => {
      if (body.op === "list" && !body.name)
        return ok({ names: [{ name: "acme-sans", version_count: 1, live_version_count: 1, latest_version: 1, active_def_id: "fnt_1", active_version: 1, last_updated: "" }],
          used_bytes: 2 << 20, limit_bytes: 32 << 20 });
      if (body.op === "list") return ok({ name: body.name, versions: [version] });
      if (body.op === "face") return ok({ sha256: body.sha256, size: 64, data: btoa(String.fromCharCode(...woff2Bytes())) });
      return ok({ def_id: "fnt_1", retired: true });
    });
    vi.stubGlobal("confirm", () => true);
    const el = await mount();
    expect(el.textContent).toContain("2.0 of 32.0 MiB stored");
    const item = [...el.querySelectorAll("button")].find((b) => b.textContent?.includes("acme-sans"))!;
    await act(async () => item.click());
    await settle();
    expect(el.textContent).toContain("Acme Sans · OFL-1.1 · 1 faces");
    expect(calls.some((c) => c.op === "face" && c.body.sha256 === "a".repeat(64))).toBe(true);
    const retire = [...el.querySelectorAll("button")].find((b) => b.textContent === "Retire")!;
    await act(async () => retire.click());
    await settle();
    expect(calls.find((c) => c.op === "retire")?.body).toMatchObject({ def_id: "fnt_1", retired: true });
  });

  it("woff2Problem flags a file over 1 MiB or without the wOF2 signature", () => {
    expect(woff2Problem(woff2Bytes().buffer as ArrayBuffer)).toBeUndefined();
    expect(woff2Problem(new Uint8Array([1, 2, 3, 4]).buffer)).toBe("notWoff2");
    expect(woff2Problem(new ArrayBuffer((1 << 20) + 1))).toBe("tooLarge");
  });
});
