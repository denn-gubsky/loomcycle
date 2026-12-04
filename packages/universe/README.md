# @loomcycle/universe

Embeddable 3D star-map navigator for loomcycle documents (RFC FQ) — documents as constellations of chunk stars, grouped by Path directories into formations, with selection, typed links, search and level of detail. Mounts standalone or as the @loomcycle/explorer navigator.

## Localization

English is built in: a host that does nothing renders the star map in English. Ukrainian and Russian ship as bundles, `@loomcycle/universe/locales/uk` and `@loomcycle/universe/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { UniverseNavigator } from "@loomcycle/universe";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import universeUk from "@loomcycle/universe/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[universeUk]}>
  <UniverseNavigator connection={conn} scope="user" />
</LoomcycleI18nProvider>;
```

Or give `UniverseNavigator` the same three props directly: `locale`, `catalogs` and `overrides`.

Mounted as the `@loomcycle/explorer` navigator, the star map is still this package: load its bundle beside the explorer's. `UniverseView` takes the same props.

Every key starts with `universe.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
