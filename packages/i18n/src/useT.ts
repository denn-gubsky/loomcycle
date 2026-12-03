import { useContext, useMemo, type ReactNode } from "react";
import { I18nContext } from "./context";
import { interpolate, interpolateRich, selectForm } from "./message";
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

/** Builds a t() for one namespace outside React — what useT returns, for code
 *  that has a state in hand (tests, a non-React formatter). */
export function makeT<C extends Catalog>(state: I18nState, namespace: string, english: C): TFunction<C> {
  const text = (key: string, eng: Message | undefined, vars?: Vars): string => {
    const full = `${namespace}.${key}`;
    const r = resolve(state, full, eng, vars);
    if (r.kind === "text") return r.text;
    if (r.kind === "missing") return full;
    return interpolate(state.locale, selectForm(state.locale, r.message, vars), vars);
  };
  const t = ((key: MessageKey<C>, vars?: Vars) => text(key, english[key], vars)) as TFunction<C>;
  t.rich = (key, vars) => {
    const full = `${namespace}.${key}`;
    // The host bridge returns plain text by contract, so a rich message routed
    // through it renders without its nodes; numbers and strings still fill in.
    // Only those reach the bridge — never a React element.
    const r = resolve(state, full, english[key], plainVars(vars));
    if (r.kind === "text") return r.text;
    if (r.kind === "missing") return full;
    return interpolateRich(state.locale, selectForm(state.locale, r.message, vars), vars);
  };
  t.dynamic = (key, eng, vars) => text(key, eng, vars);
  Object.defineProperty(t, "locale", { value: state.locale, enumerable: true });
  return t;
}

function plainVars(vars: RichVars | undefined): Vars | undefined {
  if (!vars) return undefined;
  const out: Record<string, string | number> = {};
  for (const [k, v] of Object.entries(vars)) if (typeof v === "string" || typeof v === "number") out[k] = v;
  return out;
}

/** The translator for a package's namespace. `english` is the package's built-in
 *  English catalog: the fallback for every key, and the source of the key type. */
export function useT<C extends Catalog>(namespace: string, english: C): TFunction<C> {
  const state = useContext(I18nContext);
  return useMemo(() => makeT(state, namespace, english), [state, namespace, english]);
}
