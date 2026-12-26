# Adding New Providers

This guide walks through adding a new retailer provider to `itemize`. For a complete, working reference implementation, follow Home Depot across [`internal/adapters/providers/homedepot/`](../internal/adapters/providers/homedepot/), [`internal/cli/providers.go`](../internal/cli/providers.go), and [`internal/application/sync/handlers/simple.go`](../internal/application/sync/handlers/simple.go).

## Overview

`itemize` keeps business logic in `internal/domain/` pure (no HTTP, database, filesystem, or clock calls). Retailer integrations live under `internal/adapters/providers/` behind the interfaces defined in [`internal/adapters/providers/types.go`](../internal/adapters/providers/types.go):

- `providers.OrderProvider` — fetches orders, looks up individual order details, and runs auth/health checks.
- `providers.Order` and `providers.OrderItem` — normalize retailer orders and line items for the matcher, categorizer, and splitter.
- `providers.OrderReferenceProvider` (optional) — exposes a clickable order URL or receipt reference (`GetOrderReference()`) appended to Monarch notes when `monarch.include_order_links` is enabled.

## The 5 Steps

### 1. Implement `providers.OrderProvider` in `internal/adapters/providers/<name>/`

Create a new adapter package under `internal/adapters/providers/<name>/` importing the module's provider interfaces:

```go
import "github.com/eshaffer321/itemize/internal/adapters/providers"
```

See [`internal/adapters/providers/homedepot/`](../internal/adapters/providers/homedepot/) for the reference layout:

- `provider.go` — implements `providers.OrderProvider` over a narrow consumer-side client interface (such as `hdClient`) wrapping the retailer SDK.
- `order.go` — implements `providers.Order`, `providers.OrderItem`, and optionally `providers.OrderReferenceProvider`.
- `refund.go` — optional separate order adapter when the retailer emits returns/refunds as distinct entries (negative `GetTotal()`).
- `errors.go` — sanitizes SDK/client errors so local cookie/credential paths and raw response payloads never leak into logs or telemetry.
- `provider_test.go`, `order_test.go` — unit tests with compile-time interface assertions (`var _ providers.OrderProvider = (*Provider)(nil)`).

Key contracts to satisfy:

- **`Name()` vs `DisplayName()`:** `Name()` returns the lowercase CLI/config/rule identifier (for example, `"homedepot"`). `DisplayName()` returns the human-readable merchant substring used by `fetchMonarchTransactions` in [`internal/application/sync/fetch.go`](../internal/application/sync/fetch.go) to filter Monarch transactions case-insensitively (for example, `"Home Depot"` matches `"THE HOME DEPOT"`).
- **Stable, globally unique deduplication keys:** `Order.GetID()` is stored as the `UNIQUE` `order_id` column in SQLite `processing_records` (queried by `IsProcessed(orderID)` across all providers, not scoped by `provider`). Ensure every returned ID is unique across retailers — prefix with `<name>-` whenever retailer order numbers could collide with another provider. If in-store receipts lack a unique order number, build a deterministic provider-prefixed composite key (see `summaryID` in [`internal/adapters/providers/homedepot/order.go`](../internal/adapters/providers/homedepot/order.go)) and skip summaries with incomplete identity rather than persisting an ambiguous key.
- **Purchase vs refund signs:** Return a positive `GetTotal()` for purchases (matched to negative Monarch charges) and a negative `GetTotal()` for returns/refunds (matched to positive Monarch credits).
- **`FetchOrders` result and partial failures:** `FetchOrders` returns a `providers.FetchResult` (`Orders` plus `PartialErrors`) and an `error`. A non-nil `error` means "no usable orders" and aborts the run. Both multi-source providers (Costco: online orders and warehouse receipts) and single-source providers with per-order detail fetches (Target, Walmart, Home Depot) put non-fatal failed lookups in `PartialErrors` when at least one usable order succeeded, wrapping the sanitized cause with `%w` so auth classification still works, and return a fatal `error` when every attempted lookup failed and no usable orders remain. Do not log partial failures at `Error` inside the provider: the orchestrator records each one in `Result.Errors`/`NonOrderErrors`, logs it once, still processes the fetched orders, and the run exits 1 (or 3 for an auth failure). Keep intentional skips (such as cancelled or `$0` orders) out of `PartialErrors`.
- **Rate limiting and retries:** Enforce request pacing and rate-limit retries inside your provider or SDK (see `waitRateLimit` in [`internal/adapters/providers/costco/provider.go`](../internal/adapters/providers/costco/provider.go) and `sleepContext` / `getOrderWithRetry` in [`internal/adapters/providers/homedepot/provider.go`](../internal/adapters/providers/homedepot/provider.go)); the orchestrator does not throttle requests for you.
- **Structured logging:** Accept a `*slog.Logger` scoped with `logging.WithSystem(base, "<name>")` from [`internal/infrastructure/logging/`](../internal/infrastructure/logging/) and log by level (`Debug`/`Info`/`Warn`/`Error`). Never log raw cookies, tokens, or credentials.

### 2. Add a Config Struct in `internal/infrastructure/config/config.go`

Add your provider's settings to `ProvidersConfig` in [`internal/infrastructure/config/config.go`](../internal/infrastructure/config/config.go) (modeled on `HomeDepotConfig`):

