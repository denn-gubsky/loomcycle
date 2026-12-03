// @loomcycle/i18n — the i18n core shared by the loomcycle React components
// (RFC HQ). A host sets the language once, with <LoomcycleI18nProvider>; each
// package resolves its own strings with useT(namespace, englishCatalog) and
// formats numbers and dates with useFormat(). English is built into every
// package, so a host that does nothing renders exactly as before.
//
// The test helpers (catalog checks, untranslated-text finder) live in the
// separate `@loomcycle/i18n/testing` entry, out of production bundles.

import type { Catalog, CatalogBundle, Translations } from "./types";

export { LoomcycleI18nProvider, LocaleScope, useLocale, useErrorText, useI18nState } from "./provider";
export type { I18nProviderProps, LocaleProps } from "./provider";

export { useT, makeT } from "./useT";
export type { TFunction, MessageKey } from "./useT";

export { useFormat, formattersFor } from "./format";
export type { Formatters, DateInput, DateStyle } from "./format";

export { pseudoBundle, pseudoLocalize, PSEUDO_LOCALE } from "./pseudo";

export { buildState } from "./resolve";
export type { I18nState, StateInput } from "./resolve";

export type {
  Locale,
  Plural,
  Message,
  Catalog,
  Translations,
  CatalogBundle,
  Vars,
  RichVars,
  Translate,
  ErrorFormatter,
  MissingHandler,
} from "./types";

/** Builds a `locales/<lang>` entry point's export, checked against the
 *  package's English catalog: `defineBundle<typeof en>("explorer", "uk", {...})`.
 *  A missing key, an extra key, or a string where English has a plural fails the
 *  package's typecheck. */
export function defineBundle<C extends Catalog>(namespace: string, locale: string, messages: Translations<C>): CatalogBundle {
  return { namespace, locale, messages: messages as Catalog };
}
