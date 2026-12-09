---
id: domain-purity
name: Domain Layer Purity & Invariants
paths:
  - "internal/domain/**"
exclude:
  - "**/*_test.go"
---

`internal/domain/` is the dependency-free business logic core (`allocator`, `categorizer`, `learn`, `matcher`, `splitter`, `validator`).

- **Strict purity boundary**: Flag ANY HTTP (`net/http`), database (`database/sql`, `storage`), filesystem (`os`, `path/filepath`), logging (`log`, `log/slog`, `internal/infrastructure/logging`), config I/O, or wall-clock (`time.Now()`, `time.Since()`, `time.Until()`) imports or calls. Pure date/duration arithmetic on caller-supplied `time.Time` values is allowed; reading the clock is not.
- **Allowed internal imports**: Only `internal/adapters/providers` (interfaces), sibling `internal/domain/*` packages, and `github.com/eshaffer321/monarch-go/v2/pkg/monarch` value structs. Flag any import of `internal/application/**`, `internal/infrastructure/**`, `internal/cli/**`, `internal/api/**`, `internal/adapters/clients/**`, or concrete retailer packages (`internal/adapters/providers/<retailer>/**`).
- **Categorizer invariants** (`internal/domain/categorizer/`): Preserve evaluation precedence (`rules` -> `cache` -> `LLM`) and source provenance (`SourceRule`, `SourceUser`, `SourceLearned`, `SourceCache`, `SourceLLM`, `SourceNone`). `IsLowConfidence` must never flag confirmed `user`/`learned`/`rule` entries as low-confidence, and must always flag unconfirmed `llm` guesses below threshold or missing `CategoryID`.
- **Splitter & allocator invariants** (`internal/domain/splitter/`, `internal/domain/allocator/`): Proportional tax and cost allocation must preserve exact transaction-total sums after cent rounding. Single-category orders must NOT emit synthetic splits (they update the transaction's category/notes directly).
- **Matcher & validator invariants** (`internal/domain/matcher/`, `internal/domain/validator/`): Preserve purchase (negative Monarch amount) vs. return/refund (positive Monarch amount) sign rules, always skip `usedTransactionIDs`, return `ErrAmbiguousMatch` rather than guessing on equal-score ties, and preserve charge-sum tolerances.
