import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  initTheme,
  parseThemePreference,
  setThemePreference,
  THEME_STORAGE_KEY,
  themePreference,
} from "./theme";

function createMemoryStorage() {
  const store = new Map<string, string>();
  return {
    getItem: vi.fn((key: string) => store.get(key) ?? null),
    setItem: vi.fn((key: string, value: string) => {
      store.set(key, String(value));
    }),
    removeItem: vi.fn((key: string) => {
      store.delete(key);
    }),
    clear: vi.fn(() => {
      store.clear();
    }),
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  delete document.documentElement.dataset.theme;
  initTheme();
  flush();
});

describe("theme manager", () => {
  it("parses valid preferences and defaults unknown inputs to system", () => {
    expect(parseThemePreference("system")).toBe("system");
    expect(parseThemePreference("light")).toBe("light");
    expect(parseThemePreference("dark")).toBe("dark");
    expect(parseThemePreference(null)).toBe("system");
    expect(parseThemePreference(undefined)).toBe("system");
    expect(parseThemePreference("sepia")).toBe("system");
  });

  it("initializes synchronously from localStorage without mutating storage", () => {
    const storage = createMemoryStorage();
    vi.stubGlobal("localStorage", storage);

    expect(initTheme()).toBe("system");
    expect(themePreference()).toBe("system");
    expect(document.documentElement.dataset.theme).toBeUndefined();
    expect(storage.setItem).not.toHaveBeenCalled();

    storage.setItem(THEME_STORAGE_KEY, "dark");
    storage.setItem.mockClear();

    expect(initTheme()).toBe("dark");
    flush();
    expect(themePreference()).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(storage.setItem).not.toHaveBeenCalled();

    storage.setItem(THEME_STORAGE_KEY, "light");
    expect(initTheme()).toBe("light");
    flush();
    expect(themePreference()).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");

    storage.setItem(THEME_STORAGE_KEY, "corrupt-value");
    expect(initTheme()).toBe("system");
    flush();
    expect(themePreference()).toBe("system");
    expect(document.documentElement.dataset.theme).toBeUndefined();
  });

  it("updates dataset.theme, reactive signal, and localStorage on setThemePreference", () => {
    const storage = createMemoryStorage();
    vi.stubGlobal("localStorage", storage);

    setThemePreference("dark");
    flush();
    expect(themePreference()).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(storage.getItem(THEME_STORAGE_KEY)).toBe("dark");

    setThemePreference("light");
    flush();
    expect(themePreference()).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");
    expect(storage.getItem(THEME_STORAGE_KEY)).toBe("light");

    setThemePreference("system");
    flush();
    expect(themePreference()).toBe("system");
    expect(document.documentElement.dataset.theme).toBeUndefined();
    expect(storage.getItem(THEME_STORAGE_KEY)).toBe("system");
  });

  it("handles missing or throwing localStorage cleanly without failing theme updates", () => {
    vi.stubGlobal("localStorage", {
      getItem: () => {
        throw new Error("storage blocked");
      },
      setItem: () => {
        throw new Error("quota exceeded");
      },
    });

    expect(initTheme()).toBe("system");
    expect(document.documentElement.dataset.theme).toBeUndefined();

    expect(() => setThemePreference("dark")).not.toThrow();
    flush();
    expect(themePreference()).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");
  });
});
