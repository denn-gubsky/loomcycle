import type { ReactNode } from "react";

/** A BCP 47 language tag: "en", "uk", "ru", "uk-UA". */
export type Locale = string;

/** A message whose wording depends on a count, chosen by Intl.PluralRules.
 *  `other` is required because every locale has it; Ukrainian and Russian also
 *  need `one`, `few` and `many` (the catalog test checks per locale). */
export interface Plural {
  readonly zero?: string;
  readonly one?: string;
  readonly two?: string;
  readonly few?: string;
  readonly many?: string;
  readonly other: string;
}

export type Message = string | Plural;

/** A package's messages, keyed relative to its namespace ("tree.newFolder").
 *  Flat on purpose: a dotted key is greppable and types cleanly with `as const`. */
export type Catalog = { readonly [key: string]: Message };

/** A translation of an English catalog: the same keys, a string for a string and
 *  a plural object for a plural. Annotating a catalog with this makes a missing
 *  key or an extra key a compile error in the package's own typecheck. */
export type Translations<T extends Catalog> = {
  readonly [K in keyof T]: T[K] extends string ? string : Plural;
};

/** What a `locales/<lang>` entry point exports, and what a host passes in. */
export interface CatalogBundle {
  readonly namespace: string;
  readonly locale: Locale;
  readonly messages: Catalog;
}

/** Values interpolated into `{name}` placeholders. Numbers are formatted with the
 *  active locale's number format; pass a string to print one verbatim (an id, a year). */
export type Vars = Readonly<Record<string, string | number>>;

/** Values for `t.rich`: a placeholder may be any React node (a link, `<code>`). */
export type RichVars = Readonly<Record<string, ReactNode>>;

/** A host's own translator. It gets the full key ("explorer.tree.newFolder"), the
 *  variables, and the English message; returning undefined falls through to
 *  loomcycle's own resolution, so a host can translate some keys and not others. */
export type Translate = (key: string, vars: Vars | undefined, english: Message | undefined) => string | undefined;

/** The host's wording for an error it recognizes, or undefined to keep the
 *  component's own (the error's message, or the site's fallback). */
export type ErrorFormatter = (error: unknown) => string | undefined;

/** Called once per (locale, key) when a key resolves to English although the
 *  requested locale is not English — the signal of a missing translation. */
export type MissingHandler = (key: string, locale: Locale) => void;
