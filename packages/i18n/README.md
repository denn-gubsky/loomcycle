# @loomcycle/i18n

The i18n core shared by loomcycle's embeddable React components (`@loomcycle/explorer`, `@loomcycle/library`, `@loomcycle/def-fields` and the rest). It has no dependencies besides React and is built on the browser's `Intl` API.

- English is built into every component. A host that does nothing renders exactly as before.
- A host chooses the language and loads the Ukrainian or Russian bundles it needs.
- Plurals follow CLDR rules (`one` / `few` / `many` / `other`), so "1 документ, 2 документи, 5 документів" comes out right.
- Numbers, dates, sizes, relative times and lists are formatted in the active language.
- A host that already uses i18next or react-intl can drive every string through one `translate` function.

Design: RFC HQ (Localized UI).

## For a host application

Components render English with no setup:

```tsx
<PathExplorer connection={conn} />
```

Set the language once, with the bundles of the packages you mount:

```tsx
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import explorerUk from "@loomcycle/explorer/locales/uk";
import libraryUk from "@loomcycle/library/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[explorerUk, libraryUk]}>
  <PathExplorer connection={conn} />
  <Library connection={conn} />
</LoomcycleI18nProvider>;
```

Override a single string by its full key:

```tsx
<LoomcycleI18nProvider locale="uk" catalogs={[explorerUk]} overrides={{ "explorer.tree.newFolder": "Створити папку" }}>
```

Bridge to i18next. Returning `undefined` falls through to the bundled catalogs:

```tsx
<LoomcycleI18nProvider
  locale={i18n.language}
  catalogs={[explorerUk]}
  translate={(key, { vars, locale }) => (i18n.exists(key, { lng: locale }) ? i18n.t(key, { ...vars, lng: locale }) : undefined)}
>
```

`translate` gets the full key and a request `{ vars, english, locale }`. The `locale` is the one wanted at that point of the tree, which an inner provider may change. Guard with `i18n.exists`: i18next returns the key itself for a key it lacks.

Other props:
- **`timeZone`:** the IANA zone dates are shown in. Set it when you render on the server, so the server and the browser print the same time.
- **`onMissing(key, locale)`:** reports each key that fell back to English, once per provider, after render (it may set state).
- **`formatError(error, { locale })`:** gives your own wording for runtime errors you recognize.

Inline props are fine: `catalogs={[explorerUk]}` and an inline `translate` do not rebuild anything when their contents are unchanged.

The core never reads `navigator.language` or `<html lang>`. Your application decides the language.

Providers nest. An inner one inherits what it leaves unset and adds its bundles and overrides on top. Each top-level loomcycle component also accepts `locale`, `catalogs` and `overrides` props directly. Overrides apply in every locale; a page with several languages scopes them with a nested provider.

Locale tags are matched without regard to case, and `uk_UA` is read as `uk-UA`. A regional tag falls back to its language (`uk-UA` → `uk`), then to English.

### Next.js and server components

`@loomcycle/i18n` is a client module (it is marked `"use client"`). The React-free part lives in `@loomcycle/i18n/catalog`: `defineBundle`, `formattersFor` and the types. Locale bundles import only from there, so a server component can import a bundle and pass it to a client provider.

## For a package author

```ts
// src/i18n/en.ts — the built-in English, and the source of the key type
export const en = {
  "tree.newFolder": "New folder",
  "tree.docCount": { one: "{count} document", other: "{count} documents" },
} as const;

// src/i18n/uk.ts — checked against en at compile time: a missing key, an
// extra key, or a string where English has a plural fails the typecheck
import { defineBundle } from "@loomcycle/i18n/catalog";
import { en } from "./en";
export default defineBundle(en, "explorer", "uk", {
  "tree.newFolder": "Нова папка",
  "tree.docCount": { one: "{count} документ", few: "{count} документи", many: "{count} документів", other: "{count} документа" },
});
```

```tsx
const t = useT("explorer", en);
t("tree.newFolder");
t("tree.docCount", { count });               // plural by count, count formatted in the locale
t.rich("tree.moved", { path: <code>{p}</code> });
t.dynamic(`agentdef.${key}.label`, spec.label); // a runtime key, with its English

const f = useFormat();
f.number(n); f.bytes(size); f.dateTime(ts); f.relative(ts); f.list(names);
```

How messages behave:
- **Plain text only.** A message is never parsed as HTML; values are inserted as text.
- **Numbers are formatted.** A number in `vars` uses the locale's number format. Pass a string to print one as-is, such as an id or a year.
- **Missing values stay visible.** A placeholder with no value shows as `{name}` instead of disappearing.
- **Plurals follow the message's language.** When a Ukrainian page falls back to the English text, the English form is chosen by English rules ("21 documents", not "21 document").
- **Bad input never throws.** An unknown locale tag formats as English, an unknown time zone uses the runtime's, and a date that does not parse prints as given.
- **Sizes are binary.** `bytes()` divides by 1024 and labels with Intl's kB / MB, as most file managers do.

### Tests

`@loomcycle/i18n/testing` keeps the checks out of production bundles:

- **`checkCatalog(en, uk.messages, "uk")`** checks keys, plural forms and placeholders. It also flags text left in English and warns about terms the glossary turned down.
- **`findUntranslatedText(container)`** works on a component mounted in the pseudo-locale (`locale="en-XA"` with `pseudoBundle(namespace, en)`). It reports any text that never went through a catalog. A dialog or menu rendered through a portal sits outside the container; pass `document.body` to include it.

The glossary lives in the loomcycle document store at `/loomcycle/docs/i18n-glossary` and is mirrored in `src/glossary.json`.
