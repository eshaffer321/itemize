---
id: test-integrity-check
name: Behavioral Test Integrity Check
paths:
  - "**/*.go"
  - "internal/infrastructure/storage/migrations/*.sql"
  - "config.yaml"
exclude:
  - "**/testdata/**"
  - "examples/**"
mode: warning
---

Evaluate whether all production behavior changes, bug fixes, schema migrations, and shipped runtime config changes in this PR are backed by non-tautological behavioral tests in `*_test.go`.

## Failure Conditions
FAIL (citing exact `file:line` references) if any of the following apply:
1. **Missing behavioral tests**: A production behavior change, bug fix, embedded SQL migration (`internal/infrastructure/storage/migrations/*.sql`), or shipped `config.yaml` contract change lacks a `*_test.go` test exercising the new behavior, boundary condition, or bug reproduction (per `AGENTS.md` TDD rule).
2. **Test theater / tautological assertions**: Added or modified tests mock out the SUT's own logic, assert only `err == nil` on functions that return values or mutate state (error-only contracts like validators or `HealthCheck` are exempt), assert only non-empty output without checking concrete state/results, or mirror the production formula in the test expectation so the test remains green even if core logic breaks.
3. **Masked fixtures**: Test setup triggers an earlier guard clause (e.g., `DryRun: true`, nil storage, empty items, or non-matching status) so the changed production branch never actually executes.
4. **Critical invariant gaps**: Changes to Monarch writes, `TransactionClaims`, `-force`, `undo`, `item_category_cache` precedence (`user > learned > llm`), or goose migrations omit tests for the affected safety invariant or historical schema upgrade path.

## Output & Pass Criteria
- **PASS** if every production behavior change and bug fix is covered by focused, non-tautological behavioral tests — or if the PR contains only comments/docs/pure refactors with no behavioral change and no test theater in modified tests.
- Do NOT fail on test naming, helper duplication, or formatting nits.
