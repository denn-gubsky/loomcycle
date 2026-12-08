import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

// A stylesheet left with an unclosed block does not fail the build: CSS
// nesting takes everything after it as nested rules. The packages' sheets are
// bundled after styles.css, so one missing "}" at its end prefixed every rule of
// @loomcycle/memory-view with ".account-actions" and left the Memory page
// unstyled. This holds every sheet of the app to balanced braces.

// unclosedAt walks a stylesheet's braces, skipping comments and strings, and
// says where it goes wrong: the line of a block never closed, or of a "}" with
// no block open. null when balanced.
export function unclosedAt(css: string): { line: number; problem: "unclosed" | "extra" } | null {
  const open: number[] = [];
  let line = 1;
  for (let i = 0; i < css.length; i++) {
    const c = css[i];
    if (c === "\n") line++;
    else if (c === "/" && css[i + 1] === "*") {
      const end = css.indexOf("*/", i + 2);
      const stop = end === -1 ? css.length : end + 2;
      for (let j = i; j < stop; j++) if (css[j] === "\n") line++;
      i = stop - 1;
    } else if (c === '"' || c === "'") {
      let j = i + 1;
      while (j < css.length && css[j] !== c && css[j] !== "\n") j += css[j] === "\\" ? 2 : 1;
      i = j;
    } else if (c === "{") open.push(line);
    else if (c === "}") {
      if (open.length === 0) return { line, problem: "extra" };
      open.pop();
    }
  }
  return open.length ? { line: open[open.length - 1], problem: "unclosed" } : null;
}

function sheets(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) =>
    e.isDirectory() ? sheets(join(dir, e.name)) : e.name.endsWith(".css") ? [join(dir, e.name)] : [],
  );
}

describe("stylesheets", () => {
  it("finds an unclosed block, a stray brace, and ignores braces in comments and strings", () => {
    expect(unclosedAt(".a { b: c; }\n.d {\n  e: f;\n")).toEqual({ line: 2, problem: "unclosed" });
    expect(unclosedAt(".a { b: c; }\n}\n")).toEqual({ line: 2, problem: "extra" });
    expect(unclosedAt('/* { */ .a { content: "}"; }')).toBeNull();
  });

  const root = join(__dirname, "..", "..");
  const files = [...sheets(join(root, "web", "src")), ...sheets(join(root, "packages")).filter((f) => !f.includes("node_modules") && !f.includes("/dist/"))];

  it.each(files.map((f) => [f.slice(root.length + 1), f]))("%s closes every block it opens", (_name, file) => {
    expect(unclosedAt(readFileSync(file, "utf8"))).toBeNull();
  });
});
