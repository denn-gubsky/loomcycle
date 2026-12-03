import { useCallback, useContext, useMemo, useRef, type ReactNode } from "react";
import { I18nContext } from "./context";
import { formattersFor, type Formatters } from "./format";
import { mergeState, type I18nState } from "./resolve";
import type { CatalogBundle, ErrorFormatter, Locale, Message, MissingHandler, Translate } from "./types";

export interface I18nProviderProps {
  /** BCP 47 tag. Unset inherits the outer provider's, and with none, "en". */
  locale?: Locale;
  /** IANA time zone for dates ("Europe/Kyiv"). Unset inherits, and with none
   *  uses the runtime's zone. A server-rendered host sets it so the server and
   *  the browser print the same time. */
  timeZone?: string;
  /** Translation bundles the host imported, e.g. `@loomcycle/explorer/locales/uk`. */
  catalogs?: readonly CatalogBundle[];
  /** Single-string overrides by full key: `{ "explorer.tree.newFolder": "Нова папка" }`. */
  overrides?: Readonly<Record<string, Message>>;
  /** Bridge to the host's own i18n library; return undefined to fall through.
   *  Read when a component renders: when what it returns changes without a
   *  `locale` change, re-render the tree (with i18next, change `locale` with it). */
  translate?: Translate;
  /** Called once per (locale, key) that fell back to English, after render. */
  onMissing?: MissingHandler;
  /** The host's wording for errors it recognizes (see useErrorText). */
  formatError?: ErrorFormatter;
  children?: ReactNode;
}

function sameArray<T>(a: readonly T[] | undefined, b: readonly T[] | undefined): boolean {
  if (a === b) return true;
  if (!a || !b || a.length !== b.length) return false;
  return a.every((x, i) => x === b[i]);
}

function sameRecord(
  a: Readonly<Record<string, Message>> | undefined,
  b: Readonly<Record<string, Message>> | undefined,
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  const ka = Object.keys(a);
  if (ka.length !== Object.keys(b).length) return false;
  return ka.every((k) => Object.hasOwn(b, k) && a[k] === b[k]);
}

/** The value from the last render while it is shallow-equal to this one, so an
 *  inline `catalogs={[uk]}` does not rebuild the index on every render. */
function useStable<T>(value: T, same: (a: T, b: T) => boolean): T {
  const ref = useRef(value);
  if (!same(ref.current, value)) ref.current = value;
  return ref.current;
}

/** A function that always calls the latest `fn`, with an identity that changes
 *  only when `fn` appears or disappears — so an inline arrow does not
 *  invalidate the context on every render. */
function useLatest<A extends unknown[], R>(fn: ((...args: A) => R) | undefined): ((...args: A) => R) | undefined {
  const ref = useRef(fn);
  ref.current = fn;
  const present = fn !== undefined;
  return useMemo(
    () => (present ? (...args: A) => (ref.current as (...args: A) => R)(...args) : undefined),
    [present],
  );
}

/** Sets the language of every loomcycle component below it. Providers nest: an
 *  inner one inherits what it leaves unset and adds its catalogs and overrides
 *  over the outer ones. The core never reads the browser's language or the
 *  page's `<html lang>`: the host owns the language of its page. */
export function LoomcycleI18nProvider(props: I18nProviderProps) {
  const outer = useContext(I18nContext);
  const { locale, timeZone, children } = props;
  const catalogs = useStable(props.catalogs, sameArray);
  const overrides = useStable(props.overrides, sameRecord);
  const translate = useLatest(props.translate);
  const onMissing = useLatest(props.onMissing);
  const formatError = useLatest(props.formatError);
  // Owned here, not by the state: a re-render that rebuilds the state must not
  // report the same missing key again.
  const reported = useRef<Set<string>>(new Set()).current;
  const state = useMemo(
    () => mergeState(outer, { locale, timeZone, catalogs, overrides, translate, onMissing, formatError }, reported),
    [outer, locale, timeZone, catalogs, overrides, translate, onMissing, formatError, reported],
  );
  return <I18nContext.Provider value={state}>{children}</I18nContext.Provider>;
}

/** The props a top-level component accepts to set its own language without a
 *  provider. A package adds these to its root component's props and wraps its
 *  body in `<LocaleScope>`. */
export type LocaleProps = Pick<I18nProviderProps, "locale" | "catalogs" | "overrides">;

/** Wraps `children` in a provider only when the component was given locale
 *  props, so a component without them adds nothing to the tree. */
export function LocaleScope({ locale, catalogs, overrides, children }: LocaleProps & { children?: ReactNode }) {
  if (locale === undefined && catalogs === undefined && overrides === undefined) return <>{children}</>;
  return (
    <LoomcycleI18nProvider locale={locale} catalogs={catalogs} overrides={overrides}>
      {children}
    </LoomcycleI18nProvider>
  );
}

export function useI18nState(): I18nState {
  return useContext(I18nContext);
}

/** Formatters bound to the active locale and time zone. */
export function useFormat(): Formatters {
  const { locale, timeZone } = useContext(I18nContext);
  return useMemo(() => formattersFor(locale, timeZone), [locale, timeZone]);
}

/** The active locale, and its writing direction (always ltr for the languages
 *  loomcycle ships; kept so an rtl language can be added without an API change). */
export function useLocale(): { locale: Locale; dir: "ltr" | "rtl" } {
  const { locale } = useContext(I18nContext);
  return useMemo(() => ({ locale, dir: isRtl(locale) ? "rtl" : "ltr" }), [locale]);
}

const RTL = new Set(["ar", "fa", "he", "ur", "ps", "yi", "dv", "ku", "sd", "ug"]);
function isRtl(locale: Locale): boolean {
  return RTL.has(locale.trim().replace(/_/g, "-").toLowerCase().split("-")[0]);
}

function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

/** The text an error renders as: the host's wording when its formatter
 *  recognizes the error, else `fallback` (the error's message by default). */
export function useErrorText(): (e: unknown, fallback?: (e: unknown) => string) => string {
  const { formatError, locale } = useContext(I18nContext);
  return useCallback(
    (e: unknown, fallback: (e: unknown) => string = errorMessage) => formatError?.(e, { locale }) ?? fallback(e),
    [formatError, locale],
  );
}
