---
id: web-tests
name: Web Frontend Test Integrity
paths:
  - "web/src/**/*.test.ts"
  - "web/src/**/*.test.tsx"
  - "web/vitest.config.ts"
---

Audit Vitest unit and Solid 2.0 component tests for behavioral validity, isolation, and anti-test-theater. Skip formatting, lint, and type nits already enforced by Biome (`lint`, `format:check`) and `tsc --noEmit`.

## Must Flag
- **Over-mocking & test theater**: Flag tests that mock `./api` when testing component integration where stubbing `globalThis.fetch` exercises the real `Component -> api -> fetch` path; flag tautological assertions (only checking no throw or checking mock call counts without verifying rendered DOM or returned values); flag recovery tests that assert new content appeared without asserting loading/error fallbacks (`[role="alert"]`, loading states) unmounted.
- **DOM, Solid root & global isolation**: Flag missing Solid root disposal (`dispose?.()`), leaked `document.body` nodes, or leaked `vi.stubGlobal` / `sessionStorage` / `localStorage` state across tests without `afterEach` cleanup.
- **Brittle async synchronization**: Flag fixed `setTimeout` sleeps or fragile hardcoded microtask-count chains (`await Promise.resolve()` repeated N times) where Solid 2.0 `flush()` + `vi.waitFor(...)` should be used.
- **Missing behavioral coverage**: Flag production changes in `web/src/**` (error handling, `401`/`502`/`503` branches, token validation/storage, degraded `200` with `healthy: false`, interactive retries/actions) that lack a targeted Vitest behavioral test.
