import { Fragment, createElement, useContext, useMemo, type ReactNode } from "react";
import { I18nContext } from "./context";
import { PLACEHOLDER, interpolate, numberFormatFor, selectForm } from "./message";
import { resolve, type I18nState } from "./resolve";
import type { Catalog, Locale, Message, RichVars, Vars } from "./types";

export type MessageKey<C extends Catalog> = Extract<keyof C, string>;

export interface TFunction<C extends Catalog> {
  /** The message for `key` in the active locale, with `{name}` placeholders filled. */
  (key: MessageKey<C>, vars?: Vars): string;
  /** Like t(), but a placeholder may be a React node (`<code>`, a link). */
  rich(key: MessageKey<C>, vars?: RichVars): ReactNode;
  /** A key the package computes at runtime (a registry field's label), with the
   *  English to use when no catalog has it. Lives beside the typed call so the
   *  common case keeps its compile-time key check. */
  dynamic(key: string, english: Message, vars?: Vars): string;
  readonly locale: Locale;
}

/** Like interpolate, but a value may be a React node. Returns a fragment of
 *  text pieces and nodes, each keyed by position. */
function interpolateRich(locale: Locale, template: string, vars: RichVars | undefined): ReactNode {
  if (!vars) return template;
  const out: ReactNode[] = [];
  let last = 0;
  for (const match of template.matchAll(PLACEHOLDER)) {
    const [whole, name] = match;
    const at = match.index ?? 0;
    if (at > last) out.push(template.slice(last, at));
    const v = Object.hasOwn(vars, name) ? vars[name] : undefined;
    if (v === undefined) out.push(whole);
    else if (typeof v === "number") out.push(numberFormatFor(locale).format(v));
    else out.push(v);
    last = at + whole.length;
  }
  if (last < template.length) out.push(template.slice(last));
  return createElement(Fragment, null, ...out.map((piece, i) => createElement(Fragment, { key: i }, piece)));
}

function plainVars(vars: RichVars | undefined): Vars | undefined {
  if (!vars) return undefined;
  const out: Record<string, string | number> = {};
  for (const [k, v] of Object.entries(vars)) if (typeof v === "string" || typeof v === "number") out[k] = v;
  return out;
}

/** Builds a t() for one namespace outside React — what useT returns, for code
 *  that has a state in hand (tests, a non-React formatter). */
export function makeT<C extends Catalog>(state: I18nState, namespace: string, english: C): TFunction<C> {
  const englishOf = (key: string): Message | undefined => (Object.hasOwn(english, key) ? english[key] : undefined);
  // The plural form follows the language the message is written in (r.locale);
  // numbers are written the way the page's locale writes them.
  const text = (key: string, eng: Message | undefined, vars?: Vars): string => {
    const full = `${namespace}.${key}`;
    const r = resolve(state, full, eng, vars);
    if (r.kind === "text") return r.text;
    if (r.kind === "missing") return full;
    return interpolate(state.locale, selectForm(r.locale, r.message, vars), vars);
  };
  const t = ((key: MessageKey<C>, vars?: Vars) => text(key, englishOf(key), vars)) as TFunction<C>;
  t.rich = (key, vars) => {
    const full = `${namespace}.${key}`;
    // The host bridge returns plain text by contract, so a rich message routed
    // through it renders without its nodes; numbers and strings still fill in.
    // Only those reach the bridge — never a React element.
    const r = resolve(state, full, englishOf(key), plainVars(vars));
    if (r.kind === "text") return r.text;
    if (r.kind === "missing") return full;
    return interpolateRich(state.locale, selectForm(r.locale, r.message, vars), vars);
  };
  t.dynamic = (key, eng, vars) => text(key, eng, vars);
  Object.defineProperty(t, "locale", { value: state.locale, enumerable: true });
  return t;
}

/** The translator for a package's namespace. `english` is the package's built-in
 *  English catalog: the fallback for every key, and the source of the key type. */
export function useT<C extends Catalog>(namespace: string, english: C): TFunction<C> {
  const state = useContext(I18nContext);
  return useMemo(() => makeT(state, namespace, english), [state, namespace, english]);
}
