import { createSignal } from "solid-js";

export type ThemePreference = "system" | "light" | "dark";

export const THEME_STORAGE_KEY = "itemize-theme";

export function parseThemePreference(raw: string | null | undefined): ThemePreference {
  if (raw === "light" || raw === "dark" || raw === "system") {
    return raw;
  }
  return "system";
}

function readStoredTheme(): ThemePreference {
  try {
    const storage = globalThis.localStorage;
    if (!storage || typeof storage.getItem !== "function") {
      return "system";
    }
    return parseThemePreference(storage.getItem(THEME_STORAGE_KEY));
  } catch {
    return "system";
  }
}

function writeStoredTheme(pref: ThemePreference): void {
  try {
    const storage = globalThis.localStorage;
    if (!storage || typeof storage.setItem !== "function") {
      return;
    }
    storage.setItem(THEME_STORAGE_KEY, pref);
  } catch {
    // Ignore storage errors (private browsing, restricted storage, or partial test stubs).
  }
}

export function applyThemeToDocument(pref: ThemePreference): void {
  const root = typeof document !== "undefined" ? document.documentElement : null;
  if (!root) {
    return;
  }
  if (pref === "light" || pref === "dark") {
    root.dataset.theme = pref;
  } else {
    delete root.dataset.theme;
  }
}

const [themePref, setThemePrefSignal] = createSignal<ThemePreference>(readStoredTheme());

export function themePreference(): ThemePreference {
  return themePref();
}

export function initTheme(): ThemePreference {
  const pref = readStoredTheme();
  setThemePrefSignal(pref);
  applyThemeToDocument(pref);
  return pref;
}

export function setThemePreference(pref: ThemePreference): void {
  setThemePrefSignal(pref);
  applyThemeToDocument(pref);
  writeStoredTheme(pref);
}
