import { normalizeTag } from "./message";
import type { CatalogBundle, ErrorFormatter, Locale, Message, MissingHandler, Translate, Vars } from "./types";

/** Everything a component needs to resolve a key, as one immutable value held in
 *  React context.
 *
 *  CROSS-VERSION CONTRACT. The context is shared by every installed copy of
 *  this package with the same major version (see context.ts), so a reader from
 *  one copy may consume a state built by another copy's provider. For all 1.x:
 *  the fields below keep their names and meaning, `index` keeps its layout
 *  (normalized locale → "namespace.key" → message), and a field added later is
 *  optional and every reader tolerates its absence. Anything else is a /v2
 *  symbol and a major version. */
export interface I18nState {
  readonly locale: Locale;
  /** IANA zone the date formatters use. Unset = the runtime's own zone; a
   *  server-rendered host sets it so server and client agree on hydration. */
  readonly timeZone?: string;
  /** normalized locale → full key ("explorer.tree.newFolder") → message. */
  readonly index: ReadonlyMap<string, ReadonlyMap<string, Message>>;
  readonly overrides: Readonly<Record<string, Message>>;
  readonly translate?: Translate;
  readonly onMissing?: MissingHandler;
  readonly formatError?: ErrorFormatter;
  /** The bundles the index was built from, so a nested provider can add to them. */
  readonly catalogs: readonly CatalogBundle[];
  /** (locale, key) pairs already reported to onMissing. Owned by the provider
   *  (it survives the provider's re-renders), shared by its readers. */
  readonly reported: Set<string>;
}

export interface StateInput {
  locale?: Locale;
  timeZone?: string;
  catalogs?: readonly CatalogBundle[];
  overrides?: Readonly<Record<string, Message>>;
  translate?: Translate;
  onMissing?: MissingHandler;
  formatError?: ErrorFormatter;
}

/** The base language of a tag: "uk-UA" / "uk_UA" → "uk". */
export function baseLanguage(locale: Locale): string {
  return normalizeTag(locale).split("-")[0];
}

function indexOf(catalogs: readonly CatalogBundle[]): Map<string, Map<string, Message>> {
  const index = new Map<string, Map<string, Message>>();
  // Later bundles win: a nested provider's bundles come after its parent's, and a
  // host's own bundle listed last can replace one of ours wholesale.
  for (const b of catalogs) {
    const loc = normalizeTag(b.locale);
    let m = index.get(loc);
    if (!m) {
      m = new Map();
      index.set(loc, m);
    }
    for (const [k, v] of Object.entries(b.messages)) m.set(`${b.namespace}.${k}`, v);
  }
  return index;
}

export function buildState(input: StateInput, reported: Set<string> = new Set()): I18nState {
  const catalogs = input.catalogs ?? [];
  return {
    locale: input.locale ?? "en",
    timeZone: input.timeZone,
    index: indexOf(catalogs),
    overrides: input.overrides ?? {},
    translate: input.translate,
    onMissing: input.onMissing,
    formatError: input.formatError,
    catalogs,
    reported,
  };
}

/** A nested provider inherits what it does not set: the locale, the zone, the
 *  bridge and the handlers from the outer one; catalogs and overrides are
 *  merged, inner winning. This is what lets a single component take `locale` as
 *  a prop inside a host's provider. The outer index is reused when the inner
 *  scope adds no catalogs. */
export function mergeState(outer: I18nState, inner: StateInput, reported: Set<string> = new Set()): I18nState {
  const catalogs = inner.catalogs?.length ? [...outer.catalogs, ...inner.catalogs] : outer.catalogs;
  return {
    locale: inner.locale ?? outer.locale,
    timeZone: inner.timeZone ?? outer.timeZone,
    index: catalogs === outer.catalogs ? outer.index : indexOf(catalogs),
    overrides: inner.overrides ? { ...outer.overrides, ...inner.overrides } : outer.overrides,
    translate: inner.translate ?? outer.translate,
    onMissing: inner.onMissing ?? outer.onMissing,
    formatError: inner.formatError ?? outer.formatError,
    catalogs,
    reported,
  };
}

export const DEFAULT_STATE: I18nState = buildState({});

export type Resolved =
  | { kind: "text"; text: string } // the host bridge answered: final text
  // A message still to pluralize and interpolate, with the locale whose rules
  // apply to it: the built-in English is pluralized as English even when a
  // Ukrainian page fell back to it (in uk, 21 is "one" — "21 file" otherwise).
  | { kind: "message"; message: Message; locale: Locale }
  | { kind: "missing" }; // nothing, not even English: the caller shows the key

function report(state: I18nState, fullKey: string) {
  const onMissing = state.onMissing;
  if (!onMissing) return;
  const mark = `${normalizeTag(state.locale)}\u0000${fullKey}`;
  if (state.reported.has(mark)) return;
  state.reported.add(mark);
  // Never call host code during render: a handler that sets state (a dev panel
  // collecting missing keys) would trigger React's update-during-render error.
  const locale = state.locale;
  queueMicrotask(() => onMissing(fullKey, locale));
}

/** Resolution order for one key: the host's translate → overrides → the catalog
 *  for the exact locale → the catalog for its base language → the package's
 *  built-in English. Overrides apply in every locale: they are the host's own
 *  wording, and a host with several languages scopes them with a nested
 *  provider. Falling past the requested locale to English reports the key to
 *  onMissing (once per provider), unless the requested locale is English. */
export function resolve(state: I18nState, fullKey: string, english: Message | undefined, vars?: Vars): Resolved {
  if (state.translate) {
    const t = state.translate(fullKey, { vars, english, locale: state.locale });
    if (typeof t === "string") return { kind: "text", text: t };
  }
  if (Object.hasOwn(state.overrides, fullKey)) {
    return { kind: "message", message: state.overrides[fullKey], locale: state.locale };
  }
  const exact = normalizeTag(state.locale);
  const fromExact = state.index.get(exact)?.get(fullKey);
  if (fromExact !== undefined) return { kind: "message", message: fromExact, locale: state.locale };
  const base = baseLanguage(state.locale);
  if (base !== exact) {
    const fromBase = state.index.get(base)?.get(fullKey);
    if (fromBase !== undefined) return { kind: "message", message: fromBase, locale: base };
  }
  if (base !== "en") report(state, fullKey);
  return english === undefined ? { kind: "missing" } : { kind: "message", message: english, locale: "en" };
}
