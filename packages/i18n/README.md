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
  translate={(key, vars) => (i18n.exists(key) ? i18n.t(key, vars) : undefined)}
>
```

Other props:
- **`onMissing(key, locale)`:** reports each key that fell back to English.
- **`formatError(error)`:** gives your own wording for runtime errors you recognize.

The core never reads `navigator.language` or `<html lang>`. Your application decides the language.

Providers nest. An inner one inherits what it leaves unset and adds its bundles and overrides on top. Each top-level loomcycle component also accepts `locale`, `catalogs` and `overrides` props directly.

## For a package author

```ts
// src/i18n/en.ts — the built-in English, and the source of the key type
export const en = {
  "tree.newFolder": "New folder",
  "tree.docCount": { one: "{count} document", other: "{count} documents" },
} as const;

// src/i18n/uk.ts — checked against en at compile time
import { defineBundle } from "@loomcycle/i18n";
import type { en } from "./en";
export default defineBundle<typeof en>("explorer", "uk", {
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

### Tests

`@loomcycle/i18n/testing` keeps the checks out of production bundles:

- **`checkCatalog(en, uk.messages, "uk")`** checks keys, plural forms and placeholders. It also flags text left in English and warns about terms the glossary turned down.
- **`findUntranslatedText(container)`** works on a component mounted in the pseudo-locale (`locale="en-XA"` with `pseudoBundle(namespace, en)`). It reports any text that never went through a catalog.

The glossary lives in the loomcycle document store at `/loomcycle/docs/i18n-glossary` and is mirrored in `src/glossary.json`.
