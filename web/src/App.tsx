import {
  createComponent,
  createMemo,
  createSignal,
  Errored,
  For,
  Loading,
  onSettled,
  Show,
} from "solid-js";
import {
  type ApiError,
  clearStoredToken,
  getStoredToken,
  isUnauthorizedError,
  setStoredToken,
  subscribeTokenChange,
} from "./api";
import brandEmblem from "./assets/brand-emblem.webp";
import { NavIcon, ThemeIcon } from "./components/Icons";
import { LoadingSkeleton } from "./components/LoadingSkeleton";
import { installSearchShortcut } from "./keyboard";
import { cancelLayoutTask, type LayoutTask, scheduleLayoutTask } from "./layoutScheduler";
import { Link, matchRoute, pathname } from "./router";
import { type NavGroupId, type RouteEntry, routes } from "./routes";
import { initTheme, setThemePreference, type ThemePreference, themePreference } from "./theme";

interface RouteMatch {
  route: RouteEntry;
  params: Record<string, string>;
}

const NAV_GROUP_ORDER: readonly { id: NavGroupId; label: string }[] = [
  { id: "reconcile", label: "Reconcile" },
  { id: "ledger", label: "Ledger" },
  { id: "setup", label: "Setup" },
];

const THEME_OPTIONS: readonly { id: ThemePreference; label: string }[] = [
  { id: "system", label: "System" },
  { id: "light", label: "Light" },
  { id: "dark", label: "Dark" },
];

const STATIC_ROUTES = new Map<string, RouteEntry>();
const DYNAMIC_ROUTES: RouteEntry[] = [];

for (const route of routes) {
  if (route.path.includes(":")) {
    DYNAMIC_ROUTES.push(route);
  } else {
    STATIC_ROUTES.set(route.path, route);
  }
}

const EMPTY_PARAMS: Record<string, string> = {};

function findRoute(path: string): RouteMatch | null {
  const exact = STATIC_ROUTES.get(path);
  if (exact) {
    return { route: exact, params: EMPTY_PARAMS };
  }
  for (const route of DYNAMIC_ROUTES) {
    const params = matchRoute(route.path, path);
    if (params !== null) {
      return { route, params };
    }
  }
  return null;
}

function isNavActive(routePath: string, currentPath: string): boolean {
  if (routePath === "/") {
    return currentPath === "/";
  }
  return currentPath === routePath || currentPath.startsWith(`${routePath}/`);
}

function unauthorizedError(err: unknown): ApiError | undefined {
  return isUnauthorizedError(err) ? err : undefined;
}

function groupedNavRoutes(): Array<{ id: NavGroupId; label: string; routes: RouteEntry[] }> {
  const navRoutes = routes.filter((r) => r.nav);
  return NAV_GROUP_ORDER.map((group) => ({
    ...group,
    routes: navRoutes.filter((r) => r.group === group.id),
  })).filter((group) => group.routes.length > 0);
}

function TokenPrompt(props: { rejected: boolean; onSubmitted: () => void }) {
  const [draft, setDraft] = createSignal("");
  const [validationError, setValidationError] = createSignal<string | null>(null);

  function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    const result = setStoredToken(draft());
    if (!result.ok) {
      setValidationError(result.error);
      return;
    }
    setDraft("");
    setValidationError(null);
    props.onSubmitted();
  }

  return (
    <section class="token-card" aria-labelledby="token-prompt-heading">
      <div class="token-card-head">
        <img
          class="token-brand-mark"
          src={brandEmblem}
          alt=""
          width={34}
          height={34}
          decoding="async"
        />
        <h2 id="token-prompt-heading">API token required</h2>
      </div>
      <p class="token-hint">
        Enter this server&apos;s <code>ITEMIZE_API_TOKEN</code> to continue. Stored in{" "}
        <code>sessionStorage</code> for this tab only.
      </p>
      <Show when={props.rejected && !validationError()}>
        <p role="alert" class="error-banner">
          Invalid API token. Check <code>ITEMIZE_API_TOKEN</code> and try again.
        </p>
      </Show>
      <form class="token-form" onSubmit={handleSubmit} novalidate>
        <label for="api-token-input">API token</label>
        <input
          id="api-token-input"
          name="api_token"
          type="password"
          autocomplete="off"
          spellcheck={false}
          value={draft()}
          onInput={(e) => {
            setDraft(e.currentTarget.value);
            setValidationError(null);
          }}
        />
        <Show when={validationError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              {msg()}
            </p>
          )}
        </Show>
        <button type="submit" class="btn-primary">
          Unlock
        </button>
      </form>
    </section>
  );
}

function NotFoundView(props: { path: string }) {
  return (
    <section class="not-found" aria-labelledby="not-found-heading">
      <div class="not-found-head">
        <img
          class="token-brand-mark"
          src={brandEmblem}
          alt=""
          width={34}
          height={34}
          decoding="async"
        />
        <h2 id="not-found-heading">Page not found</h2>
      </div>
      <p class="empty-state">
        No view is registered for <code>{props.path}</code>.
      </p>
      <Link href="/" class="btn-secondary">
        Back to Health
      </Link>
    </section>
  );
}

const NAV_GROUPS = groupedNavRoutes();

