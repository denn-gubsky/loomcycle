import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";

// Library build for the published @loomcycle/i18n package. Three entries: the
// React runtime (`.`), the React-free bundle/formatter core (`./catalog`, safe
// in a server component) and the test helpers (`./testing`, kept out of a
// host's production bundle). Only the React entry is marked "use client", so a
// Next.js server component can import a locale bundle without crossing the
// client boundary. Emits ESM + CJS to dist/;
// declarations come from `tsc -p tsconfig.lib.json`. Bare specifiers (react) are
// externalized so the consumer's single React is used.
export default defineConfig({
  plugins: [react()],
  build: {
    lib: {
      entry: {
        index: fileURLToPath(new URL("./src/index.ts", import.meta.url)),
        catalog: fileURLToPath(new URL("./src/catalog.ts", import.meta.url)),
        testing: fileURLToPath(new URL("./src/testing.ts", import.meta.url)),
      },
      formats: ["es", "cjs"],
      fileName: (format, name) => `${name}.${format === "es" ? "js" : "cjs"}`,
    },
    outDir: "dist",
    sourcemap: true,
    emptyOutDir: true,
    rollupOptions: {
      external: (id) => !id.startsWith(".") && !id.startsWith("/"),
      output: {
        banner: (chunk) => (chunk.isEntry && chunk.name === "index" ? '"use client";' : ""),
      },
    },
  },
});
