# Logging

Itemize separates **human-facing CLI reports (`stdout`)** from **diagnostic logs (`stderr` and optional log files)** using Go's `log/slog`.

## Stream Separation

| Stream | Purpose | Default Level |
| --- | --- | --- |
| `stdout` | Human-facing sync report or machine-readable JSON (`amazon returns`, `target orders`) | Always clean |
| `stderr` | Diagnostic logs (Maven-style by default) | `WARN` in CLI, `DEBUG` with `-verbose`, `INFO` in `itemize serve` |
| `file_path` (e.g. `monarch_sync.log`) | Persistent structured log (`0600`, uncolored) | `cfg.Level` (default `INFO`), `DEBUG` with `-verbose` |

Because all logs go to `stderr`, piping or capturing `stdout` (for example `./itemize costco -dry-run -days 14 -verbose 2>/dev/null` or `./itemize amazon returns | jq`) never mixes diagnostic output with reports or JSON.

## Format

### Maven Format (Default for Console)

```text
[LEVEL] [SYSTEM] [HH:MM:SS] message key=value key=value
```

Examples:

```text
[INFO] [sync] [20:40:56] Starting sync provider=Costco lookback_days=17
[INFO] [costco] [20:40:57] Fetching online orders start_date=2025-09-30
[WARN] [sync] [20:41:22] No matching transaction found order_id=21134300600532510011111
[ERROR] [storage] [20:42:15] Failed to save record error="database locked"
```

Values containing spaces, quotes, tabs, or newlines (such as debug-level GraphQL queries), as well as empty strings, are quoted and escaped onto a single line. Grouped attributes from `WithGroup` or `slog.Group` use dotted key prefixes (for example, `order.id=123`).

### JSON Format

Setting `format: json` in `config.yaml` (or `LOG_FORMAT=json` in the environment) uses `slog.NewJSONHandler`:

- In CLI commands (`itemize walmart`, `itemize costco`, etc.), `config.yaml`'s `format` applies to `file_path` (`monarch_sync.log`), while `stderr` stays Maven-styled unless `LOG_FORMAT=json` is explicitly set in the environment.
- In `itemize serve`, `config.yaml`'s `format` applies to both `stderr` and `file_path`.

## Colors

Console Maven logs are **automatically colored** only when the output writer is a terminal (TTY) and `NO_COLOR` is not set:

- **INFO**: Cyan
- **WARN**: Yellow
- **ERROR**: Red
- **DEBUG**: Gray
- **Timestamps**: Gray

Colors are automatically disabled when piping/redirecting `stderr`, when `NO_COLOR` is set, and **always** disabled for `file_path` log files.

## System Prefixes

Each component derives a child logger from the root logger using `logging.WithSystem(root, name)` (which attaches `"system", name`):

- `[sync]` — Orchestrator and handlers
- `[costco]` — Costco provider and `costco-go` client
- `[walmart]` — Walmart provider and `walmart-client-go` client
- `[amazon]` — Amazon provider and `amazon-go` client
- `[target]` — Target provider and `target-go` client
- `[homedepot]` — Home Depot provider and `homedepot-go` client
- `[monarch]` — Monarch API client (`monarch-go`)
- `[storage]` — SQLite storage and migrations
- `[api]` — HTTP server (`itemize serve`)

All provider clients (`costco-go`, `walmart-client-go`, `amazon-go`, `target-go`, `homedepot-go`) and `monarch-go` accept our `*slog.Logger` directly, so downstream HTTP/auth logs stay under the same level filtering, `stderr` routing, and shared log file.

## Configuration

Logging is configured in `config.yaml` and/or environment variables:

```yaml
observability:
  logging:
    level: info           # debug, info, warn, error
    format: text          # text (or maven alias) or json
    file_path: monarch_sync.log
```

Environment variables override `config.yaml` values when explicitly set:

```bash
LOG_LEVEL=debug   # overrides console and file level
LOG_FORMAT=json   # overrides console and file format
NO_COLOR=1        # disables ANSI colors in CLI reports and Maven logs
```

### Verbosity Control

```bash
# Default CLI run: clean report on stdout, WARN+ on stderr, INFO+ in monarch_sync.log
./itemize costco -dry-run -days 14

# Verbose CLI run: full report on stdout, DEBUG+ on stderr and monarch_sync.log
./itemize costco -dry-run -days 14 -verbose

# Clean stdout report with debug logs redirected to a file
./itemize costco -dry-run -days 14 -verbose 2>debug.log

# Override level or format explicitly via env
LOG_LEVEL=info ./itemize costco -dry-run -days 14
LOG_FORMAT=json ./itemize costco -dry-run -days 14 -verbose
```

## Architecture & API

`cmd/itemize/main.go` and `internal/cli/serve.go` construct a single root `*slog.Logger` at process startup, register it via `slog.SetDefault(root)`, defer `logging.CloseLogFile()`, and derive all component loggers from it:

```go
import "github.com/eshaffer321/itemize/internal/infrastructure/logging"

root := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
defer logging.CloseLogFile()
slog.SetDefault(root)

syncLogger := logging.WithSystem(root, "sync")
monarchLogger := logging.WithSystem(root, "monarch")
```

Key pieces in `internal/infrastructure/logging/`:

- `CLIOptions(cfg, verbose)` / `ServeOptions(cfg, verbose)` — build `Options` with independent console and file levels/formats.
- `NewLoggerWithOptions(opts)` — tees console (`stderr` by default) and an optional uncolored file sink through `teeHandler`, sharing a single mutex-protected file descriptor per path (`CloseLogFile()` flushes and closes open handles at shutdown).
- `MavenHandler` (`NewMavenHandler` / `NewPlainMavenHandler`) — custom `slog.Handler` with per-writer TTY + `NO_COLOR` detection, `[SYSTEM]` prefix extraction, `slog.LogValuer` resolution, dotted group prefixes, and single-line quoting/escaping of values with spaces, quotes, or control characters.
- `PromoteMessageToWarn(logger, substr)` — targeted handler wrapper used for `target-go` so long-running session-renewal waits remain visible at default CLI `WARN` verbosity.

## Best Practices

1. **Derive from the root logger** — Use `logging.WithSystem(root, "component")` rather than opening new loggers per call.
2. **Log by level, never `if verbose`** — `-verbose` lowers the handler threshold to `DEBUG`; let `slog` filter.
3. **Use structured key=value attributes**:
   ```go
   logger.Debug("Matched transaction", "order_id", orderID, "transaction_id", txID)
   ```
4. **Never log credentials** — Keep cookies, tokens, and API keys out of log attributes. Note that `monarch_sync.log` is created with `0600` permissions because `DEBUG` logs may include transaction amounts and GraphQL payloads.
