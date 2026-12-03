import { Fragment, createElement, type ReactNode } from "react";
import type { Locale, Message, Plural, RichVars, Vars } from "./types";

// Intl objects are not free to build; a page renders the same few locales
// thousands of times. Cache by locale (the options here are fixed).
const pluralRules = new Map<Locale, Intl.PluralRules>();
const integerFormats = new Map<Locale, Intl.NumberFormat>();

function rulesFor(locale: Locale): Intl.PluralRules {
  let r = pluralRules.get(locale);
  if (!r) {
    r = new Intl.PluralRules(safeLocale(locale));
    pluralRules.set(locale, r);
  }
  return r;
}

function numberFormatFor(locale: Locale): Intl.NumberFormat {
  let f = integerFormats.get(locale);
  if (!f) {
    f = new Intl.NumberFormat(safeLocale(locale), { maximumFractionDigits: 20 });
    integerFormats.set(locale, f);
  }
  return f;
}

/** The tag Intl gets. A tag Intl rejects (a typo, an invented private-use tag)
 *  must not crash the page, so it degrades to English formatting. */
export function safeLocale(locale: Locale): string {
  try {
    return Intl.getCanonicalLocales(locale)[0] ?? "en";
  } catch {
    return "en";
  }
}

export function isPlural(m: Message): m is Plural {
  return typeof m === "object" && m !== null;
}

/** Picks a plural form by the `count` variable. A form the message lacks falls
 *  back to `other`, so a two-form English message still works in any locale. */
export function selectForm(locale: Locale, m: Message, vars: Vars | RichVars | undefined): string {
  if (!isPlural(m)) return m;
  const count = vars?.count;
  if (typeof count !== "number") return m.other;
  const category = rulesFor(locale).select(count) as keyof Plural;
  return m[category] ?? m.other;
}

const PLACEHOLDER = /\{([A-Za-z0-9_]+)\}/g;

/** Replaces `{name}` with its value as TEXT. A message is never parsed as HTML,
 *  so a translation cannot inject markup and a value cannot either. A
 *  placeholder with no value is left visible rather than silently dropped. */
export function interpolate(locale: Locale, template: string, vars: Vars | undefined): string {
  if (!vars) return template;
  return template.replace(PLACEHOLDER, (whole, name: string) => {
    const v = vars[name];
    if (v === undefined) return whole;
    return typeof v === "number" ? numberFormatFor(locale).format(v) : v;
  });
}

/** Like interpolate, but a value may be a React node. Returns a fragment of
 *  text pieces and nodes, each keyed by position. */
export function interpolateRich(locale: Locale, template: string, vars: RichVars | undefined): ReactNode {
  if (!vars) return template;
  const out: ReactNode[] = [];
  let last = 0;
  for (const match of template.matchAll(PLACEHOLDER)) {
    const [whole, name] = match;
    const at = match.index ?? 0;
    if (at > last) out.push(template.slice(last, at));
    const v = vars[name];
    if (v === undefined) out.push(whole);
    else if (typeof v === "number") out.push(numberFormatFor(locale).format(v));
    else out.push(v);
    last = at + whole.length;
  }
  if (last < template.length) out.push(template.slice(last));
  return createElement(Fragment, null, ...out.map((piece, i) => createElement(Fragment, { key: i }, piece)));
}

/** The placeholder names a template uses, for the catalog checks. */
export function placeholders(template: string): string[] {
  return [...template.matchAll(PLACEHOLDER)].map((m) => m[1]);
}
