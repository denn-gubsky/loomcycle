# @loomcycle/loomboard

Embeddable React view layer for loomcycle Documents (RFC BT) — saved table / cards / kanban / list views over the Document store.

## Localization

English is built in: a host that does nothing renders the views in English. Ukrainian and Russian ship as bundles, `@loomcycle/loomboard/locales/uk` and `@loomcycle/loomboard/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { Loomboard } from "@loomcycle/loomboard";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import loomboardUk from "@loomcycle/loomboard/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[loomboardUk]}>
  <Loomboard connection={conn} />
</LoomcycleI18nProvider>;
```

Or give `Loomboard` the same three props directly: `locale`, `catalogs` and `overrides`.

Every key starts with `loomboard.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
