import { writeFileSync } from "node:fs";
import solid from "@solidjs/vite-plugin";
import { defineConfig } from "vite";

// Vite empties dist/ on every build. dist/.gitkeep is tracked so the Go
// //go:embed in web/embed.go compiles on a clone that never built the UI.
const keepPlaceholder = {
  name: "keep-dist-placeholder",
  closeBundle() {
    writeFileSync("dist/.gitkeep", "");
  },
};

// Dev: run `itemize serve` (default :8080) and `npm run dev`; /api is proxied.
// Prod: `vite build` emits dist/, which the Go binary embeds.
// assetsInlineLimit: 0 prevents data: image URIs, which our strict CSP forbids.
export default defineConfig({
  plugins: [solid(), keepPlaceholder],
  build: {
    assetsInlineLimit: 0,
  },
  server: { proxy: { "/api": process.env.ITEMIZE_API ?? "http://127.0.0.1:8080" } },
});
