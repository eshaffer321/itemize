---
id: web-frontend-integrity
name: Web Frontend Safety & Test Integrity
paths:
  - "web/src/**/*.ts"
  - "web/src/**/*.tsx"
  - "web/src/**/*.css"
  - "web/index.html"
  - "web/vite.config.ts"
  - "web/vitest.config.ts"
exclude:
  - "web/src/*.generated.ts"
  - "web/dist/**"
mode: warning
---

Evaluate the pull request holistically across all changed `web/` files for frontend safety, Solid 2.0 correctness, anti-slop discipline, and behavioral test integrity.

## Failure Conditions
FAIL if the PR introduces any concrete instance of:
1. **HTTP, CSP, or token boundary violations**: Calling `fetch` or building `Authorization` headers outside `web/src/api.ts`; loading external fonts/CDNs/URLs or inline scripts/styles that break `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'` (`internal/webui/webui.go`); storing bearer tokens in `localStorage`, URLs, logs, or `VITE_*` env vars; conflating HTTP `502` (`monarch_auth_failed`) with HTTP `401` (`unauthorized`); firing `GET /api/doctor?offline=false` automatically on mount; or importing test-only tooling (`vitest/*`) in `web/vite.config.ts`.
2. **Solid 2.0 or anti-slop regressions**: Destructuring reactive props, using removed Solid 1.x APIs (`solid-js/web`, `<Suspense>`, `<ErrorBoundary>`, `createResource`, `classList`), relying on `<Errored>`'s `reset()` to clear local signals, discard stale in-flight requests, or retry non-throwing sibling async `createMemo`s (reset-driven recomputation retries only failing sources, not non-failing siblings) without either remounting via a truthy keyed `<Show>` boundary or explicitly clearing signals and invalidating/refetching async data—and require cancellation or a stale-result guard for **both** recovery approaches whenever old completions can mutate retained state (remounting alone does not protect retained state)—or placing async `createMemo`s outside a remounted boundary when recovery neither invalidates nor refetches them, or introducing hollow single-use wrappers, dead code, or speculative abstractions.
3. **Missing or hollow frontend tests**: Production behavior changes in `web/src/**` lacking non-tautological Vitest tests in `web/src/**/*.test.{ts,tsx}`, tests that mock out the SUT's own `web/src/api.ts` integration instead of the `fetch` boundary, leaked Solid roots/DOM/globals/storage across tests, or recovery assertions that ignore lingering error/loading fallbacks.

## Output & Pass Criteria
- **FAIL**: Audit the entire `web/` diff across all three conditions and report **every** concrete violation in a single pass with exact `file:line` references, concrete failure mode, and minimal fix.
- **PASS**: Pass if no concrete violations exist (or if changes are pure formatting/config/docs with no unverified behavior changes). Do NOT fail on Biome-owned formatting/lints, `tsc`-owned type checks, or pure naming/styling preferences.
