// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import UserProfileEntry from "./UserProfileEntry";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};

let root: Root;
let el: HTMLElement;
let bodies: Record<string, unknown>[];
let urls: string[];
/** The saved profile's document id, "" while there is none. */
let saved: string;

function Where() {
  const l = useLocation();
  return <output>{l.pathname + l.search}</output>;
}

beforeEach(() => {
  bodies = [];
  urls = [];
  saved = "";
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
      bodies.push(body);
      urls.push(String(input));
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (body.op === "import_md") return json({ document_id: "new-doc" });
      return json(
        saved
          ? { markdown: "# Mine", title: "User Profile", document_id: saved }
          : { markdown: "# User Profile\n\nName: Ada", title: "User Profile", provisioned: false },
      );
    }),
  );
  el = document.createElement("div");
  document.body.appendChild(el);
  root = createRoot(el);
  act(() =>
    root.render(
      <MemoryRouter initialEntries={["/documents"]}>
        <UserProfileEntry browse={{ scopeId: "ada" }} />
        <Where />
      </MemoryRouter>,
    ),
  );
});

afterEach(() => {
  act(() => root.unmount());
  el.remove();
  vi.unstubAllGlobals();
});

const where = () => el.querySelector("output")!.textContent;
const editor = () => document.querySelector<HTMLTextAreaElement>(".user-profile-editor textarea");
const click = async (b: Element | null) => {
  act(() => (b as HTMLButtonElement).click());
  await settle();
};
const openIt = () => click(el.querySelector("button"));
const saveIt = () => click(document.querySelector(".user-profile-editor button.primary"));

describe("UserProfileEntry", () => {
  it("opens a saved profile as the document it is", async () => {
    saved = "doc-1";
    await openIt();
    expect(where()).toBe("/documents/doc-1?scope=user");
    expect(editor()).toBeNull();
  });

  it("edits the template and creates the document on the first save only", async () => {
    await openIt();
    expect(editor()!.value).toContain("Name: Ada");
    expect(bodies.map((b) => b.op)).toEqual(["export_md"]);
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(editor(), "# User Profile\n\nMine");
      editor()!.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await saveIt();
    expect(bodies.at(-1)).toEqual({ op: "import_md", path: "/memory/user_root", scope: "user", markdown: "# User Profile\n\nMine" });
    expect(urls.every((u) => u.includes("scope_id=ada"))).toBe(true);
    expect(where()).toBe("/documents/new-doc?scope=user");
  });

  it("does not replace a profile saved meanwhile, and keeps the text", async () => {
    await openIt();
    saved = "doc-2";
    await saveIt();
    expect(bodies.some((b) => b.op === "import_md")).toBe(false);
    expect(document.querySelector(".error-banner")!.textContent).toContain("A profile was saved in the meantime");
    expect(editor()!.value).toContain("Name: Ada");
  });
});
