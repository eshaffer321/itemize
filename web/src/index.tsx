import "./styles.css";
import { render } from "@solidjs/web";
import { App } from "./App";
import { initTheme } from "./theme";

// Apply stored theme preference synchronously before first paint (CSP-safe, no inline script).
initTheme();

const root = document.getElementById("root");
if (!root) {
  throw new Error("missing #root mount element");
}
render(() => <App />, root);
