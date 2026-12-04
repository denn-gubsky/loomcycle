# @loomcycle/explorer

The loomcycle Document and Path explorer as a React component set.

## Images in Markdown

Chunk bodies are written by whoever can write a document, so the explorer does
not let a body make the reader's browser fetch from another host. A Markdown
image loads only when it is on the page's own origin or inline (`data:image/png`,
`jpeg`, `gif`, `webp`, `avif`; `blob:`). Any other image is rendered as a link.

Host pages should back this with a Content-Security-Policy that limits where
images may come from, for example:

```
Content-Security-Policy: img-src 'self' data: blob:
```

A host that wants remote images in documents must opt in itself: widen `img-src`
to the hosts it trusts and supply its own renderer; the explorer does not.

## Localization

English is built in: a host that does nothing renders the explorer in English. Ukrainian and Russian ship as bundles, `@loomcycle/explorer/locales/uk` and `@loomcycle/explorer/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { PathExplorer } from "@loomcycle/explorer";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import explorerUk from "@loomcycle/explorer/locales/uk";
import codeEditorUk from "@loomcycle/code-editor/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[explorerUk, codeEditorUk]}>
  <PathExplorer connection={conn} />
</LoomcycleI18nProvider>;
```

The chunk editors come from [`@loomcycle/code-editor`](https://www.npmjs.com/package/@loomcycle/code-editor), which the explorer installs, so load its bundle too or the editor toolbars stay in English. A host that fills the navigator slot with [`@loomcycle/universe`](https://www.npmjs.com/package/@loomcycle/universe) loads that package's bundle as well.

Or give `PathExplorer` and `DocumentViewer` the same three props directly: `locale`, `catalogs` and `overrides`.

Every key starts with `explorer.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
