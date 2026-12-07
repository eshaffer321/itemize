# Categorization Feedback & Cache

[Back to README](../README.md) · [Configuration & CLI Reference](configuration.md) · [Troubleshooting](troubleshooting.md)

**Jump to:** [Item category cache](#item-category-cache) · [Interactive review](#interactive-review) · [`itemize learn`](#itemize-learn)

How `itemize` caches item categories and learns from corrections. Deterministic `categorizer.rules` in `config.yaml` always run first; cached entries in `monarch_sync.db` run next and carry a `source` ranked **`user > learned > llm`** so a lower-ranked write never overwrites a higher-ranked one.

---

## Item category cache

`itemize` persists resolved item-to-category mappings in SQLite (`monarch_sync.db`) so recurring items skip repeat LLM calls on future orders.

```bash
itemize cache list                       # show up to 200 cached mappings
itemize cache list -limit 500            # raise the output limit
itemize cache list milk                  # filter cached items by substring
itemize cache delete "dog food"          # delete matching cached items
itemize cache clear                      # delete all cached items
itemize cache suggest-rules              # suggest config.yaml rules from user/learned items
```

- Pass `-no-cache` on any sync command to bypass reading the cache for a single run, or set `categorizer.cache_enabled: false` in `config.yaml` to disable caching globally.
- During normal sync output, confirmed (`user` / `learned`) and high-confidence `llm` cache hits print `[cache]`, while unconfirmed low-confidence `llm` cache hits retain their confidence, print `[cache:llm, review · XX%]`, and continue triggering `-review-low` and Monarch `NeedsReview` until confirmed. Legacy `llm` rows created before confidence tracking (`confidence IS NULL`) are automatically re-scored on encounter via the configured LLM backend until a usable scored decision is cached (or fall back to the cached category and print `[cache:llm, review]` without a fake `0%` when running offline, in `rules-only` mode, or when a rescore returns no usable category). `[user]` prints inline when you reassign an item during an active `-interactive` session. `itemize cache list` shows both `SOURCE` and `CONFIDENCE` (`confirmed` for `user`/`learned`, the numeric score for `llm`, and `[review]` for low-confidence or legacy `unknown` `llm` entries).
- **Few-shot LLM examples:** Confirmed `user` and `learned` cache entries whose Monarch categories remain active are automatically selected by token similarity (capped at `15` per prompt by default, configurable via `categorizer.max_few_shot_examples` in `config.yaml`, `0` to disable) and injected as few-shot examples when categorizing new or slightly renamed items.
- **Rule promotion (`suggest-rules`):** `itemize cache suggest-rules [-min-hits 2] [-limit 25]` scans `user` and `learned` entries not already covered by `categorizer.rules` and outputs copy-pasteable YAML `contains` (for conflict-free shared phrases) and `exact` rules.

---

## Interactive review

Pause during any sync before Monarch is modified so you can inspect splits, reassign items, skip an order, or stop early:

```bash
itemize walmart -interactive -days 14
itemize costco -review-low -days 7
itemize amazon -account default -dry-run -interactive
```

| Flag | Default | Meaning |
| :--- | :--- | :--- |
| `-interactive` | `false` | Prompt before writing every matched order or refund |
| `-review-low` | `false` | Prompt only when an order has an LLM item with confidence `< 0.75` |
| `-dry-run -interactive` | — | Preview-only for Monarch (no API writes, no processed record), while still allowing `[e]dit` overrides to be saved to `item_category_cache` |

Requires an interactive terminal on `stdin` (fails fast before any provider or Monarch fetch if `stdin` is not a TTY).

### Actions at the prompt

- **`[a]pprove`** — Write the shown category/splits to Monarch (and persist any approved overrides after the write succeeds).
- **`[e]dit`** — Select item numbers/ranges (`1,3-5`), search categories by substring, fuzzy subsequence (`grcs` -> `Groceries`), number, or `?` for a full list, and re-run pure split + proportional tax calculation (`splitter.BuildSplitResult`) without calling the LLM again. Items sharing the same normalized name in the order move together. Prompts `[Y/n]` to save as `source = "user"` (warns and defaults to `[y/N]` if a `categorizer.rules` rule shadows that item).
- **`[s]kip`** — Leave Monarch untouched, release the matched transaction(s), roll back fresh LLM cache guesses from this order, and leave the order unprocessed so the next run picks it up. Multi-shipment Walmart/Amazon orders defer consolidation until approval, so skipping never leaves merged/deleted transactions behind.
- **`[q]uit`** — Skip the current order and stop before remaining orders (and before the Amazon returns phase), printing a clean summary. EOF on `stdin` is treated as quit, never approval.

---

## `itemize learn`

Detects categories you changed in Monarch after `itemize` wrote them and stores them in the item-to-category cache as `learned`. Requires `MONARCH_COOKIE`; no LLM key is needed.

```bash
itemize learn -dry-run                       # preview only
itemize learn -days 14 -provider costco      # scan 14 days, one provider
itemize learn -yes                           # no prompt (needed without a TTY)
itemize learn -include-multi-item            # opt in to whole-order evidence
```

| Flag | Default | Meaning |
| :--- | :--- | :--- |
| `-days` | `30` | Look back over orders processed in the last N days |
| `-dry-run` | `false` | Print proposals; write nothing |
| `-provider` | all | `walmart`, `costco`, `amazon`, `target`, `homedepot` |
| `-yes` | `false` | Skip the `[y/N]` prompt. Without a terminal and without `-yes` (or `-dry-run`) the command errors before any network call |
| `-include-multi-item` | `false` | Also learn when a whole multi-item order/split was recategorized |

### How detection works

For recent successful, non-dry-run records, `itemize learn` batch-queries Monarch transactions across the date window (`Transactions.Query().Between(...)` with pagination), falling back to `GetTransaction` only for out-of-window or deleted IDs and calling `GetSplits` only for split transactions (up to 4 concurrent lookups).

- **Single-category orders:** If the transaction's category differs from the recorded one, every item in the order maps to the new category. Multi-item orders are skipped by default because recategorizing a whole order doesn't prove what you meant for each item.
- **Split orders:** Current splits are matched to recorded splits by amount (`±$0.01`, sign-agnostic so refunds work) and the item lines in the split notes. Matches must be unique; a changed split count, ties, or unmatched splits skip the whole order (`ambiguous_resplit`). A split whose category changed teaches its items.

### Safeguards (idempotence)

Running `learn` twice yields nothing the second time. Proposals are skipped when:

| Reason | Meaning |
| :--- | :--- |
| `transaction_deleted` | Transaction gone (404) or no transaction recorded |
| `pending` | Transaction not posted yet |
| `category_excluded` | New category is income/transfer, disabled, or in `categorizer.exclude_categories` |
| `ambiguous_resplit` | You re-split the transaction in a way `itemize` cannot map back |
| `multi_item_single_category` | See `-include-multi-item` |
| `unchanged` | Category still matches what `itemize` wrote |
| `rule_conflict` | A `categorizer.rules` entry already decides this item (rules beat the cache) |
| `already_learned` | Cache already has this category, or a learned entry newer than the order |
| `manual_override_exists` | A `user` cache entry exists (any age); never overwritten |
| `conflicting_evidence` | Several orders disagree for one item; only the most recent order's proposal is kept (ties drop all) |
| `fetch_failed` | Monarch lookup failed for that order (others continue) |
| `no_recorded_category` | Old record without a recorded category/items |

Writes use an atomic preserving upsert, so even if a user override appears between preview and apply it is not clobbered.
