// @loomcycle/code-editor (RFC FW) — one structured-text editor for loomcycle
// surfaces. Import the styles once: `import "@loomcycle/code-editor/styles.css"`.

export { CodeEditor } from "./CodeEditor";
export type { CodeEditorHandle, CodeEditorLocale, CodeEditorProps, EditorDiagnostic, EditorLanguage } from "./CodeEditor";
export { StructuredEditor } from "./StructuredEditor";
export type { PathDiagnostic, StructuredEditorHandle, StructuredEditorProps } from "./StructuredEditor";
export { applyEdit, applyExternal, initState, switchFormat } from "./structuredModel";
export type { StructuredState } from "./structuredModel";
export { formatValue, locate, parseJson, parseText, parseYaml, pathAt, positionAt, toJson, toYaml } from "./structured";
export type { Format, JsonObject, JsonPath, ParseError, ParseMessageKey, ParseResult, TextPosition } from "./structured";

// Localization (RFC HQ). The bundles are subpath exports —
// `@loomcycle/code-editor/locales/uk`, `…/ru` — and both editors take `locale`,
// `catalogs` and `overrides`, or inherit them from a LoomcycleI18nProvider.
// CodeMirror's own text (search, diagnostics, folding) is under `cm.*`. The
// English and namespace are exported for a host that writes its own bundle.
export { en as codeEditorEnglish, NAMESPACE as CODE_EDITOR_NAMESPACE } from "./i18n/en";
