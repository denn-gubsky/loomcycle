import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";

// Library build for the published @loomcycle/library package. Emits ESM + CJS
// to dist/; declarations come from `tsc -p tsconfig.lib.json` and styles.css is
// copied in — see the build:lib script. Everything imported by bare specifier
// (react, react-dom, @loomcycle/client, @loomcycle/i18n, js-yaml) is externalized so it isn't
// duplicated into the consumer's bundle; only our own relative source is bundled.
export default defineConfig({
  plugins: [react()],
  build: {
    lib: {
      // The locale bundles are entries of their own, so a host that renders in
      // English never downloads them.
      entry: {
        index: fileURLToPath(new URL("./src/index.ts", import.meta.url)),
        uk: fileURLToPath(new URL("./src/locales/uk.ts", import.meta.url)),
        ru: fileURLToPath(new URL("./src/locales/ru.ts", import.meta.url)),
      },
      formats: ["es", "cjs"],
      fileName: (format, name) => `${name}.${format === "es" ? "js" : "cjs"}`,
    },
    outDir: "dist",
    sourcemap: true,
    emptyOutDir: true,
    rollupOptions: {
      external: (id) => !id.startsWith(".") && !id.startsWith("/"),
    },
  },
});
