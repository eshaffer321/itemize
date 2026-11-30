# Categorization Feedback

How itemize learns from corrections. Cache entries carry a `source`, ranked
**user > learned > llm**; a lower-ranked write never replaces a higher-ranked entry,
and deterministic `categorizer.rules` in `config.yaml` always run before the cache.

## Interactive Review (`-interactive` / `-review-low`)

Pause during any provider sync before Monarch is modified so you can inspect splits,
reassign items, skip an order, or stop early:

```bash
itemize walmart -interactive -days 14
itemize costco -review-low -days 7
itemize amazon -account main -dry-run -interactive
```

| Flag | Default | Meaning |
|------|---------|---------|
| `-interactive` | false | Prompt before writing every matched order or refund |
| `-review-low` | false | Prompt only when an order has an LLM item with confidence `< 0.75` |
| `-dry-run -interactive` | — | Preview-only for Monarch (no API writes, no processed record), while still allowing `[e]dit` overrides to be saved to `item_category_cache` |

Requires an interactive terminal on `stdin` (fails fast before any provider or Monarch fetch if `stdin` is not a TTY).

### Actions at the prompt

- **`[a]pprove`** — Write the shown category/splits to Monarch (and persist any approved overrides after the write succeeds).
- **`[e]dit`** — Select item numbers/ranges (`1,3-5`), search categories by substring, fuzzy subsequence (`grcs` → `Groceries`), number, or `?` for a full list, and re-run pure split + proportional tax calculation (`splitter.BuildSplitResult`) **without** calling the LLM again. Items sharing the same normalized name in the order move together. Prompts `[Y/n]` to save as `source = "user"` (warns and defaults to `[y/N]` if a `categorizer.rules` rule shadows that item).
- **`[s]kip`** — Leave Monarch untouched, release the matched transaction(s), roll back fresh LLM cache guesses from this order, and leave the order unprocessed so the next run picks it up. Multi-shipment Walmart/Amazon orders defer consolidation until approval, so skipping never leaves merged/deleted transactions behind.
- **`[q]uit`** — Skip the current order and stop before remaining orders (and before the Amazon returns phase), printing a clean summary. EOF on `stdin` is treated as quit, never approval.

## `itemize learn`

Detects categories you changed in Monarch after itemize wrote them and stores them
in the item→category cache as `learned`. Requires `MONARCH_COOKIE`; no LLM key.

```bash
itemize learn -dry-run                       # preview only
itemize learn -days 14 -provider costco      # scan 14 days, one provider
itemize learn -yes                           # no prompt (needed without a TTY)
itemize learn -include-multi-item            # opt in to whole-order evidence
```

| Flag | Default | Meaning |
|------|---------|---------|
| `-days` | 30 | Look back over orders processed in the last N days |
| `-dry-run` | false | Print proposals; write nothing |
| `-provider` | all | `walmart`, `costco`, `amazon`, `target` |
| `-yes` | false | Skip the `[y/N]` prompt. Without a terminal and without `-yes` (or `-dry-run`) the command errors before any network call |
| `-include-multi-item` | false | Also learn when a whole multi-item order/split was recategorized |

### How detection works

For recent successful, non-dry-run records, `itemize learn` batch-queries Monarch
transactions across the date window (`Transactions.Query().Between(...)` with
pagination), falling back to `GetTransaction` only for out-of-window or deleted IDs
and calling `GetSplits` only for split transactions (up to 4 concurrent lookups).

- **Single-category orders**: if the transaction's category differs from the
  recorded one, every item in the order maps to the new category. Multi-item orders
  are skipped by default because recategorizing a whole order doesn't prove what
  you meant for each item.
- **Split orders**: current splits are matched to recorded splits by amount (±\$0.01,
  sign-agnostic so refunds work) **and** the item lines in the split notes. Matches
  must be unique; a changed split count, ties or unmatched splits skip the whole
  order (`ambiguous_resplit`). A split whose category changed teaches its items.

### Safeguards (idempotence)

Running `learn` twice yields nothing the second time. Proposals are skipped when:

| Reason | Meaning |
|--------|---------|
| `transaction_deleted` | Transaction gone (404) or no transaction recorded |
| `pending` | Transaction not posted yet |
| `category_excluded` | New category is income/transfer, disabled, or in `categorizer.exclude_categories` |
| `ambiguous_resplit` | You re-split the transaction in a way we can't map back |
| `multi_item_single_category` | See `-include-multi-item` |
| `unchanged` | Category still what itemize wrote |
| `rule_conflict` | A `categorizer.rules` entry already decides this item (rules beat the cache) |
| `already_learned` | Cache already has this category, or a learned entry newer than the order |
| `manual_override_exists` | A `user` cache entry exists (any age); never overwritten |
| `conflicting_evidence` | Several orders disagree for one item; only the most recent order's proposal is kept (ties drop all) |
| `fetch_failed` | Monarch lookup failed for that order (others continue) |
| `no_recorded_category` | Old record without a recorded category/items |

Writes use an atomic "preserving" upsert, so even if a user override appears
between preview and apply it is not clobbered.
