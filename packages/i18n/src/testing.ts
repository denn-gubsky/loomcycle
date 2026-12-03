// @loomcycle/i18n/testing — the checks every package runs over its catalogs and
// its rendered output (RFC HQ §9). Imported only from tests.

import glossary from "./glossary.json";
import { isPlural, placeholders } from "./message";
import type { Catalog, Message } from "./types";

export interface CatalogReport {
  /** Defects that make a catalog wrong: CI fails on any. */
  errors: string[];
  /** Likely defects a reviewer should look at (a glossary term turned down). */
  warnings: string[];
}

export interface CatalogCheckOptions {
  /** Keys whose translation may equal the English text (a product name). */
  sameAsEnglish?: readonly string[];
}

// A value with no lowercase word once its placeholders are removed ("{count}",
// "—", "MCP", "URL", "{used} / {limit}") has nothing to translate and is
// legitimately identical in every language.
const nothingToTranslate = (s: string) => !/[a-z]/.test(s.replace(/\{[A-Za-z0-9_]+\}/g, ""));

function forms(m: Message): string[] {
  return isPlural(m) ? Object.values(m).filter((v): v is string => typeof v === "string") : [m];
}

/** Checks a translation against its English catalog: same keys, the same shape
 *  (plural for plural), every English placeholder present in every form, every
 *  plural category the locale needs, nothing empty, nothing left in English. */
export function checkCatalog(english: Catalog, translation: Catalog, locale: string, opts: CatalogCheckOptions = {}): CatalogReport {
  const errors: string[] = [];
  const warnings: string[] = [];
  const same = new Set(opts.sameAsEnglish ?? []);
  const needed = new Intl.PluralRules(locale).resolvedOptions().pluralCategories as string[];
  const lang = locale.toLowerCase().split("-")[0];
  // A turned-down term is a word stem ("неактуальн"), so it matches at the
  // start of a word, never inside one: "тека" (folder) is turned down, and
  // "бібліотека" (library) is the glossary's own word.
  const rejected = (
    (glossary as unknown as Record<string, { rejected?: { term: string; use: string }[] }>)[lang]?.rejected ?? []
  ).map((r) => ({ ...r, at: new RegExp(`(?:^|[^\\p{L}])${r.term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`, "u") }));

  for (const key of Object.keys(translation)) {
    // Own keys only: "constructor" is "in" every object.
    if (!Object.hasOwn(english, key)) errors.push(`${key}: not in the English catalog`);
  }
  for (const [key, en] of Object.entries(english)) {
    const tr = Object.hasOwn(translation, key) ? translation[key] : undefined;
    if (tr === undefined) {
      errors.push(`${key}: missing`);
      continue;
    }
    if (isPlural(en) !== isPlural(tr)) {
      errors.push(`${key}: English is ${isPlural(en) ? "a plural" : "a string"}, the translation is not`);
      continue;
    }
    const wanted = new Set(forms(en).flatMap(placeholders));
    if (isPlural(tr)) {
      for (const cat of needed) {
        if (!(cat in tr)) errors.push(`${key}: plural form "${cat}" missing for ${locale}`);
      }
    }
    for (const text of forms(tr)) {
      if (text.trim() === "") errors.push(`${key}: empty`);
      const have = new Set(placeholders(text));
      for (const p of wanted) if (!have.has(p)) errors.push(`${key}: placeholder {${p}} missing in "${text}"`);
      for (const p of have) if (!wanted.has(p)) errors.push(`${key}: placeholder {${p}} is not in the English message`);
      const lower = text.toLowerCase();
      for (const r of rejected) {
        if (r.at.test(lower)) warnings.push(`${key}: "${r.term}" was turned down in the glossary; use "${r.use}"`);
      }
    }
    if (!same.has(key)) {
      // Still English when every translated form is one of the English forms,
      // whichever category it sits under (a 4-form uk plural copied from a
      // 2-form English one repeats "other" under few and many).
      const enForms = new Set(forms(en));
      const trForms = forms(tr);
      if (trForms.every((t) => enForms.has(t)) && ![...enForms].every(nothingToTranslate)) {
        errors.push(`${key}: still English ("${trForms[0]}")`);
      }
    }
  }
  return { errors, warnings };
}

export interface UntranslatedOptions {
  /** Text the check ignores: data the test rendered, identifiers, product names. */
  allow?: ReadonlyArray<string | RegExp>;
}

const SKIP_TAGS = new Set(["CODE", "PRE", "KBD", "SCRIPT", "STYLE", "SAMP"]);
const ATTRS = ["title", "placeholder", "aria-label", "aria-description", "alt"];
const ASCII_WORD = /[A-Za-z]{2,}/;

function stripAllowed(s: string, allow: ReadonlyArray<string | RegExp>): string {
  let out = s;
  for (const a of allow) out = typeof a === "string" ? out.split(a).join(" ") : out.replace(new RegExp(a.source, a.flags.includes("g") ? a.flags : a.flags + "g"), " ");
  return out;
}

function skipped(el: Element | null): boolean {
  for (let e = el; e; e = e.parentElement) {
    if (SKIP_TAGS.has(e.tagName) || e.hasAttribute("data-i18n-ignore")) return true;
  }
  return false;
}

/** Finds text a component rendered without a catalog. Mount the component in
 *  the pseudo-locale (`en-XA`): every catalog string comes out accented, so any
 *  remaining plain ASCII word is a literal that was never extracted. Text inside
 *  <code>, <pre> and elements marked `data-i18n-ignore` is identifiers and data,
 *  and is skipped. Returns the offending strings (visible text, the title /
 *  placeholder / aria-label / aria-description / alt attributes, and the value
 *  of a submit or button input). A component that renders through a portal
 *  (a dialog, a menu) puts its text outside its container: pass
 *  `document.body` to check it. */
export function findUntranslatedText(root: Element, opts: UntranslatedOptions = {}): string[] {
  const allow = opts.allow ?? [];
  const found: string[] = [];
  const doc = root.ownerDocument;
  const walker = doc.createTreeWalker(root, 4 /* NodeFilter.SHOW_TEXT */);
  for (let n = walker.nextNode(); n; n = walker.nextNode()) {
    const text = n.textContent ?? "";
    if (!ASCII_WORD.test(text) || skipped(n.parentElement)) continue;
    if (ASCII_WORD.test(stripAllowed(text, allow))) found.push(text.trim());
  }
  const all = [root, ...Array.from(root.querySelectorAll("*"))];
  for (const el of all) {
    if (skipped(el)) continue;
    for (const a of ATTRS) {
      const v = el.getAttribute(a);
      if (v && ASCII_WORD.test(stripAllowed(v, allow))) found.push(`${a}="${v}"`);
    }
    // A button input's label is its value, never a text node.
    const type = el.tagName === "INPUT" ? (el.getAttribute("type") ?? "").toLowerCase() : "";
    if (type === "submit" || type === "button" || type === "reset") {
      const v = (el as HTMLInputElement).value;
      if (v && ASCII_WORD.test(stripAllowed(v, allow))) found.push(`value="${v}"`);
    }
  }
  return found;
}
