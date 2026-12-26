# Deduplication & Database Safety

## Overview
This document explains how the sync system prevents duplicate processing and protects your Monarch budget from corruption.

## Two-Layer Protection System

The system has **TWO independent layers** of deduplication protection:

### Layer 1: Database Tracking (Primary)
**Location:** `IsProcessed` in `internal/infrastructure/storage/sqlite.go`

```go
func (s *Storage) IsProcessed(orderID string) (bool, error) {
	var count int
	query := `SELECT COUNT(*) FROM processing_records WHERE order_id = ? AND dry_run = 0 AND status = 'success'`
	if err := s.db.QueryRow(query, orderID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}
```

**What it does:**
- Tracks successfully processed live orders in SQLite (`dry_run = 0` and `status = 'success'`)
- Ignores `dry-run`, `pending`, and `failed` attempts so simulations and failures remain retryable
- Returns SQL read errors so callers fail closed instead of treating a failed lookup as "not processed"
- Can be bypassed with the `-force` flag (except for contested orders whose transaction ownership is ambiguous)

**Used at:** `processOrderWithReport` in `internal/application/sync/orchestrator.go` (and `processAmazonReturns` in `internal/application/sync/amazon_returns.go`, which taints any same-amount refund group when a member's lookup errors)
```go
if (!opts.Force || contested) && o.storage != nil {
	// Reconcile stored pending/posted transaction state first...
	processed, err := o.storage.IsProcessed(order.GetID())
	if err != nil {
		// Fail closed with OutcomeError
		return false, false, &r, fmt.Errorf("check processing status: %w", err)
	}
	if processed {
		o.logger.Debug("Skipping already processed order", "order_id", order.GetID())
		return false, true, &r, nil
	}
}
```

### Layer 2: Monarch Transaction State (Safety Net)
**Location:** `skipIfAlreadySplit` in `internal/application/sync/handlers/already_split.go`

```go
if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, matchedTxns...); skip != nil {
    return skip, nil // Skipped: "transaction already has splits"
}
```

**What it does:**
- Checks if any matched Monarch transaction already has splits applied
- Every handler (Simple, Walmart, Amazon) calls it right after matching, **before** claiming,
  interactive review, consolidating multi-charge orders, or writing anything. That includes
  Walmart's aggregate fallback, the resume of an unfinished merge (Walmart and Amazon), and refund
  credits.
- This check happens **even if database tracking is missing**
- Cannot be bypassed, not even with `-force` (built-in safety)
- Only the split transaction stays reserved for the run, except for an unfinished merge (Walmart
  and Amazon). Its recorded transactions, and the order's active `order_transactions` rows, are
  held from other orders from the start of every sync, before replacements are inferred, until
  the merge is finished (`holdUnfinishedMerges`); a pending one that posted since is held under
  its posted ID too. There the merged transaction stays reserved along with the charges the failed sync
  recorded as undeleted, or, when nothing was recorded, the transactions that match the merge
  note's other charges by amount and date. Itemize also logs a warning naming them as possible
  leftovers: a deletion that failed earlier can leave a charge counted twice next to the merged
  amount, so check each in Monarch before deleting it. Itemize won't clean up a set with splits.
  The orchestrator marks the split transaction (`markSkippedSplit`) so that, if a Costco, Target
  or Home Depot order made those splits, it can still recover them
- A Walmart order whose purchase is already split skips its refunds too. A split refund credit
  is skipped on its own and leaves the purchase alone.

**When it fires:** Monarch's transaction list often leaves out a split transaction's parent and
returns only the split rows, which itemize filters out. When that happens a previously split
order finds no match and is reported as unmatched instead of "transaction already has splits".
Either way nothing is written. Layer 2 catches the cases where Monarch does list the parent with
`HasSplits: true`.

**Limit (interrupted runs):** split recovery (`findStartedSplit`) confirms `itemize`'s own
unrecorded splits for single-transaction providers, for Amazon/Walmart orders whose recorded
unfinished merge has no undeleted leftovers left, and for single-transaction Amazon/Walmart orders
with a single active `matched` snapshot. It still skips multi-snapshot orders and merges with
undeleted leftovers. For a single-transaction Walmart order that also has refund charges
(`GetRefundCharges`), recovery still confirms the splits, finishes any pending split metadata
(`NeedsReview`, owner, tags), reserves the transaction, and reports an error leaving the order
unfinalized instead of marking it `success` and silently skipping inline refunds; remove the splits in
Monarch and sync again to redo both purchase and refunds.

**Limit:** an order whose items all fall in one category is applied as a category change, not
splits, so its transaction has `HasSplits: false`. Re-running it after a database reset re-applies
the same category and notes; it does not create splits.

**Tests:** `internal/application/sync/handlers/already_split_test.go` and
`TestSimpleHandler_ProcessOrder_TransactionAlreadyHasSplits_Skipped`.

## What Happens If You Nuke the Database?

### Scenario: Delete `monarch_sync.db` and Re-run Sync

**Step-by-step trace:**

1. **Fetch Orders**
   - System fetches last 14 days of Walmart/Costco orders
   - Includes previously processed orders

2. **Database Check (Layer 1) - FAILS**
   ```go
   o.storage.IsProcessed(order.GetID()) // Returns (false, nil) (no DB record)
   ```
   - ❌ Layer 1 protection is gone
   - System proceeds to next step

3. **Match Transaction**
   - Matches order to Monarch transaction by date/amount
   - Finds the same transaction that was split before

4. **HasSplits Check (Layer 2) - SUCCEEDS** ✅
   ```go
   skipIfAlreadySplit(...) // finds HasSplits: true on a matched transaction
   // → Skipped: "transaction already has splits"
   ```
   - ✅ Layer 2 protection kicks in
   - **Transaction is skipped**
   - **No duplicate splits created**
   - **Budget stays safe**

### Result: Your Budget is Safe

Even with a nuked database, **Layer 2 protects you** because:
- Monarch API returns `HasSplits: true` for already-split transactions
- System checks this **before** attempting to create splits
- Already-split transactions are automatically skipped

## Status Tracking in Database

Only live (`dry_run = 0`) `success` rows satisfy `IsProcessed()`, while `provisional` rows stay tracked by `TransactionClaims` and are reconciled until their pending Monarch transaction posts:

| Status | `dry_run` | Will Reprocess? | Why? |
|--------|-----------|-----------------|------|
| `success` | `0` | ❌ No | Already successfully processed and verified |
| `provisional` | `0` | Reconciled | Synced against a pending transaction; checked on later syncs until it posts and finalizes to `success` |
| `pending` | `0` | ✅ Yes | Awaiting Monarch charge or bank feed; retried on later syncs. Active (non-superseded) `role = 'refund'` rows stay claimed in `TransactionClaims` without marking the parent order synced |
| `failed` | `0` | ✅ Yes | Processing failed; retried on later syncs. Active (non-superseded) `role = 'refund'` rows stay claimed in `TransactionClaims` without marking the parent order synced |
| `dry-run` | `1` | ✅ Yes | Simulation only, never blocks real syncs or overwrites live `success`/`provisional` rows |

**Why this design?**
- Allows retrying failed and awaiting-charge orders automatically
- Dry-run runs never mark an order as processed or overwrite an existing live `success`/`provisional` record
- Only live (`dry_run = 0`) `success`/`provisional` records prevent future runs (including `-dry-run`) from reprocessing an order or mark an order synced in `prepareClaims` / `expectedCharges()`; live `pending`/`failed` records claim only their active (non-superseded) `role = 'refund'` rows so already-written refund credits cannot be stolen across retries

## Force Flag Behavior

The `-force` flag **bypasses Layer 1 only** (and never decides contested ownership):

```bash
./itemize walmart -force
```

**What it does:**
- ✅ Bypasses database `IsProcessed()` check (Layer 1)
- ❌ Does NOT bypass `HasSplits` check (Layer 2)
- ❌ Does NOT claim another order's transaction or decide contested orders

**Use case:**
- Retry an order that's marked `success` when you want to reprocess it (for example, after removing splits in Monarch)
- Layer 2 still prevents duplicate splits on already-split transactions

## Transaction Ownership

Each Monarch transaction belongs to at most one synced order. The exception is an Amazon refund group: its returns share a set of identical credits. An order can own several transactions, such as a purchase and its refund credits.

SQLite records what each order owns in `processing_records.transaction_id` and in the `order_transactions` rows without a `superseded_at` time. `itemize history <order-id>` marks the others as superseded.

Every sync first finds out where the transactions of synced orders are now, since a pending transaction can post under a new ID. Only then does it match new orders, using transactions that no other order owns. `-force` lets an order give up its own transactions, never another order's. If `-force` moves an order to a different transaction, the earlier one keeps its category, notes and splits. `itemize undo <order-id>` restores both, unless another order owns the earlier one by then. If the order was first synced before itemize kept snapshots, undo does not restore the earlier one: correct it in Monarch yourself.

Some orders need your help. The sync leaves their transactions unchanged and prints the command to run:

| Message | Meaning | Fix |
|---------|---------|-----|
| `its pending transaction posted as ..., which order X already took` | X was matched to this order's transaction | `itemize undo X`, then sync again |
| `its pending transaction posted as ..., and so did that of order X` | Monarch moved both orders' pending transactions to the same posted one | `itemize undo` the order it does not belong to, then sync again. Undo leaves the posted transaction unchanged, and the next sync writes the other order's categorization to it |
| `transaction ... is also recorded for order X` | An earlier version matched both orders to it | `itemize undo` both orders, then sync again |
| `pending replacement is ambiguous` | Several posted transactions fit equally well | Run every `itemize undo` command shown, then sync again. If the message says the order cannot match again, categorize the right transaction in Monarch |
| `... may belong to it or to order X` | The pending transaction is gone, and its replacement fits the new order X as well or better | Wait for the other charge to post. If X will never post, run a sync without `-dry-run` that includes X, then `itemize unmatched dismiss X`. If this order was canceled, `itemize undo` it, then run `itemize <provider> -order-id X` (with `-account` if X is in another account). Walmart has no `-order-id`, and Costco takes only warehouse receipts: for those, run `itemize walmart -days N` or `itemize costco -days N` with `N` reaching back to X's order date. |
| `... may belong to it or to order X, whose transaction is gone too` | One posted transaction fits two orders equally well | Wait for the other charge to post. If one of the orders was canceled, `itemize undo` that one, then sync again |
| `... is assumed to have replaced it` | The pending transaction is gone, and one posted transaction fits. Nothing is written to it | Nothing, if that is right. Otherwise `itemize undo` this order, then sync again |
| `previously matched transaction missing in Monarch; if canceled or changed` | The recorded transaction is gone and no posted replacement fits | Wait, or `itemize undo` this order and sync again |

Accounts are synced one after the other, so an order is compared only with new orders that the sync has fetched so far and those that `itemize unmatched` lists. For an order that was not fetched, only its total or single expected charge is compared, so an order paid in several charges can be missed. If several pending transactions of the same amount disappear within days of each other, one of their orders can still take the transaction of a new order or of another one of them. Check such orders in Monarch yourself. An order that holds transactions back can be listed under more than one account.

Until such an order is settled, transactions that may be its replacement are kept from other orders. The sync lists the order for that reason even if it is outside the `-days` window or in another account.

`-force` does not decide which of several orders a transaction belongs to. It reports those orders instead of matching them again.

Use a `-days` window that reaches back to the orders. `itemize undo` never changes a transaction that another order owns.

## Safety Recommendations

### ✅ Safe Operations
- Use `-force` flag (Layer 2 still protects already-split parent transactions, and other orders' claimed transactions stay protected)
- Re-process `dry-run`, `pending`, or `failed` orders

### ⚠️ Caution Required
- Deleting `monarch_sync.db` and re-running sync:
  - Always back up `monarch_sync.db` first so you can restore it if needed
  - Layer 2 protects already-split parent transactions, but resetting SQLite clears `TransactionClaims` ownership for unsplit single-category transactions (a later order with the same amount and date window could match an unsplit transaction), `item_category_cache`, and `itemize undo` snapshots
- Manually deleting splits in Monarch, then re-running sync:
  - Layer 2 won't detect (no splits = looks processable)
  - Layer 1 will still skip if the DB record has `status = 'success'`
  - Preferred recovery: use `itemize undo <order-id>` or re-sync with `-force`

### 🚫 Dangerous (Don't Do)
- Modifying the `HasSplits` check in code
- Bypassing both Layer 1 and Layer 2
- Manually changing `status = 'success'` to `status = 'failed'` while splits still exist in Monarch

## Testing Deduplication

### Test 1: Database Protection
```bash
# Process an order
./itemize walmart -days 14

# Run again (already-processed orders are skipped by Layer 1)
./itemize walmart -days 14 -verbose
```

### Test 2: Monarch State Protection (Isolated Database)
Run against a temporary directory and SQLite path so your live database (and any scheduled sync jobs) are never touched:
```bash
bin="$PWD/itemize"
if tmpdir="$(mktemp -d)"; then
  (cd "$tmpdir" && MONARCH_DB_PATH="$tmpdir/test.db" "$bin" walmart -dry-run -days 14 -verbose)
  rm -rf "$tmpdir"
fi
```
> If `itemize` is installed on your `PATH`, replace `"$bin"` with `itemize`. If your setup uses `config.yaml` (either `./config.yaml` or `~/.itemize/config.yaml`), copy it into `$tmpdir` and point `storage.database_path` at `$tmpdir/test.db` before running — an explicit `storage.database_path` in `~/.itemize/config.yaml` overrides `MONARCH_DB_PATH`. Transactions that Monarch returns with `HasSplits: true` are skipped by Layer 2.

### Test 3: Force Flag
```bash
# Force reprocess (Layer 2 still skips already-split transactions)
./itemize walmart -force -dry-run -days 14 -verbose
```

## Summary

**Key Takeaway:** Your budget is protected by **two independent layers**:

1. **Database tracking** — Fast, tracks `success` and `provisional` records plus per-order transaction ownership in `order_transactions` (including active `role = 'refund'` rows on live `pending`/`failed` mixed orders). Resetting the database clears transaction claims, the item category cache, and undo snapshots.
2. **Monarch state check** — Built-in safety net (`skipIfAlreadySplit`) that skips matched transactions with `HasSplits: true` and cannot be bypassed with `-force`.
