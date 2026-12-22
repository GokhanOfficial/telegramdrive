/// <reference types="vitest/config" />
import { existsSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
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

// pdf.js reads character maps, standard fonts, colour profiles and the JBIG2 /
// JPEG 2000 decoders at runtime. Serve them from our own origin, in a folder
// named after the version so the immutable cache stays correct.
const pdfjsDir = new URL("./node_modules/pdfjs-dist/", import.meta.url);
const pdfjsVersion = (JSON.parse(readFileSync(new URL("package.json", pdfjsDir), "utf8")) as { version: string }).version;
const pdfjsAssets = `assets/pdfjs-${pdfjsVersion}/`;

function pdfjsData(): Plugin {
  const folders = ["cmaps", "standard_fonts", "wasm", "iccs"];
  return {
    name: "tgd-pdfjs-data",
    configureServer(server) {
      server.middlewares.use(`/${pdfjsAssets}`, (req, res, next) => {
        const [folder, file, ...rest] = (req.url ?? "").split("?")[0]!.slice(1).split("/");
        if (!folder || !folders.includes(folder) || !file || rest.length || !/^\w[\w.-]*$/.test(file)) return next();
        const path = new URL(`${folder}/${file}`, pdfjsDir);
        if (!existsSync(path)) return next();
        if (file.endsWith(".wasm")) res.setHeader("Content-Type", "application/wasm");
        res.end(readFileSync(path));
      });
    },
    generateBundle() {
      for (const folder of folders) {
        for (const file of readdirSync(new URL(`${folder}/`, pdfjsDir))) {
          this.emitFile({
            type: "asset",
            fileName: `${pdfjsAssets}${folder}/${file}`,
            source: readFileSync(new URL(`${folder}/${file}`, pdfjsDir)),
          });
        }
      }
    },
  };
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  // `npm run dev` proxies the API and the bundled Kratos to a running
  // `telegramdrive serve` (use `telegram.backend: fake` for local work).
  const backend = env.TGD_BACKEND ?? "http://127.0.0.1:8080";
  return {
    plugins: [react(), tailwindcss(), keepDistReadme(), pdfjsData()],
    define: { __PDFJS_ASSETS__: JSON.stringify(`/${pdfjsAssets}`) },
    resolve: { alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) } },
    worker: { format: "es" },
    server: {
      proxy: { "/api": { target: backend, changeOrigin: false }, "/_auth": { target: backend, changeOrigin: false } },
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
            // The worker's `?url` module is only a string: leave it with its importer.
            if (/node_modules\/pdfjs-dist\//.test(id)) return id.includes("?url") ? undefined : "pdf";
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
      maxWorkers: 1,
    },
  };
});
