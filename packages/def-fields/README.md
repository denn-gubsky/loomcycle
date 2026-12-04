# @loomcycle/def-fields

Shareable React field-registry + folded (accordion) editor for loomcycle substrate primitives — one declarative registry drives both a grouped form and a flat folded list, with per-parameter hints.

## Localization

English is built in: a host that does nothing renders the folded field editor in English. Ukrainian and Russian ship as bundles, `@loomcycle/def-fields/locales/uk` and `@loomcycle/def-fields/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { FoldedFieldList, agentDefRegistry } from "@loomcycle/def-fields";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import defFieldsUk from "@loomcycle/def-fields/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[defFieldsUk]}>
  <FoldedFieldList registry={agentDefRegistry} value={def} onChange={setDef} />
</LoomcycleI18nProvider>;
```

Or give `FoldedFieldList` the same three props directly: `locale`, `catalogs` and `overrides`.

The bundle covers the editor's own text and every group and parameter of the built-in registries. A registry you write yourself shows its English until you translate it: `registryMessages(registry)` lists the keys it uses (`def-fields.<kind>.<field path>.label`, `.hint` and so on), and `overrides` takes the translations.

Every key starts with `def-fields.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
