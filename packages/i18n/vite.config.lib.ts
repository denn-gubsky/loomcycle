import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";

// Library build for the published @loomcycle/i18n package. Two entries: the
// runtime (`.`) and the test helpers (`./testing`), kept apart so a host's
// production bundle never carries the catalog checks. Emits ESM + CJS to dist/;
// declarations come from `tsc -p tsconfig.lib.json`. Bare specifiers (react) are
// externalized so the consumer's single React is used.
export default defineConfig({
  plugins: [react()],
  build: {
    lib: {
      entry: {
        index: fileURLToPath(new URL("./src/index.ts", import.meta.url)),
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
    },
  },
});
