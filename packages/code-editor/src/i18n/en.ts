import type { Catalog } from "@loomcycle/i18n/catalog";

// The package's own English (RFC HQ). Keys are stable and component-first.
// Namespace: "code-editor", so a full key reads "code-editor.<key>".
export const NAMESPACE = "code-editor";

export const en = {
  // CodeEditor: shown when CodeMirror could not load.
  "editor.loadFailed": "The editor could not load; this is plain text editing.",

  // StructuredEditor: the toolbar and the problem line under the editor.
  "structured.format": "Format",
  "structured.wrap": "wrap",
  "structured.yamlNote": "Saved as JSON: YAML comments are not kept.",
  "structured.problem": "line {line}, column {column}: {message}",
  "structured.problemRefused": "Fix this before switching format — line {line}, column {column}: {message}",

  // structured.ts: why a text does not parse (our own rules; a syntax error's
  // wording comes from the JSON engine or the YAML parser and is not ours).
  "parse.rootObject": "The root must be an object.",
  "parse.rootMapping": "The root must be a mapping (key: value lines).",
  "parse.duplicateKey": "Duplicate key.",
  "parse.alias": "Aliases (*name) are not allowed; write the value out.",
  "parse.anchor": "Anchors (&name) are not allowed.",
  "parse.tag": "Tags ({tag}) are not allowed.",
  "parse.nonFinite": "Infinity and NaN are not JSON numbers.",

  // CodeMirror's own UI text, fed to its phrase table (EditorState.phrases).
  // Each English is CodeMirror's phrase exactly, so English output is
  // unchanged; "$" is CodeMirror's placeholder and stays as written.
  // @codemirror/search: the search panel and its announcements.
  "cm.find": "Find",
  "cm.replaceField": "Replace",
  "cm.next": "next",
  "cm.previous": "previous",
  "cm.all": "all",
  "cm.matchCase": "match case",
  "cm.regexp": "regexp",
  "cm.byWord": "by word",
  "cm.replace": "replace",
  "cm.replaceAll": "replace all",
  "cm.close": "close",
  "cm.goToLine": "Go to line",
  "cm.go": "go",
  "cm.currentMatch": "current match",
  "cm.onLine": "on line",
  "cm.replacedMatches": "replaced $ matches",
  "cm.replacedMatchOnLine": "replaced match on line $",
  // @codemirror/lint: the diagnostics panel.
  "cm.diagnostics": "Diagnostics",
  "cm.noDiagnostics": "No diagnostics",
  // @codemirror/language: folding.
  "cm.foldedCode": "folded code",
  "cm.unfold": "unfold",
  "cm.foldLine": "Fold line",
  "cm.unfoldLine": "Unfold line",
  "cm.foldedLines": "Folded lines",
  "cm.unfoldedLines": "Unfolded lines",
  "cm.to": "to",
  // @codemirror/view, @codemirror/commands, @codemirror/autocomplete.
  "cm.controlCharacter": "Control character",
  "cm.selectionDeleted": "Selection deleted",
  "cm.completions": "Completions",
} as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
