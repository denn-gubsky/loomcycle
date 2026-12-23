/**
 * The surface tree's types (src/surface-tree.ts) against the runtime's catalog
 * and the docs' own trees.
 *
 * The runtime's rules are Go code. A Go test asks that code what it takes and
 * keeps the answers in internal/fluid/testdata/catalog_shape.json: the props,
 * gestures and bindings of each type, nodes it takes and nodes it refuses.
 * This writes them all into one TypeScript file and has the compiler check it:
 * a node the runtime takes must compile and one it refuses must not. A
 * checkout of the adapter alone has no Go tree and skips.
 */

import { afterAll, describe, expect, it } from "vitest";
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const root = (rel: string) => fileURLToPath(new URL(`../../../${rel}`, import.meta.url));
const SHAPE = root("internal/fluid/testdata/catalog_shape.json");

interface Kind {
  container?: boolean;
  bind?: boolean;
  gestures?: string[];
  from?: string[];
  props: string[];
}
interface Probe {
  why: string;
  node: unknown;
}
interface Shape {
  shared: string[];
  types: Record<string, Kind>;
  accept: Probe[];
  refuse: Probe[];
}

const dir = mkdtempSync(join(tmpdir(), "surface-tree-"));
afterAll(() => rmSync(dir, { recursive: true, force: true }));

/** Compiles one statement a line and returns the lines that do not. */
function wrong(name: string, lines: string[]): Map<number, string> {
  const file = join(dir, `${name}.ts`);
  const types = JSON.stringify(fileURLToPath(new URL("../src/surface-tree.js", import.meta.url)));
  writeFileSync(file, `import type { SurfaceNode } from ${types};\n${lines.join("\n")}\n`);
  const tsc = fileURLToPath(new URL("../node_modules/.bin/tsc", import.meta.url));
  const flags = "--noEmit --strict --target ES2022 --module ESNext --moduleResolution Bundler --pretty false".split(" ");
  const out = spawnSync(tsc, [...flags, file], { cwd: dir, encoding: "utf8" });
  const errors = new Map<number, string>();
  for (const l of (out.stdout + out.stderr).split("\n")) {
    if (!l.trim() || /^\s/.test(l)) continue; // an error's own detail
    const at = l.match(/^[^(]*\((\d+),\d+\): (.*)$/);
    if (!at || !l.slice(0, l.indexOf("(")).endsWith(`${name}.ts`)) throw new Error(`tsc: ${l}`);
    const i = Number(at[1]) - 2;
    if (!errors.has(i)) errors.set(i, at[2]!);
  }
  return errors;
}

/** The nodes in the JSON examples of a Markdown page. */
function docNodes(file: string): Probe[] {
  const found: Probe[] = [];
  const visit = (v: unknown): void => {
    if (Array.isArray(v)) v.forEach(visit);
    else if (v && typeof v === "object") {
      const o = v as Record<string, unknown>;
      if (typeof o.id === "string" && typeof o.type === "string") found.push({ why: `${file} ${o.id}`, node: o });
      else Object.values(o).forEach(visit);
    }
  };
  for (const [, text] of readFileSync(root(file), "utf8").matchAll(/```json\n([\s\S]*?)```/g)) {
    // A block may hold several values, one after the other.
    for (const json of [text!, `[${text}]`, `[${text!.replace(/\}\n\{/g, "},\n{")}]`]) {
      try {
        visit(JSON.parse(json));
        break;
      } catch {
        // Not this form.
      }
    }
  }
  return found;
}

const union = (words: string[]) => words.map((w) => JSON.stringify(w)).join(" | ") || "never";
const nodeLine = (p: Probe, i: number) => `export const n${i}: SurfaceNode = ${JSON.stringify(p.node)};`;

describe.skipIf(!existsSync(SHAPE))("the surface tree's types", () => {
  const shape = existsSync(SHAPE) ? (JSON.parse(readFileSync(SHAPE, "utf8")) as Shape) : ({} as Shape);

  it("have the catalog's types, props, gestures and bindings, and no other", () => {
    const lines = [
      `type Same<A, B> = [A] extends [B] ? ([B] extends [A] ? true : false) : false;`,
      `type Of<T> = Extract<SurfaceNode, { type: T }>;`,
      `type Keys<T, K extends string> = Of<T> extends { [k in K]?: infer V } ? keyof NonNullable<V> : never;`,
    ];
    const why = new Map<number, string>();
    const same = (what: string, got: string, want: string[]) => {
      why.set(lines.length, `${what}: want ${want.join(", ")}`);
      lines.push(`export const k${lines.length}: Same<${got}, ${union(want)}> = true;`);
    };
    same("the types", "Exclude<SurfaceNode['type'], `x-${string}`>", Object.keys(shape.types));
    for (const [type, k] of Object.entries(shape.types)) {
      const want = ["id", "type", ...shape.shared, ...k.props];
      if (k.container) want.push("children");
      if (k.bind) want.push("bind");
      if (k.gestures) want.push("on");
      if (k.from) want.push("from");
      same(`${type}'s keys`, `keyof Of<"${type}">`, want);
      if (k.gestures) same(`${type}'s gestures`, `Keys<"${type}", "on">`, k.gestures);
      if (k.from) same(`${type}'s from`, `Keys<"${type}", "from">`, k.from);
    }
    expect([...wrong("keys", lines)].map(([i, e]) => why.get(i) ?? e)).toEqual([]);
  }, 60_000);

  it("take every node the runtime takes", () => {
    expect(shape.accept.length).toBeGreaterThan(200);
    const errors = wrong("accept", shape.accept.map(nodeLine));
    expect([...errors].map(([i, e]) => `${shape.accept[i]!.why}: ${e}`)).toEqual([]);
  }, 60_000);

  it("refuse every node the runtime refuses for its shape", () => {
    expect(shape.refuse.length).toBeGreaterThan(200);
    const errors = wrong("refuse", shape.refuse.map(nodeLine));
    const taken = shape.refuse.filter((_, i) => !errors.has(i));
    expect(taken.map((p) => `${p.why}: ${JSON.stringify(p.node)}`)).toEqual([]);
  }, 60_000);

  it("take the docs' own trees", () => {
    const pages = readdirSync(root("docs/fluidui")).filter((f) => f.endsWith(".md")).map((f) => `docs/fluidui/${f}`);
    const nodes = [...pages, "internal/help/builtin/tools/Surface.md"].flatMap(docNodes);
    expect(nodes.length).toBeGreaterThan(20);
    const errors = wrong("docs", nodes.map(nodeLine));
    expect([...errors].map(([i, e]) => `${nodes[i]!.why}: ${e}`)).toEqual([]);
  }, 60_000);
});
