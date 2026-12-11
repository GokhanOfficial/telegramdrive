/// <reference types="vitest/config" />
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { defineConfig, loadEnv, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// web/dist/README.md is tracked so the Go package in web/ can `//go:embed`
// dist before the SPA has ever been built (CI's Go job never runs npm).
// Vite empties dist on every build; put the file back afterwards so a local
// build leaves the git tree clean.
function keepDistReadme(): Plugin {
  const file = fileURLToPath(new URL("./dist/README.md", import.meta.url));
  let saved: Buffer | null = null;
  return {
    name: "tgd-keep-dist-readme",
    apply: "build",
    buildStart() {
      saved = existsSync(file) ? readFileSync(file) : null;
    },
    closeBundle() {
      if (saved) writeFileSync(file, saved);
    },
  };
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  // `npm run dev` proxies the API to a running `telegramdrive serve`
  // (use `telegram.backend: fake` for local work).
  const backend = env.TGD_BACKEND ?? "http://127.0.0.1:8080";
  return {
    plugins: [react(), tailwindcss(), keepDistReadme()],
    resolve: { alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) } },
    worker: { format: "es" },
    server: {
      proxy: { "/api": { target: backend, changeOrigin: false } },
    },
    build: {
      target: "es2022",
      sourcemap: false,
      assetsInlineLimit: 0,
      chunkSizeWarningLimit: 600,
      rollupOptions: {
        output: {
          // Framework code changes rarely; keep it in its own long-cached chunk.
          manualChunks(id) {
            if (!id.includes("node_modules")) return undefined;
            // Only ever imported on demand: keep it out of the eager chunks.
            if (/node_modules\/artplayer\//.test(id)) return "player";
            if (/node_modules\/(react|react-dom|react-router|scheduler)\//.test(id)) return "react";
            if (/node_modules\/(@radix-ui|@floating-ui|react-remove-scroll[^/]*|aria-hidden|use-sidecar|use-callback-ref)\//.test(id)) return "ui";
            return "vendor";
          },
        },
      },
    },
    test: {
      environment: "node",
      include: ["src/**/*.test.{ts,tsx}"],
      setupFiles: ["src/test/setup.ts"],
      pool: "forks",
      poolOptions: { forks: { singleFork: true } },
    },
  };
});
