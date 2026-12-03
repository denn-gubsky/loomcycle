import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import LineagePanel from "../components/LineagePanel";
import { LibraryDataProvider, type LibraryDataLayer } from "./dataLayer";
import type { LibraryEntry } from "../types";
import { contextWindowLabel } from "./contextWindow";

describe("contextWindowLabel", () => {
  it("compacts a known window", () => {
    expect(contextWindowLabel(200000)).toBe("200k");
    expect(contextWindowLabel(32768)).toBe("33k");
    expect(contextWindowLabel(8192)).toBe("8.2k");
    expect(contextWindowLabel(1_000_000)).toBe("1.0M");
    expect(contextWindowLabel(512)).toBe("512");
  });

  it("is null for an unknown window", () => {
    expect(contextWindowLabel(undefined)).toBeNull();
    expect(contextWindowLabel(0)).toBeNull();
  });
});

describe("LineagePanel", () => {
  const entry = (name: string, context_window?: number): LibraryEntry => ({
    name,
    source: "static-only",
    in_static: true,
    in_substrate: false,
    version_count: 0,
    context_window,
  });
  // A server render runs no effects, so the data layer is never called; the
  // splitter reads its stored width, so a node test gets an empty storage.
  const data = {} as LibraryDataLayer;
  if (typeof globalThis.localStorage === "undefined") {
    Object.defineProperty(globalThis, "localStorage", {
      configurable: true,
      value: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
    });
  }
  const render = (entries: LibraryEntry[]) =>
    renderToStaticMarkup(
      createElement(LibraryDataProvider, {
        value: data,
        children: createElement(LineagePanel, {
          kind: "agentdef",
          kindLabel: "agents",
          entries,
          splitterStorageKey: "t",
          renderDefinition: () => null,
        }),
      }),
    );

  it("shows the selected agent's context window, and nothing for an unknown one", () => {
    expect(render([entry("big", 200000), entry("unknown")])).toContain("context window 200k");
    expect(render([entry("unknown")])).not.toContain("context window");
  });

  it("draws the names as a prefix tree, the folders with their counts", () => {
    const html = render([entry("chat/high"), entry("chat/medium"), entry("solo")]);
    expect(html).toContain(">chat/<");
    expect(html).toMatch(/>chat\/<\/span><span class="etree-count">2</);
    expect(html).toContain(">solo<");
  });
});