export function App() {
  const [hasToken, setHasToken] = createSignal(getStoredToken() !== null);
  const [sessionEpoch, setSessionEpoch] = createSignal(1);
  const [railScrollable, setRailScrollable] = createSignal(false);
  const [navScrollable, setNavScrollable] = createSignal(false);
  const matched = createMemo(() => findRoute(pathname()));
  const boundaryKey = createMemo(() => `${sessionEpoch()}:${pathname()}`);

  let railEl: HTMLElement | undefined;
  let navEl: HTMLElement | undefined;

  onSettled(() => {
    initTheme();
    setHasToken(getStoredToken() !== null);
    const unsubToken = subscribeTokenChange(() => setHasToken(getStoredToken() !== null));
    const unsubSearch = installSearchShortcut();

    let lastRailScrollable = false;
    let lastNavScrollable = false;

    const measureShellOverflow: LayoutTask = () => {
      const nextRail = railEl ? railEl.scrollHeight > railEl.clientHeight + 1 : lastRailScrollable;
      const nextNav = navEl ? navEl.scrollWidth > navEl.clientWidth + 1 : lastNavScrollable;
      if (nextRail === lastRailScrollable && nextNav === lastNavScrollable) {
        return undefined;
      }
      return () => {
        if (nextRail !== lastRailScrollable) {
          lastRailScrollable = nextRail;
          setRailScrollable(nextRail);
        }
        if (nextNav !== lastNavScrollable) {
          lastNavScrollable = nextNav;
          setNavScrollable(nextNav);
        }
      };
    };
    const scheduleMeasure = () => {
      scheduleLayoutTask(measureShellOverflow);
    };

    let ro: ResizeObserver | undefined;
    if (typeof ResizeObserver !== "undefined") {
      ro = new ResizeObserver(() => {
        scheduleMeasure();
      });
      if (railEl) {
        ro.observe(railEl);
      }
      if (navEl) {
        ro.observe(navEl);
      }
    }
    scheduleMeasure();

    return () => {
      unsubToken();
      unsubSearch();
      ro?.disconnect();
      cancelLayoutTask(measureShellOverflow);
    };
  });

  function remountSession() {
    setSessionEpoch((n) => n + 1);
  }

  function handleClearToken() {
    clearStoredToken();
    remountSession();
  }

  return (
    <div class="app-shell">
      <header
        ref={(el) => {
          railEl = el;
        }}
        class="app-rail"
        tabindex={railScrollable() ? 0 : undefined}
      >
        <div class="rail-brand">
          <h1 class="brand-title">
            <Link href="/" class="brand-link">
              <img
                class="brand-mark"
                src={brandEmblem}
                alt=""
                width={30}
                height={30}
                decoding="async"
              />
              <span class="brand-wordmark">itemize</span>
            </Link>
          </h1>
          <span class="brand-caption">Personal ledger</span>
        </div>

        <nav
          ref={(el) => {
            navEl = el;
          }}
          class="app-nav"
          aria-label="Primary"
          tabindex={navScrollable() ? 0 : undefined}
        >
          <For each={NAV_GROUPS}>
            {(group) => (
              <div class="nav-group">
                <span class="nav-group-label" aria-hidden="true">
                  {group.label}
                </span>
                <ul class="nav-group-list">
                  <For each={group.routes}>
                    {(route) => {
                      const active = createMemo(() => isNavActive(route.path, pathname()));
                      return (
                        <li>
                          <Link
                            href={route.path}
                            class="nav-link"
                            aria-current={active() ? "page" : undefined}
                          >
                            <NavIcon path={route.path} class="nav-icon" />
                            <span>{route.label}</span>
                          </Link>
                        </li>
                      );
                    }}
                  </For>
                </ul>
              </div>
            )}
          </For>
        </nav>

        <div class="rail-footer">
          <section class="theme-switcher" aria-label="Color theme">
            <For each={THEME_OPTIONS}>
              {(option) => {
                const pressed = createMemo(() => themePreference() === option.id);
                return (
                  <button
                    type="button"
                    class="theme-btn"
                    title={`${option.label} theme`}
                    aria-label={`${option.label} theme`}
                    aria-pressed={pressed() ? "true" : "false"}
                    onClick={() => setThemePreference(option.id)}
                  >
                    <ThemeIcon mode={option.id} class="theme-icon" />
                    <span class="theme-option-label">{option.label}</span>
                  </button>
                );
              }}
            </For>
          </section>
          <Show when={hasToken()}>
            <button type="button" class="btn-secondary rail-clear-token" onClick={handleClearToken}>
              Clear token
            </button>
          </Show>
          <p class="rail-kbd-hint" aria-hidden="true">
            <kbd class="kbd-hint">/</kbd> Search · <kbd class="kbd-hint">Esc</kbd> Close
          </p>
        </div>
      </header>

      <main class="app-main">
        <div class="app-content">
          <Show when={boundaryKey()} keyed>
            <Errored
              // WHY: Solid 2.0's Errored reset() only recomputes failing sources and
              // does not remount children, so Retry, Unlock, and navigation bump
              // boundaryKey to dispose stale in-flight requests and reset view state.
              fallback={(err) => (
                <Show
                  when={unauthorizedError(err())}
                  fallback={
                    <div role="alert" class="error-banner error-panel">
                      <p>Could not load status: {String(err())}</p>
                      <button type="button" class="btn-secondary" onClick={remountSession}>
                        Retry
                      </button>
                    </div>
                  }
                >
                  {(authErr) => (
                    <TokenPrompt rejected={authErr().tokenRejected} onSubmitted={remountSession} />
                  )}
                </Show>
              )}
            >
              <Loading fallback={<LoadingSkeleton label="Loading…" rows={4} />}>
                <Show when={matched()} keyed fallback={<NotFoundView path={pathname()} />}>
                  {(m) => createComponent(m.route.component, { params: m.params })}
                </Show>
              </Loading>
            </Errored>
          </Show>
        </div>
      </main>
    </div>
  );
}
