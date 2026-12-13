import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";

// Library build for the published @loomcycle/fluid-host package. Emits ESM + CJS
// to dist/; declarations come from `tsc -p tsconfig.lib.json` (see the build:lib
// script). Everything imported by bare specifier (react, @loomcycle/client) is
// externalized so it isn't duplicated into the consumer's bundle; only our own
// relative source is bundled. The package ships no stylesheet and no strings.
export default defineConfig({
  plugins: [react()],
  build: {
    lib: {
      entry: fileURLToPath(new URL("./src/index.ts", import.meta.url)),
      formats: ["es", "cjs"],
      fileName: (format) => `index.${format === "es" ? "js" : "cjs"}`,
    },
    outDir: "dist",
    sourcemap: true,
    emptyOutDir: true,
    rollupOptions: {
      external: (id) => !id.startsWith(".") && !id.startsWith("/"),
      // The component uses hooks and the window, so a Next.js host must load it
      // as a client module without wrapping it (as @loomcycle/i18n does).
      output: { banner: '"use client";' },
    },
  },
});
