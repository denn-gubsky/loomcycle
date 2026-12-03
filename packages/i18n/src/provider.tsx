import { useCallback, useContext, useMemo, type ReactNode } from "react";
import { I18nContext } from "./context";
import { mergeState, type I18nState } from "./resolve";
import type { CatalogBundle, ErrorFormatter, Locale, Message, MissingHandler, Translate } from "./types";

export interface I18nProviderProps {
  /** BCP 47 tag. Unset inherits the outer provider's, and with none, "en". */
  locale?: Locale;
  /** Translation bundles the host imported, e.g. `@loomcycle/explorer/locales/uk`. */
  catalogs?: readonly CatalogBundle[];
  /** Single-string overrides by full key: `{ "explorer.tree.newFolder": "Нова папка" }`. */
  overrides?: Readonly<Record<string, Message>>;
  /** Bridge to the host's own i18n library; return undefined to fall through. */
  translate?: Translate;
  /** Called once per (locale, key) that fell back to English. */
  onMissing?: MissingHandler;
  /** The host's wording for errors it recognizes (see useErrorText). */
  formatError?: ErrorFormatter;
  children?: ReactNode;
}

/** Sets the language of every loomcycle component below it. Providers nest: an
 *  inner one inherits what it leaves unset and adds its catalogs and overrides
 *  over the outer ones. The core never reads the browser's language or the
 *  page's `<html lang>`: the host owns the language of its page. */
export function LoomcycleI18nProvider(props: I18nProviderProps) {
  const outer = useContext(I18nContext);
  const { locale, catalogs, overrides, translate, onMissing, formatError, children } = props;
  // Hosts commonly pass inline arrays/objects; rebuilding the index on every
  // render would be wasteful but correct, so memoize on identity and accept the
  // rebuild when a host does not memoize its own props.
  const state = useMemo(
    () => mergeState(outer, { locale, catalogs, overrides, translate, onMissing, formatError }),
    [outer, locale, catalogs, overrides, translate, onMissing, formatError],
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

/** The active locale, and its writing direction (always ltr for the languages
 *  loomcycle ships; kept so an rtl language can be added without an API change). */
export function useLocale(): { locale: Locale; dir: "ltr" | "rtl" } {
  const { locale } = useContext(I18nContext);
  return useMemo(() => ({ locale, dir: isRtl(locale) ? "rtl" : "ltr" }), [locale]);
}

const RTL = new Set(["ar", "fa", "he", "ur", "ps", "yi", "dv", "ku", "sd", "ug"]);
function isRtl(locale: Locale): boolean {
  return RTL.has(locale.toLowerCase().split("-")[0]);
}

function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

/** The text an error renders as: the host's wording when its formatter
 *  recognizes the error, else `fallback` (the error's message by default). */
export function useErrorText(): (e: unknown, fallback?: (e: unknown) => string) => string {
  const { formatError } = useContext(I18nContext);
  return useCallback(
    (e: unknown, fallback: (e: unknown) => string = errorMessage) => formatError?.(e) ?? fallback(e),
    [formatError],
  );
}
