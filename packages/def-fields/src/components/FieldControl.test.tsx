// @vitest-environment happy-dom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it } from "vitest";
import type { FieldSpec } from "../types";
import { FieldControl } from "./FieldControl";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

function render(spec: FieldSpec, value: unknown): HTMLElement {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  act(() => root!.render(<FieldControl spec={spec} value={value} onChange={() => {}} />));
  return host;
}

const list = (options?: readonly string[]): FieldSpec => ({
  key: "webhooks", label: "Outbound webhooks", group: "capabilities", type: "string-list",
  hint: "names", ...(options ? { options } : {}),
});

describe("a string list with options", () => {
  it("offers the names not already in the list", () => {
    const el = render(list(["notify-crm", "open-ticket"]), ["notify-crm"]);
    const input = el.querySelector<HTMLInputElement>("input.lc-df-chip-add")!;
    const dl = el.querySelector("datalist")!;
    expect(input.getAttribute("list")).toBe(dl.id);
    expect([...dl.querySelectorAll("option")].map((o) => o.getAttribute("value"))).toEqual(["open-ticket"]);
  });

  it("offers nothing without options", () => {
    const el = render(list(), []);
    expect(el.querySelector("datalist")).toBeNull();
    expect(el.querySelector("input.lc-df-chip-add")!.hasAttribute("list")).toBe(false);
  });
});
