import { isPlural } from "./message";
import type { Catalog, CatalogBundle, Message, Plural } from "./types";

/** The pseudo-locale: English rewritten with look-alike accented letters,
 *  lengthened and bracketed — "[Ńéŵ ƒöļðéŕ ·······]". Two uses: a render test in
 *  it finds text that never went through a catalog (that text is still plain
 *  ASCII), and a person looking at it sees where longer Ukrainian or Russian
 *  text would overflow. */
export const PSEUDO_LOCALE = "en-XA";

const MAP: Record<string, string> = {
  a: "á", b: "ƀ", c: "ç", d: "ð", e: "é", f: "ƒ", g: "ĝ", h: "ĥ", i: "í", j: "ĵ", k: "ķ", l: "ļ", m: "ɱ",
  n: "ñ", o: "ö", p: "þ", q: "ǫ", r: "ŕ", s: "š", t: "ţ", u: "ú", v: "ṽ", w: "ŵ", x: "ẋ", y: "ý", z: "ž",
  A: "Á", B: "Ɓ", C: "Ç", D: "Ð", E: "É", F: "Ƒ", G: "Ĝ", H: "Ĥ", I: "Í", J: "Ĵ", K: "Ķ", L: "Ļ", M: "Ṁ",
  N: "Ń", O: "Ö", P: "Þ", Q: "Ǫ", R: "Ŕ", S: "Š", T: "Ţ", U: "Ú", V: "Ṽ", W: "Ŵ", X: "Ẋ", Y: "Ý", Z: "Ž",
};

// Ukrainian and Russian run up to ~35% longer than English.
const GROWTH = 0.35;

function pseudoText(s: string): string {
  // Placeholders keep their ASCII names so interpolation still finds them.
  const parts = s.split(/(\{[A-Za-z0-9_]+\})/);
  const body = parts.map((p, i) => (i % 2 === 1 ? p : [...p].map((ch) => MAP[ch] ?? ch).join(""))).join("");
  const pad = Math.max(1, Math.round(s.length * GROWTH));
  return `[${body} ${"·".repeat(pad)}]`;
}

function pseudoMessage(m: Message): Message {
  if (!isPlural(m)) return pseudoText(m);
  const out: Partial<Record<keyof Plural, string>> = {};
  for (const [k, v] of Object.entries(m) as [keyof Plural, string][]) out[k] = pseudoText(v);
  return out as Plural;
}

export function pseudoLocalize<C extends Catalog>(catalog: C): Catalog {
  const out: Record<string, Message> = {};
  for (const [k, v] of Object.entries(catalog)) out[k] = pseudoMessage(v);
  return out;
}

/** A pseudo-locale bundle for a package's English catalog, to pass to the
 *  provider with `locale="en-XA"`. */
export function pseudoBundle(namespace: string, english: Catalog): CatalogBundle {
  return { namespace, locale: PSEUDO_LOCALE, messages: pseudoLocalize(english) };
}
