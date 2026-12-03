import { describe, expect, it } from "vitest";
import type { LibraryEntry, PersistentVolumeEntry } from "../../api";
import { boundBy, deriveBindings, liftRefusal, matchesName, toItems } from "./model";

const pv = (name: string, source: "static" | "dynamic", path = `/data/${name}`): PersistentVolumeEntry => ({
  name,
  source,
  path,
  mode: "rw",
  default: false,
  dynamic_root: false,
});

describe("toItems", () => {
  it("puts each volume in its section, sorted by name, with keys that never collide", () => {
    const items = toItems(
      [pv("zeta", "dynamic"), pv("books", "static"), pv("alpha", "dynamic")],
      [
        { name: "scratch", root_run_id: "run_2", path: "/tmp/a", mode: "rw", created_at: "" },
        { name: "scratch", root_run_id: "run_1", path: "/tmp/b", mode: "rw", created_at: "" },
      ],
    );
    expect(items.map((i) => `${i.section}:${i.name}`)).toEqual([
      "dynamic:alpha",
      "static:books",
      "dynamic:zeta",
      "ephemeral:scratch",
      "ephemeral:scratch",
    ]);
    expect(new Set(items.map((i) => i.key)).size).toBe(items.length);
  });
  it("filters on the name or the path, ignoring case", () => {
    const [it1] = toItems([pv("books", "static", "/mnt/Library")], []);
    expect(matchesName(it1!, "library")).toBe(true);
    expect(matchesName(it1!, " BOOK ")).toBe(true);
    expect(matchesName(it1!, "music")).toBe(false);
  });
});

describe("bindings", () => {
  const agent = (name: string, volumes?: unknown): LibraryEntry =>
    ({ name, source: "static-only", in_static: true, in_substrate: false, static_definition: volumes === undefined ? {} : { volumes } }) as LibraryEntry;
  it("lists, per volume, the static agents that bind it, sorted", () => {
    const b = deriveBindings([agent("writer", ["books", "default"]), agent("reader", ["books"]), agent("idle"), agent("odd", [3])]);
    expect(b).toEqual({ writer: ["books", "default"], reader: ["books"] });
    expect(boundBy(b)).toEqual({ books: ["reader", "writer"], default: ["writer"] });
  });
});

describe("liftRefusal", () => {
  it("takes the error text out of a refusal envelope, else the message", () => {
    expect(liftRefusal(new Error('422: {"code":"tool_refused","error":"volume in use"}'))).toBe("volume in use");
    expect(liftRefusal(new Error("boom"))).toBe("boom");
  });
});
