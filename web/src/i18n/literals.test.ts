// The literal-text ratchet (RFC HQ P7). Counts, per directory of web/src, the
// text a component writes into the page without the catalog: JSX text with a
// letter in it, and the title / placeholder / aria-label / alt attributes given
// a string literal. The count may only fall: a page translated in P8/P9 lowers
// its directory's number, and new English text added to the page fails here.
//
// After translating a page, write the lower counts with
//   UPDATE_LITERALS=1 npx vitest run src/i18n/literals.test.ts
// and commit literals-baseline.json. The baseline reaches zero at P9, when this
// becomes a strict check.
import { readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import path from "node:path";
import ts from "typescript";
import { describe, expect, it } from "vitest";

const SRC = path.resolve(__dirname, "..");
const BASELINE = path.join(__dirname, "literals-baseline.json");
const ATTRS = new Set(["title", "placeholder", "aria-label", "alt"]);
const LETTER = /\p{L}/u;

function sourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const p = path.join(dir, name);
    if (statSync(p).isDirectory()) out.push(...sourceFiles(p));
    else if (p.endsWith(".tsx") && !/\.test\.tsx$/.test(p)) out.push(p);
  }
  return out;
}

function isStringLiteral(e: ts.Node | undefined): boolean {
  return !!e && (ts.isStringLiteral(e) || ts.isNoSubstitutionTemplateLiteral(e)) && LETTER.test(e.text);
}

/** The literal texts one file puts on the page. */
export function literalsIn(file: string, source: string): string[] {
  const sf = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const found: string[] = [];
  const visit = (n: ts.Node) => {
    if (ts.isJsxText(n)) {
      const text = n.text.trim();
      if (LETTER.test(text)) found.push(text);
    } else if (ts.isJsxAttribute(n) && ATTRS.has(n.name.getText(sf))) {
      const init = n.initializer;
      const value = init && ts.isJsxExpression(init) ? init.expression : init;
      if (isStringLiteral(value)) found.push(`${n.name.getText(sf)}=${value!.getText(sf)}`);
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
  return found;
}

function countByDirectory(): Record<string, number> {
  const counts: Record<string, number> = {};
  for (const file of sourceFiles(SRC)) {
    const n = literalsIn(file, readFileSync(file, "utf8")).length;
    if (n === 0) continue;
    const dir = path.relative(SRC, path.dirname(file)) || ".";
    counts[dir] = (counts[dir] ?? 0) + n;
  }
  return Object.fromEntries(Object.entries(counts).sort(([a], [b]) => a.localeCompare(b)));
}

describe("literal-text ratchet", () => {
  it("TestLiterals_CountsFindJsxTextAndLabelAttributes", () => {
    const src = `const A = () => (
      <div title="Hello" aria-label={"Close"} data-x="ignored">
        Some text {name} <b>…</b> {"expression"}
        <input placeholder={\`Type\`} alt={label} />
      </div>
    );`;
    expect(literalsIn("a.tsx", src)).toEqual(['title="Hello"', 'aria-label="Close"', "Some text", "placeholder=`Type`"]);
  });

  it("TestLiterals_NoDirectoryGainsUntranslatedText", () => {
    const counts = countByDirectory();
    if (process.env.UPDATE_LITERALS) {
      writeFileSync(BASELINE, JSON.stringify(counts, null, 2) + "\n");
      return;
    }
    const baseline = JSON.parse(readFileSync(BASELINE, "utf8")) as Record<string, number>;
    const risen = Object.entries(counts)
      .filter(([dir, n]) => n > (baseline[dir] ?? 0))
      .map(([dir, n]) => `${dir}: ${baseline[dir] ?? 0} → ${n}`);
    expect(risen, "put the new text in the catalog (src/i18n), or lower the baseline after translating").toEqual([]);
  });
});
