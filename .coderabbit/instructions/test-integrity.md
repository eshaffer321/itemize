---
id: test-integrity
name: Test Integrity & Anti-Test-Theater
paths:
  - "**/*_test.go"
---

Audit tests for behavioral validity, isolation, and race safety. Ignore minor naming, helper duplication, or formatting nits (`golangci-lint` has `run.tests: false`, while CI runs `gofmt -s` and `go test -race`).

## 1. Test Theater & Coverage Padding
- **Over-mocking the SUT**: Flag tests that mock out the unit's own internal behavior or the exact collaborator whose logic is being verified so the test only validates mock wiring. In `internal/domain/**`, flag unnecessary mock frameworks where pure value/stub inputs suffice.
- **Tautological assertions**: Flag tests that remain green even if core production logic breaks — e.g., checking only `err == nil` on functions that return values or mutate state (exempt error-only contracts like validators or `HealthCheck`), asserting mock call counts without verifying state/outputs, asserting only `len(x) > 0` when exact values/invariants matter, or duplicating the production formula in the expected calculation.
- **Masked fixtures**: Flag test inputs where an earlier guard clause, zero value, nil dependency, `DryRun: true`, or wrong status short-circuits before the target branch actually executes.
- **Weak error checks**: Flag bare `err != nil` / `require.Error` assertions when a specific sentinel error (`errors.Is`), error type (`errors.As`), CLI exit code, or state rollback is part of the contract.

## 2. Missing Behavioral Coverage
- Flag production behavior changes and bug fixes that omit a targeted behavioral test exercising the new invariant or reproducing the bug (per `AGENTS.md` TDD rule).
- Check for missing high-value edge cases in critical paths: `-force`, `-dry-run`, `HasSplits`, ambiguous/contested transaction claims, `superseded_at` ownership, `user > learned > llm` cache precedence, monetary cent-rounding boundaries, and historical schema upgrade paths in `migrations_test.go`.

## 3. Isolation & Race Safety
- Flag shared mutable package-level state across tests, leaked environment variables (use `t.Setenv`), leaked temp files/SQLite DBs (use `t.TempDir()` or `:memory:`), unclosed `httptest.Server` or `Storage` handles, and `time.Sleep`-based synchronization where channels or injected clocks (`Now func() time.Time`) should be used.
