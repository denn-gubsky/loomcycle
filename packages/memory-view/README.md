# @loomcycle/memory-view

Embeddable React memory browser for the loomcycle agentic runtime (RFC BV) — a themeable, standalone k/v Vector Memory console (with a fact viewer + unified semantic search).

## Localization

English is built in: a host that does nothing renders the memory browser in English. Ukrainian and Russian ship as bundles, `@loomcycle/memory-view/locales/uk` and `@loomcycle/memory-view/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { MemoryView } from "@loomcycle/memory-view";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import memoryViewUk from "@loomcycle/memory-view/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[memoryViewUk]}>
  <MemoryView connection={conn} />
</LoomcycleI18nProvider>;
```

Or give `MemoryView` the same three props directly: `locale`, `catalogs` and `overrides`.

Every key starts with `memory-view.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
