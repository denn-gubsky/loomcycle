// @loomcycle/i18n — the i18n core shared by the loomcycle React components
// (RFC HQ). A host sets the language once, with <LoomcycleI18nProvider>; each
// package resolves its own strings with useT(namespace, englishCatalog) and
// formats numbers and dates with useFormat(). English is built into every
// package, so a host that does nothing renders exactly as before.
//
// The test helpers (catalog checks, untranslated-text finder) live in the
// separate `@loomcycle/i18n/testing` entry, out of production bundles.

export { LoomcycleI18nProvider, LocaleScope, useLocale, useErrorText, useI18nState, useFormat } from "./provider";
export type { I18nProviderProps, LocaleProps } from "./provider";

export { useT, makeT } from "./useT";
export type { TFunction, MessageKey } from "./useT";

export { buildState } from "./resolve";
export type { I18nState, StateInput } from "./resolve";

export type { RichVars } from "./types";

// Everything React-free, also importable alone as `@loomcycle/i18n/catalog`.
export * from "./catalog";
