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
import { Link, matchRoute, pathname } from "./router";
import { type RouteEntry, routes } from "./routes";

interface RouteMatch {
  route: RouteEntry;
  params: Record<string, string>;
}

function findRoute(path: string): RouteMatch | null {
  for (const route of routes) {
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
      <h2 id="token-prompt-heading">API token required</h2>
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
      <h2 id="not-found-heading">Page not found</h2>
      <p class="empty-state">
        No view is registered for <code>{props.path}</code>.
      </p>
      <Link href="/" class="btn-secondary">
        Back to Health
      </Link>
    </section>
  );
}

export function App() {
  const [hasToken, setHasToken] = createSignal(getStoredToken() !== null);
  const [sessionEpoch, setSessionEpoch] = createSignal(1);
  const navRoutes = routes.filter((r) => r.nav);
  const matched = createMemo(() => findRoute(pathname()));
  const boundaryKey = () => `${sessionEpoch()}:${pathname()}`;

  onSettled(() => {
    setHasToken(getStoredToken() !== null);
    return subscribeTokenChange(() => setHasToken(getStoredToken() !== null));
  });

  function remountSession() {
    setSessionEpoch((n) => n + 1);
  }

  function handleClearToken() {
    clearStoredToken();
    remountSession();
  }

  return (
    <main>
      <header class="app-header">
        <div class="brand">
          <h1 class="brand-title">
            <Link href="/" class="brand-link">
              itemize
            </Link>
          </h1>
          <nav class="app-nav" aria-label="Primary">
            <For each={navRoutes}>
              {(route) => (
                <Link
                  href={route.path}
                  class="nav-link"
                  aria-current={isNavActive(route.path, pathname()) ? "page" : undefined}
                >
                  {route.label}
                </Link>
              )}
            </For>
          </nav>
        </div>
        <Show when={hasToken()}>
          <button type="button" class="btn-secondary" onClick={handleClearToken}>
            Clear token
          </button>
        </Show>
      </header>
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
          <Loading fallback={<p class="loading-state">Loading…</p>}>
            <Show when={matched()} keyed fallback={<NotFoundView path={pathname()} />}>
              {(m) => createComponent(m.route.component, { params: m.params })}
            </Show>
          </Loading>
        </Errored>
      </Show>
    </main>
  );
}
