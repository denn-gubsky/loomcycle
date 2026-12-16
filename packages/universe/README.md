# @loomcycle/universe

Embeddable 3D star-map navigator for loomcycle documents (RFC FQ) — documents as constellations of chunk stars, grouped by Path directories into formations, with selection, typed links, search and level of detail. Mounts standalone or as the @loomcycle/explorer navigator.

## Lens maps, groups and the lasso

Three optional props serve a page that studies the documents in one lens of the tenant ontology (the Web UI's Taxonomy studio). Without them the map behaves as before.

```tsx
<UniverseNavigator
  connection={conn}
  scope="tenant"
  lens="topics"
  colourBy={{ [documentId]: "cluster-3" }}
  groupColours={{ "cluster-3": "#e5484d" }}
  onLasso={(documentIds) => console.log(documentIds)}
/>
```

- `lens` asks `Document op=graph_snapshot` for that lens's map of the documents (tenant scope only). The map opens in the meaning view, each document at its place in the lens, and the toolbar names the lens. A lens never fitted yet shows the runtime's note; an unusable one shows the runtime's reason. Changing it reloads the map.
- `colourBy` maps a document id to a group key. Each group gets its colour from `groupColours`, or a stable colour by key (`groupHex(key)` gives the same colour for a legend). A document in no group is dimmed. Changing it recolours the map without reloading it.
- `onLasso` adds a lasso button. Armed, the next drag over the map draws a shape; the stars drawn inside it are selected and `onLasso` gets their documents' ids, each once. Esc disarms it.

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
