import solid from "@solidjs/vite-plugin";
import { defineConfig } from "vitest/config";

// Kept separate from vite.config.ts so production `vite build` (including
// release builds) never imports `vitest/config`.
export default defineConfig({
  plugins: [solid()],
  test: {
    environment: "happy-dom",
  },
});
