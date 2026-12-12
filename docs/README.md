# Documentation Index

[Back to README](../README.md)

## User guides

- **[Retailer Setup](providers.md)** — Connecting Amazon, Target, Costco, and Walmart accounts, multi-account flags, and credential storage paths.
- **[Configuration & CLI Reference](configuration.md)** — `config.yaml` options, categorization rules, LLM backend selection, CLI flags, environment variables, household transaction owners (`itemize owners`), local API server (`itemize serve`), and telemetry details.
- **[Categorization Feedback & Cache](categorization-feedback.md)** — Managing the SQLite category cache (`itemize cache`), reviewing splits inline (`-interactive` / `-review-low`), and learning manual Monarch edits (`itemize learn`).
- **[Troubleshooting](troubleshooting.md)** — Running `itemize doctor`, diagnosing unmatched transactions, handling expired sessions, cron working-directory setup, and database recovery.

## Architecture & contributor docs

For build setup, git hooks, and pull request workflow, start with [CONTRIBUTING.md](../CONTRIBUTING.md).

- **[Architecture](architecture.md)** — Layered package layout (`cli -> application -> domain <- adapters -> infrastructure`) and dependency boundaries.
- **[Guided Browser Connect Design](design-guided-browser-connect.md)** — Pure-Go `--remote-debugging-pipe` CDP engine (`browserauth`), `connect.Service` lifecycle & commit barrier, and Wave 1/2 connectors (`monarch`, `amazon`, etc.).
- **[Categorization Backend Abstraction Plan](design-categorization-backends.md)** — Provider-agnostic `Backend` contract, `DiagnosticBackend` registry, OpenAI Decisions adapter, and future Jev/Clef/Rules-only blueprints.
- **[Adding Providers](adding-providers.md)** — Step-by-step walkthrough for implementing `providers.OrderProvider` for a new retailer.
- **[Deduplication Safety](deduplication-safety.md)** — How SQLite order tracking prevents duplicate splits and safe `-force` usage.
- **[Testing](testing.md)** — Unit test conventions, race detector usage, coverage targets, and dry-run verification.
- **[Logging](logging.md)** — Structured `slog` conventions and log-level guidelines.

## Provider & engineering notes

- **[Walmart Multi-Delivery](walmart-multi-delivery.md)** — Consolidating multi-shipment Walmart charges and tips.
- **[Decisions API & Classifier Evaluation](decisions-api-evaluation.md)** — Issue #147 benchmark comparing GPT-6 Luna Chat, OpenAI Decisions API, and local Ollama Laya, plus `BatchClassifier` interface design.
- **[Bug Fixes Log](bug-fixes.md)** — Historical root-cause and regression test log.
- **[Logger Rollout](LOGGER_ROLLOUT.md)** · **[Costco Logger Injection](costco-go-logger-injection.md)** · **[Walmart Logger Injection](walmart-client-logger-injection.md)** — Internal structured-logging migration notes.
