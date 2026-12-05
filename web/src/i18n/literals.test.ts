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

// A literal that is an identifier, not text (a config key, a wire value shown
// as code, an example URL), is marked where it stands, with the reason:
//   {/* i18n-allow: config key */}max_fires        (JSX text: the child before it)
//   <input /* i18n-allow: example URL */ placeholder="https://…" />
// so the exemption is reviewed with the line, and moves or goes with it.
const ALLOW = /i18n-allow:\s*[\p{L}\p{N}]/u;

/** Whether the JSX child just before this text is an {/* i18n-allow: … *\/}. */
function textIsAllowed(n: ts.JsxText, sf: ts.SourceFile): boolean {
  const siblings = (n.parent as ts.JsxElement | ts.JsxFragment).children;
  const i = siblings.indexOf(n);
  const prev = i > 0 ? siblings[i - 1] : undefined;
  return !!prev && ts.isJsxExpression(prev) && !prev.expression && ALLOW.test(prev.getText(sf));
}

/** Whether a block comment directly before this attribute marks it allowed. */
function attributeIsAllowed(n: ts.JsxAttribute, sf: ts.SourceFile): boolean {
  return ALLOW.test(sf.text.slice(n.pos, n.getStart(sf)));
}

/** The literal texts one file puts on the page. */
export function literalsIn(file: string, source: string): string[] {
  const sf = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const found: string[] = [];
  const visit = (n: ts.Node) => {
    if (ts.isJsxText(n)) {
      const text = n.text.trim();
      if (LETTER.test(text) && !textIsAllowed(n, sf)) found.push(text);
    } else if (ts.isJsxAttribute(n) && ATTRS.has(n.name.getText(sf)) && !attributeIsAllowed(n, sf)) {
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

  it("TestLiterals_MarkedIdentifiersAreNotCounted", () => {
    const src = `const A = () => (
      <div>
        <code>{/* i18n-allow: config key */}max_fires</code>
        <span>{/* a plain comment */}Counted</span>
        <span>{/* i18n-allow: product name */}loomcycle</span> Also counted
        <input /* i18n-allow: example URL */ placeholder="https://example.com/mcp" title="Counted title" />
        <input
          // i18n-allow: env var
          placeholder="ENV_NAME"
        />
        <input /* i18n-allow: */ alt="Empty reason counts" />
      </div>
    );`;
    expect(literalsIn("a.tsx", src)).toEqual(["Counted", "Also counted", 'title="Counted title"', 'alt="Empty reason counts"']);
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
