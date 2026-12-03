// @loomcycle/i18n/catalog — the React-free part of the core: building locale
// bundles and the Intl formatters. A package's `locales/<lang>` entry imports
// from here, so a Next.js server component (or any code without React's client
// APIs) can import a bundle and pass it down to a client provider.

import type { Catalog, CatalogBundle, Translations } from "./types";

export { formattersFor } from "./format";
export type { Formatters, DateInput, DateStyle } from "./format";
export { pseudoBundle, pseudoLocalize, PSEUDO_LOCALE } from "./pseudo";
export type {
  Locale,
  Plural,
  Message,
  Catalog,
  Translations,
  CatalogBundle,
  Vars,
  Translate,
  TranslateRequest,
  ErrorFormatter,
  MissingHandler,
} from "./types";

/** Builds a `locales/<lang>` entry point's export, checked against the
 *  package's English catalog: `defineBundle(en, "explorer", "uk", {...})`. A
 *  missing key, an extra key, or a string where English has a plural fails the
 *  package's typecheck. */
export function defineBundle<C extends Catalog, M extends Translations<C>>(
  english: C,
  namespace: string,
  locale: string,
  messages: M & Record<Exclude<keyof M, keyof C>, never>,
): CatalogBundle {
  void english; // carries the type; the English itself is built into the package
  return { namespace, locale, messages: messages as Catalog };
}
