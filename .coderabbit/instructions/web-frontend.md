---
id: web-frontend
name: Web Frontend Safety & Solid 2.0 Fit
paths:
  - "web/src/**/*.ts"
  - "web/src/**/*.tsx"
  - "web/src/**/*.css"
  - "web/index.html"
  - "web/vite.config.ts"
exclude:
  - "web/src/**/*.test.ts"
  - "web/src/**/*.test.tsx"
  - "web/src/*.generated.ts"
  - "web/dist/**"
---

Audit `web/` changes as a skeptical Staff Engineer. Skip formatting, import order, and lint/type diagnostics already enforced by Biome (`npm --prefix web run lint`, `format:check`), `tsc --noEmit`, `vite build`, and `npm --prefix web audit --omit=dev`.

## Must Flag
- **Single HTTP boundary (`web/src/api.ts`)**: Flag any `fetch` call, `Authorization: Bearer` header assembly, or raw API error parsing outside `web/src/api.ts`. Flag duplicating Go backend status/doctor aggregation, clamping, or secret/path redaction logic in TypeScript.
- **CSP & security boundary**: `internal/webui/webui.go` serves the UI with `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'`. Flag external fonts, CDNs, remote script/style/image URLs, inline `<script>`/`<style>` blocks, or unsanitized `innerHTML` that violate CSP or introduce XSS.
- **Token & live-probe hygiene**: Never persist `ITEMIZE_API_TOKEN` (or any bearer token) in `localStorage`, URLs/query strings, logs, or `VITE_*` build-time env vars (tab-scoped `sessionStorage` only). Never attach `Authorization` when no token is stored, never treat HTTP `502` (`monarch_auth_failed`) as local API `401` (`unauthorized`) token rejection, and never trigger live probes (`GET /api/doctor?offline=false`) automatically on mount.
- **Release-build isolation (`web/vite.config.ts`)**: Flag importing test-only tooling (such as `vitest/config`) in `web/vite.config.ts`; GoReleaser runs `make web` inside the release credential environment, so Vitest config belongs in `web/vitest.config.ts`.
- **Solid 2.0 correctness (not React, not Solid 1.x)**:
  - Flag destructuring reactive component props (breaks reactivity) or reading signals/memos without calling them (`x()`).
  - Flag removed Solid 1.x imports/APIs (`solid-js/web`, `solid-js/store`, `<Suspense>`, `<ErrorBoundary>`, `createResource`, `onMount`, `classList` — Solid 2.0 uses `@solidjs/web`, `<Loading>`, `<Errored>`, async `createMemo`, `onSettled`, and array/object `class`).
  - Flag relying on `<Errored>`'s `reset()` to clear component signals, discard stale in-flight requests, or retry sibling async `createMemo`s that caught errors or remained pending inside `<Loading>`: in Solid 2.0, `reset()` only recomputes failing sources (which counts as refetching a failing source itself, not non-failing siblings) without unmounting/remounting children. Recovery must either remount via a keyed `<Show when={epoch()} keyed>` (with a truthy initial key such as `1`, incrementing on recovery) or explicitly clear affected signals and invalidate/refetch async data; in either case, require cancellation or a stale-result guard whenever completions from old requests can mutate retained state. Also flag async `createMemo`s placed outside a remounted boundary when recovery neither invalidates nor refetches them (for example, when they do not read `epoch()` and are not recomputed as failing sources).
- **Missing behavioral coverage**: Flag production behavior changes in `web/src/**` (error handling, `401`/`502`/`503` branches, token validation/storage, degraded `200` with `healthy: false`, interactive retries/actions) that lack a targeted Vitest behavioral test in `web/src/**/*.test.{ts,tsx}`.
- **Anti-slop & hollow abstractions**: Flag single-use wrapper components/helpers without a real invariant, premature routing/state frameworks before multiple views exist, dead code, or AI-voice comments restating obvious JSX/TS lines.

## Explicitly Do NOT Flag
- Do NOT demand multi-tenant auth, OAuth session refresh, or CSRF token choreography beyond `itemize serve`'s loopback/Same-Site/Bearer admission layer.
- Do NOT flag styling or naming preferences unless they break accessibility, readability, or CSP.
