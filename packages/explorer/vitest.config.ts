import { defineConfig } from "vitest/config";
import { fileURLToPath } from "node:url";

// The tests run @loomcycle/code-editor from its sibling SOURCE, as the type
// check does (tsconfig paths) and as web's build does (its Vite alias), so the
// explorer is always tested against the editor in the same commit. Its
// @codemirror modules resolve from packages/code-editor/node_modules; react is
// deduped to this package's copy — a second React would break the hooks.
// @loomcycle/i18n is deduped too: the editor source now imports it (RFC HQ
// P5), and the copy under packages/code-editor/node_modules loaded its own
// React, so a hook in it read a null dispatcher.
export default defineConfig({
  resolve: {
    // The styles key first: an alias key also matches every path under it.
    alias: {
      "@loomcycle/code-editor/styles.css": fileURLToPath(new URL("../code-editor/src/styles.css", import.meta.url)),
      "@loomcycle/code-editor": fileURLToPath(new URL("../code-editor/src/index.ts", import.meta.url)),
    },
    dedupe: ["react", "react-dom", "@loomcycle/i18n"],
  },
  // The editor's source imports @loomcycle/i18n, which resolves to
  // packages/code-editor/node_modules. Left external, Node loads that copy and
  // its `require("react")` finds the editor's own React, a second copy whose
  // hooks are null in this tree. Inlined, it goes through Vite and the dedupe
  // above.
  test: {
    server: { deps: { inline: ["@loomcycle/i18n"] } },
  },
});