- Use `Enabled *bool` with an `IsEnabled()` method defaulting to `true` when omitted, plus `LookbackDays`, `MaxOrders`, optional `Owner` (or `AccountOwners` for multi-account providers), and any provider-specific settings (such as `RateLimit` or `CookieFile`).
- Wire environment variable defaults and overrides in `LoadFromEnv()` and `LoadOrEnv_WithPath()`.
- Add your provider to `ResolveTargetOwner()`, `ConfiguredOwners()`, and [`internal/infrastructure/config/owner_edit.go`](../internal/infrastructure/config/owner_edit.go) so `itemize owners`, sync, and `/api/providers` resolve owners for it.
- Add a documented block to [`config.yaml`](../config.yaml) and any environment variables to [`.env.example`](../.env.example) and [`docs/configuration.md`](configuration.md).

### 3. Register Wiring in `internal/cli/providers.go` (and Entry Points)

Wire provider construction, credential discovery, and CLI/API dispatch:

- **Factory & credential discovery:** Add `New<Name>ProviderWithLogger`, `Has<Name>Credentials`, and hook discovery into `DiscoverTargets` in [`internal/cli/providers.go`](../internal/cli/providers.go).
- **Target resolution & multi-provider sync:** Add the provider constant and resolution rules in [`internal/application/targets/targets.go`](../internal/application/targets/targets.go) and multi-target wiring in [`internal/application/sync/multi.go`](../internal/application/sync/multi.go).
- **CLI subcommand & flags:** Add the subcommand route in [`internal/cli/router.go`](../internal/cli/router.go), update [`internal/cli/sync_all.go`](../internal/cli/sync_all.go), [`internal/cli/usage.go`](../internal/cli/usage.go), [`internal/cli/doctor.go`](../internal/cli/doctor.go), [`internal/cli/status.go`](../internal/cli/status.go), [`internal/cli/owners.go`](../internal/cli/owners.go), and [`internal/cli/serve.go`](../internal/cli/serve.go) as applicable.
- **Doctor & HTTP API:** Register health/credential checks in [`internal/application/doctor/doctor.go`](../internal/application/doctor/doctor.go), add a dispatch branch for the new provider in `checkConcreteProvider` in [`internal/cli/doctor.go`](../internal/cli/doctor.go) (otherwise `itemize doctor` reports `unsupported provider`), and allow the provider in [`internal/application/service/sync_service.go`](../internal/application/service/sync_service.go) and [`internal/api/dto/sync.go`](../internal/api/dto/sync.go).

### 4. Route Through `SimpleHandler` or Add a Handler in `internal/application/sync/handlers/`

Check whether [`SimpleHandler`](../internal/application/sync/handlers/simple.go) already covers your retailer:

- **Standard one-order-to-one-transaction retailers** (such as Costco, Target, and Home Depot) need no custom handler. `Orchestrator.processOrderWithReport` in [`internal/application/sync/orchestrator.go`](../internal/application/sync/orchestrator.go) automatically routes every provider other than Walmart and Amazon to `SimpleHandler`.
- **Complex retailers** with multi-charge splitting, post-checkout driver tips, gift-card deductions, or refund consolidation need a dedicated handler under [`internal/application/sync/handlers/`](../internal/application/sync/handlers/) (see [`walmart.go`](../internal/application/sync/handlers/walmart.go) and [`amazon.go`](../internal/application/sync/handlers/amazon.go)). Wire the handler onto `Orchestrator` and add a dispatch branch in `processOrderWithReport` ([`internal/application/sync/orchestrator.go`](../internal/application/sync/orchestrator.go)) before the `SimpleHandler` fallback so the orchestrator routes your provider's orders to it.

Any custom handler must preserve the sync safety invariants documented in [deduplication-safety.md](deduplication-safety.md):

1. Skip every transaction ID already in `usedTxnIDs`, and record every transaction ID the handler claims.
2. Call `skipIfAlreadySplit` ([`internal/application/sync/handlers/already_split.go`](../internal/application/sync/handlers/already_split.go)) right after matching and before any review prompt, consolidation, or write.
3. Perform Monarch mutations through `ApplySingleTransaction` / `ApplySplitTransaction` ([`internal/application/sync/handlers/monarch_sync.go`](../internal/application/sync/handlers/monarch_sync.go)) so pre-mutation snapshots for `itemize undo` are recorded.

### 5. Test and Verify Safely

Write unit tests covering `FetchOrders`, `GetOrderDetails`, `HealthCheck`, order/item conversion, refund/cancellation edge cases, and error sanitization (see [`internal/adapters/providers/homedepot/provider_test.go`](../internal/adapters/providers/homedepot/provider_test.go) and [`order_test.go`](../internal/adapters/providers/homedepot/order_test.go)), plus config, target-discovery, and CLI routing tests.

Run the local verification suite:

```bash
go test ./internal/adapters/providers/<name>/... -v -race
go test ./... -race
make check-fmt
make lint
```

Build the binary and run safe live smoke checks (real LLM categorization, **no Monarch writes**):

```bash
go build -o itemize ./cmd/itemize/
./itemize doctor
./itemize <name> -dry-run -days 14 -verbose
```

Finally, document credential setup and provider behavior in [providers.md](providers.md), [README.md](../README.md), and (if the retailer has notable quirks) a provider-specific note like [homedepot-specifics.md](homedepot-specifics.md).
