# @loomcycle/library

Embeddable React Library component for the loomcycle agentic runtime — the Agents / Skills / MCP-Servers substrate browser (lineage, create/fork/promote/retire, Claude Code import) as a standalone, themeable package.

## Localization

English is built in: a host that does nothing renders the Library in English. Ukrainian and Russian ship as bundles, `@loomcycle/library/locales/uk` and `@loomcycle/library/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { Library } from "@loomcycle/library";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import libraryUk from "@loomcycle/library/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[libraryUk]}>
  <Library connection={conn} />
</LoomcycleI18nProvider>;
```

Or give `Library` the same three props directly: `locale`, `catalogs` and `overrides`.

The create, fork and edit forms are `@loomcycle/def-fields`. Load its bundle beside the Library's, or the forms stay in English:

```tsx
import defFieldsUk from "@loomcycle/def-fields/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[libraryUk, defFieldsUk]}>
```

Every key starts with `library.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
