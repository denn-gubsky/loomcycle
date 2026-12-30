/// <reference types="vitest/config" />
import { fileURLToPath } from "node:url";
import path from "node:path";
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Consume @loomcycle/library from SOURCE (not its built dist) so this Vite
// build compiles it as part of the SPA — no separate package build step in the
// embed pipeline (make build-ui just runs this build). The package emits the
// same class names as web's global styles.css, so we deliberately do NOT alias
// in the package's own styles.css (see LibraryView.tsx). The styles alias is
// kept as a defensive resolution target and MUST precede the bare-package key:
// @rollup/plugin-alias matches a string key against `id === key || id starts
// with key + "/"`, so the bare "@loomcycle/library" key would otherwise capture
// "@loomcycle/library/styles.css" and rewrite it to "<index.ts>/styles.css".
const webRoot = path.dirname(fileURLToPath(import.meta.url));
const libSrc = path.resolve(webRoot, "../packages/library/src/index.ts");
const libStyles = path.resolve(webRoot, "../packages/library/src/styles.css");
// @loomcycle/explorer (RFC AZ) — consumed from SOURCE the same way as
// @loomcycle/library. Same styles-key-first ordering rationale as above.
const explorerSrc = path.resolve(webRoot, "../packages/explorer/src/index.ts");
const explorerStyles = path.resolve(webRoot, "../packages/explorer/src/styles.css");
// @loomcycle/memory-view (RFC BV) — consumed from SOURCE the same way. UNLIKE
// library/explorer, its classes are scoped under `.loomcycle-memory-view`, so the
// web wrapper DOES import the package's styles.css (see MemoryView.tsx). Same
// styles-key-first ordering rationale as above — the "/styles.css" key MUST
// precede the bare-package key.
const memoryViewSrc = path.resolve(webRoot, "../packages/memory-view/src/index.ts");
const memoryViewStyles = path.resolve(webRoot, "../packages/memory-view/src/styles.css");
// @loomcycle/def-fields — consumed from SOURCE the same way. Like memory-view
// its classes are scoped (`.loomcycle-def-fields` / `lc-df-*`), so the web
// wrapper DOES import the package's styles.css (see LibraryView.tsx). NOTE that
// @loomcycle/library ALSO depends on it (as a peer, resolved from npm for its
// standalone build); this alias makes the SPA compile a single copy from source
// rather than bundling library's node_modules copy alongside. Same
// styles-key-first ordering rationale as above.
const defFieldsSrc = path.resolve(webRoot, "../packages/def-fields/src/index.ts");
const defFieldsStyles = path.resolve(webRoot, "../packages/def-fields/src/styles.css");
// @loomcycle/universe (RFC FQ) — the star-map navigator, consumed from SOURCE
// the same way and loaded lazily (PathTreeView), so three.js lands in its own
// chunk fetched only when a reader flips the explorer to `stars`. Its classes
// are scoped (`.loomcycle-universe`), so the lazy wrapper imports its styles.
// three / camera-controls resolve from packages/universe/node_modules.
const universeSrc = path.resolve(webRoot, "../packages/universe/src/index.ts");
const universeStyles = path.resolve(webRoot, "../packages/universe/src/styles.css");
// @loomcycle/code-editor (RFC FW) — the shared JSON/YAML editor, consumed from
// SOURCE the same way. CodeMirror is imported lazily inside it, so it lands in
// its own chunk fetched only where an editor mounts; the @codemirror modules
// and yaml resolve from packages/code-editor/node_modules — one copy, which
// matters: two copies of @codemirror/state break the editor. Scoped classes
// (`.loomcycle-code-editor`), so the pages that use it import its styles.
const codeEditorSrc = path.resolve(webRoot, "../packages/code-editor/src/index.ts");
const codeEditorStyles = path.resolve(webRoot, "../packages/code-editor/src/styles.css");
// @loomcycle/i18n (RFC HQ) — the i18n core the packages above import. From
// SOURCE like them, so the SPA and every package share one copy, hence one
// React context. It has no dependency besides React (deduped below). The
// subpath keys MUST precede the bare key: a Vite alias matches by prefix, so
// "@loomcycle/i18n" first would turn "@loomcycle/i18n/catalog" into
// ".../index.ts/catalog".
// Each package's `locales/<lang>` bundle, from SOURCE like the package (the
// language menu loads them, src/i18n/bundles.ts). The key is a
// prefix, so "@loomcycle/explorer/locales/uk" lands on src/locales/uk.ts; it
// MUST precede the bare-package key for the reason given above.
const pkgLocales = (name: string) => path.resolve(webRoot, `../packages/${name}/src/locales`);
const i18nSrc = path.resolve(webRoot, "../packages/i18n/src/index.ts");
const i18nCatalog = path.resolve(webRoot, "../packages/i18n/src/catalog.ts");
const i18nTesting = path.resolve(webRoot, "../packages/i18n/src/testing.ts");

