import type { CatalogBundle, ErrorFormatter, Locale, Message, MissingHandler, Translate, Vars } from "./types";

/** Everything a component needs to resolve a key, as one immutable value held in
 *  React context. Built once per provider render that changes its inputs. */
export interface I18nState {
  readonly locale: Locale;
  /** locale (lower-cased) → full key ("explorer.tree.newFolder") → message. */
  readonly index: ReadonlyMap<string, ReadonlyMap<string, Message>>;
  readonly overrides: Readonly<Record<string, Message>>;
  readonly translate?: Translate;
  readonly onMissing?: MissingHandler;
  readonly formatError?: ErrorFormatter;
  /** The bundles the index was built from, so a nested provider can add to them. */
  readonly catalogs: readonly CatalogBundle[];
  /** (locale, key) pairs already reported to onMissing. Shared by the state's
   *  readers so a key rendered in a list reports once, not once per row. */
  readonly reported: Set<string>;
}

export interface StateInput {
  locale?: Locale;
  catalogs?: readonly CatalogBundle[];
  overrides?: Readonly<Record<string, Message>>;
  translate?: Translate;
  onMissing?: MissingHandler;
  formatError?: ErrorFormatter;
}

const norm = (locale: Locale) => locale.toLowerCase();

/** The base language of a tag: "uk-UA" → "uk". */
export function baseLanguage(locale: Locale): string {
  return norm(locale).split("-")[0];
}

export function buildState(input: StateInput): I18nState {
  const catalogs = input.catalogs ?? [];
  const index = new Map<string, Map<string, Message>>();
  // Later bundles win: a nested provider's bundles come after its parent's, and a
  // host's own bundle listed last can replace one of ours wholesale.
  for (const b of catalogs) {
    const loc = norm(b.locale);
    let m = index.get(loc);
    if (!m) {
      m = new Map();
      index.set(loc, m);
    }
    for (const [k, v] of Object.entries(b.messages)) m.set(`${b.namespace}.${k}`, v);
  }
  return {
    locale: input.locale ?? "en",
    index,
    overrides: input.overrides ?? {},
    translate: input.translate,
    onMissing: input.onMissing,
    formatError: input.formatError,
    catalogs,
    reported: new Set(),
  };
}

/** A nested provider inherits what it does not set: the locale, the bridge and
 *  the handlers from the outer one; catalogs and overrides are merged, inner
 *  winning. This is what lets a single component take `locale` as a prop inside
 *  a host's provider. */
export function mergeState(outer: I18nState, inner: StateInput): I18nState {
  return buildState({
    locale: inner.locale ?? outer.locale,
    catalogs: inner.catalogs ? [...outer.catalogs, ...inner.catalogs] : outer.catalogs,
    overrides: inner.overrides ? { ...outer.overrides, ...inner.overrides } : outer.overrides,
    translate: inner.translate ?? outer.translate,
    onMissing: inner.onMissing ?? outer.onMissing,
    formatError: inner.formatError ?? outer.formatError,
  });
}

export const DEFAULT_STATE: I18nState = buildState({});

export type Resolved =
  | { kind: "text"; text: string } // the host bridge answered: final text
  | { kind: "message"; message: Message } // a message still to pluralize and interpolate
  | { kind: "missing" }; // nothing, not even English: the caller shows the key

/** Resolution order for one key: the host's translate → overrides → the catalog
 *  for the exact locale → the catalog for its base language → the package's
 *  built-in English. Falling past the requested locale to English reports the
 *  key to onMissing (once), unless the requested locale is English itself. */
export function resolve(state: I18nState, fullKey: string, english: Message | undefined, vars?: Vars): Resolved {
  if (state.translate) {
    const t = state.translate(fullKey, vars, english);
    if (typeof t === "string") return { kind: "text", text: t };
  }
  const o = state.overrides[fullKey];
  if (o !== undefined) return { kind: "message", message: o };
  const exact = norm(state.locale);
  const fromExact = state.index.get(exact)?.get(fullKey);
  if (fromExact !== undefined) return { kind: "message", message: fromExact };
  const base = baseLanguage(state.locale);
  if (base !== exact) {
    const fromBase = state.index.get(base)?.get(fullKey);
    if (fromBase !== undefined) return { kind: "message", message: fromBase };
  }
  if (base !== "en" && state.onMissing) {
    const mark = `${exact}\u0000${fullKey}`;
    if (!state.reported.has(mark)) {
      state.reported.add(mark);
      state.onMissing(fullKey, state.locale);
    }
  }
  return english === undefined ? { kind: "missing" } : { kind: "message", message: english };
}
