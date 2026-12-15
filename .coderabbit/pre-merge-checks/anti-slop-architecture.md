---
id: anti-slop-architecture
name: Anti-AI-Slop Architecture Check
paths:
  - "**/*.go"
  - "internal/infrastructure/storage/migrations/*.sql"
  - "scripts/**/*.sh"
exclude:
  - "**/*_test.go"
  - "internal/infrastructure/storage/mock.go"
  - "**/testdata/**"
  - "examples/**"
mode: error
---

Evaluate the pull request holistically across all changed production files for architectural AI slop and coherence drift.

## Failure Conditions
FAIL if the PR introduces any concrete instance of:
1. **Pattern drift or duplicate helpers**: Re-implementing an existing `itemize` mechanism instead of reusing it — including ad-hoc logging outside `*slog.Logger` / `internal/infrastructure/logging` (`WithSystem`, level-based logging), custom LLM retry/error/`Retry-After` logic duplicating `internal/adapters/clients/llmerr` or `internal/adapters/clients/llmretry`, bypassing `backendSpecs` (`internal/adapters/clients/backends.go`), duplicating `handlers.Base` (`internal/api/handlers/base.go`), bypassing `config.LoadOrEnv` / `credentials.Record` redaction, duplicating `internal/infrastructure/procguard` cross-process file locking (`syscall.Flock` / `LockFileEx`), or duplicating the shared Monarch adapter/retry helper (`internal/adapters/clients/monarch.go`) or claim ownership (`internal/application/sync/claims.go`).
2. **Layer-boundary or safety violations**: Importing HTTP, DB, file I/O, logging, wall-clock (`time.Now()`), or concrete adapters into `internal/domain/**`; bypassing Monarch write-safety / dedup / snapshot invariants in `internal/application/{sync,undo,learn}/**`; downgrading `user > learned > llm` cache precedence in `internal/infrastructure/storage/**`; or leaking raw secrets/cookies/tokens into logs or telemetry.
3. **Hollow abstractions or over-engineering**: Producer-side single-implementation interfaces over pure/internal structs with no I/O boundary or test seam, pass-through wrappers/factories with no real indirection need, or multi-tenant/distributed-systems boilerplate inappropriate for a single-user local CLI and API server.
4. **Partial-refactor leftovers & dead code**: Orphaned helpers, unused compatibility shims, stale references, or half-migrated call sites where old and new patterns coexist unintentionally.

## Output & Pass Criteria
- **FAIL**: Audit the entire PR across all four failure conditions and report **every** concrete violation in a single pass — do NOT stop after the first violation or defer additional files or findings to subsequent pushes. List each violation with exact `file:line` references for the changed code AND (for pattern drift/duplication) the existing repo counterpart, plus the concrete failure mode or maintenance cost and minimal fix.
- **PASS**: Pass if no concrete violations exist. Do NOT fail on style, formatting, linter-owned diagnostics, narrow consumer-side interfaces around external I/O/SDKs (e.g., `undo.MonarchAPI`, `learn.Store`, `hdClient`), documented single-user design boundaries (e.g., Amazon refund groups omitting 1:1 `order_transactions` rows, or `itemize serve` treating an admitted local/token client as the single local operator without per-provider RBAC or live Monarch auth on offline SQLite endpoints), or untouched pre-existing legacy counterparts unless this PR modifies them or introduces a new duplicate of them. Do NOT propose (even as non-blocking observations) adding redundant branches or checks already enforced upstream by callers.