// loomcycle UI build configuration.
//
// Output: `dist/` — embedded into the Go binary at build time via
// `internal/api/http/ui.go` (go:embed). The binary serves the SPA at
// `/ui` and the static assets under `/ui/assets/*`.
//
// Dev server: `npm run dev` runs at http://localhost:5173 with the
// proxy below forwarding /v1 calls to the loomcycle binary on
// http://localhost:8787 (the default LOOMCYCLE_LISTEN_ADDR). The
// production build embeds, so this proxy only matters during
// development.
export default defineConfig({
  plugins: [react()],
  base: "/ui/",
  resolve: {
    // Order matters: the more-specific "/styles.css" key must come first (see
    // the note above the libSrc/libStyles definitions).
    alias: {
      "@loomcycle/library/styles.css": libStyles,
      "@loomcycle/library/locales": pkgLocales("library"),
      "@loomcycle/library": libSrc,
      "@loomcycle/explorer/styles.css": explorerStyles,
      "@loomcycle/explorer/locales": pkgLocales("explorer"),
      "@loomcycle/explorer": explorerSrc,
      "@loomcycle/memory-view/styles.css": memoryViewStyles,
      "@loomcycle/memory-view/locales": pkgLocales("memory-view"),
      "@loomcycle/memory-view": memoryViewSrc,
      "@loomcycle/def-fields/styles.css": defFieldsStyles,
      "@loomcycle/def-fields/locales": pkgLocales("def-fields"),
      "@loomcycle/def-fields": defFieldsSrc,
      "@loomcycle/universe/styles.css": universeStyles,
      "@loomcycle/universe/locales": pkgLocales("universe"),
      "@loomcycle/universe": universeSrc,
      "@loomcycle/code-editor/styles.css": codeEditorStyles,
      "@loomcycle/code-editor/locales": pkgLocales("code-editor"),
      "@loomcycle/code-editor": codeEditorSrc,
      "@loomcycle/i18n/catalog": i18nCatalog,
      "@loomcycle/i18n/testing": i18nTesting,
      "@loomcycle/i18n": i18nSrc,
    },
    // We consume @loomcycle/library from SOURCE, which imports `react` /
    // `react-dom` (and the JSX runtime). Because the package has its OWN
    // node_modules (for its standalone build), Vite would otherwise resolve
    // those bare imports to packages/library/node_modules — a SECOND React
    // copy, whose hooks dispatcher is null in web's render tree
    // ("Cannot read properties of null (reading 'useMemo')"). dedupe forces a
    // single copy from web/node_modules. (@loomcycle/client too, for good
    // measure — a duplicate is wasteful even if not fatal.)
    // mermaid / react-markdown / remark-gfm: the @loomcycle/explorer Markdown
    // renderer (RFC BN) imports them, and web's own TeamsView imports mermaid;
    // without dedupe Vite bundles a SECOND ~620 KB mermaid from
    // packages/explorer/node_modules (harmless but wasteful) — collapse to
    // web/node_modules' single copy.
    dedupe: [
      "react",
      "react-dom",
      "react/jsx-runtime",
      "@loomcycle/client",
      "mermaid",
      "react-markdown",
      "remark-gfm",
    ],
  },
  build: {
    // Output INTO the Go package that owns the go:embed declaration.
    // `internal/webui` is the only Go package allowed to reference
    // these assets; api/http mounts the handler the package returns.
    // Path is relative to web/, the Vite project root.
    outDir: "../internal/webui/dist",
    // emptyOutDir: false preserves the committed `.gitkeep` placeholder
    // so go:embed always has at least one matching file, even when the
    // operator hasn't run npm build yet. The Makefile `build-ui` target
    // does an explicit clean before invoking Vite when a fresh build is
    // wanted.
    emptyOutDir: false,
    // No sourcemaps in production — they'd bloat the binary the SPA
    // is embedded into (~2 MB inlined source map for the v0.7.3
    // footprint). UI bugs are debugged locally with `npm run dev`,
    // which has full source maps via Vite's dev pipeline.
    sourcemap: false,
    // Cap chunk size: the v0.7.3 footprint is small (React + router);
    // the warning catches a future regression where someone bundles a
    // 500 KB chart library without thinking.
    chunkSizeWarningLimit: 512,
  },
  // The page-level tests (every i18n pseudo-locale walk, the document
  // viewer, the explorer) render whole pages and run 2-5 s on an idle CI
  // runner; on a busy self-hosted runner the same tests took twice that and
  // crossed vitest's 5 s default (2026-12-07, PR #3371, no web change). A
  // longer default keeps a slow runner from failing a test that passes.
  test: {
    testTimeout: 20_000,
    // Node 25 and later define their own localStorage, undefined without a
    // file to keep it in, and it hides happy-dom's. Node 20 has no such flag.
    execArgv: process.allowedNodeEnvironmentFlags.has("--no-experimental-webstorage")
      ? ["--no-experimental-webstorage"]
      : [],
  },
  server: {
    port: 5173,
    proxy: {
      "/v1": "http://localhost:8787",
    },
  },
});
