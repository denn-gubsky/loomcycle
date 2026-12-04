# @loomcycle/code-editor

Shared structured-text editor for loomcycle surfaces (RFC FW): CodeMirror 6 with syntax highlighting, soft wrap, folding, search and lint marks, plus a JSON | YAML switch over a JSON value and pure helpers to convert, parse with positions, and locate JSON paths in either format.

## Localization

English is built in: a host that does nothing renders the editor in English. Ukrainian and Russian ship as bundles, `@loomcycle/code-editor/locales/uk` and `@loomcycle/code-editor/locales/ru`. Load one into a `LoomcycleI18nProvider` from [`@loomcycle/i18n`](https://www.npmjs.com/package/@loomcycle/i18n):

```tsx
import { CodeEditor } from "@loomcycle/code-editor";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import codeEditorUk from "@loomcycle/code-editor/locales/uk";

<LoomcycleI18nProvider locale="uk" catalogs={[codeEditorUk]}>
  <CodeEditor value={text} onChange={setText} />
</LoomcycleI18nProvider>;
```

Or give `CodeEditor` the same three props directly: `locale`, `catalogs` and `overrides`.

The bundle also covers CodeMirror's own text: the search panel, the lint panel and the fold markers. `StructuredEditor` takes the same props. Parse errors keep their English `message` and carry a `messageKey` and `messageVars` for a host that shows them in its own language.

Every key starts with `code-editor.`. Override one string by its full key with `overrides`; a host on i18next or react-intl can drive every string through the provider's `translate` prop. The `@loomcycle/i18n` README has the details.
