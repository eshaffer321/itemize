import { createMemo, Errored, Loading } from "solid-js";
import { getStatus } from "./api";

// The memo lives in its own component so Errored's reset() re-mounts it and
// re-issues the request (a memo created outside would keep the failed result).
function StatusView() {
  // Solid 2.0: async computations are first-class; reading `status()` suspends.
  const status = createMemo(() => getStatus());
  return <pre>{JSON.stringify(status(), null, 2)}</pre>;
}

export function App() {
  return (
    <main>
      <h1>itemize</h1>
      <Errored
        fallback={(err, reset) => (
          <div role="alert">
            <p>Could not load status: {String(err())}</p>
            <button type="button" onClick={reset}>
              Retry
            </button>
          </div>
        )}
      >
        <Loading fallback={<p>Loading…</p>}>
          <StatusView />
        </Loading>
      </Errored>
    </main>
  );
}
