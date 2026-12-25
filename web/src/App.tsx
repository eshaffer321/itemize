import { createMemo, createSignal, Errored, Loading, onSettled, Show } from "solid-js";
import {
  type ApiError,
  clearStoredToken,
  getStatus,
  getStoredToken,
  isUnauthorizedError,
  setStoredToken,
  subscribeTokenChange,
} from "./api";

function unauthorizedError(err: unknown): ApiError | undefined {
  return isUnauthorizedError(err) ? err : undefined;
}

// The memo lives in its own component so Errored's reset() re-mounts it and
// re-issues the request (a memo created outside would keep the failed result).
function StatusView() {
  // Solid 2.0: async computations are first-class; reading `status()` suspends.
  const status = createMemo(() => getStatus());
  return <pre>{JSON.stringify(status(), null, 2)}</pre>;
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
        <button type="submit">Unlock</button>
      </form>
    </section>
  );
}

export function App() {
  const [hasToken, setHasToken] = createSignal(getStoredToken() !== null);
  const [sessionEpoch, setSessionEpoch] = createSignal(1);

  onSettled(() => {
    setHasToken(getStoredToken() !== null);
    return subscribeTokenChange(() => setHasToken(getStoredToken() !== null));
  });

  function handleClearToken() {
    clearStoredToken();
    setSessionEpoch((n) => n + 1);
  }

  return (
    <main>
      <header class="app-header">
        <h1>itemize</h1>
        <Show when={hasToken()}>
          <button type="button" onClick={handleClearToken}>
            Clear token
          </button>
        </Show>
      </header>
      <Show when={sessionEpoch()} keyed>
        <Errored
          fallback={(err, reset) => (
            <Show
              when={unauthorizedError(err())}
              fallback={
                <div role="alert">
                  <p>Could not load status: {String(err())}</p>
                  <button type="button" onClick={reset}>
                    Retry
                  </button>
                </div>
              }
            >
              {(authErr) => <TokenPrompt rejected={authErr().tokenRejected} onSubmitted={reset} />}
            </Show>
          )}
        >
          <Loading fallback={<p>Loading…</p>}>
            <StatusView />
          </Loading>
        </Errored>
      </Show>
    </main>
  );
}
