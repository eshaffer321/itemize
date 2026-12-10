# Deduplication & Database Safety

## Overview
This document explains how the sync system prevents duplicate processing and protects your Monarch budget from corruption.

## Two-Layer Protection System

The system has **TWO independent layers** of deduplication protection:

### Layer 1: Database Tracking (Primary)
**Location:** `internal/storage/storage.go:305-309`

```go
func (s *Storage) IsProcessed(orderID string) bool {
    query := `SELECT 1 FROM processing_records WHERE order_id = ? AND status = 'success'`
    return err == nil
}
```

**What it does:**
- Tracks successfully processed orders in SQLite database
- Checks `order_id` + `status='success'` before processing
- Can be bypassed with `--force` flag

**Used at:** `processOrderWithReport` in `internal/application/sync/orchestrator.go`
```go
if !opts.Force && o.storage != nil && o.storage.IsProcessed(order.GetID()) {
    o.logger.Info("Skipping already processed order", "order_id", order.GetID())
    return false, true, nil // Skipped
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

**Limit (interrupted runs):** a Walmart or Amazon run that wrote splits but stopped before
recording the order is skipped as "transaction already has splits" on later runs. Itemize can't tell
its own unrecorded splits from splits it must not touch. Split recovery (`findStartedSplit`)
confirms its own splits only for single-transaction providers. For a Walmart order, any refund
that run hadn't reached yet is skipped too. The splits stay as written. To redo the order, remove
its splits in Monarch and sync again.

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
   o.storage.IsProcessed(order.GetID()) // Returns FALSE (no DB record)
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

Only `success` status prevents reprocessing:

| Status | Count | Will Reprocess? | Why? |
|--------|-------|----------------|------|
| `success` | 15 | ❌ No | Already successfully processed |
| `dry-run` | 16 | ✅ Yes | Was simulation only, not applied |
| `failed` | 15 | ✅ Yes | Failed, can retry |
| `no-match` | 1 | ✅ Yes | No transaction found, can retry |

**Why this design?**
- Allows retrying failed orders
- Dry-run mode doesn't mark as "processed"
- Only actual successful splits are protected

## Force Flag Behavior

The `--force` flag **bypasses Layer 1 only**:

```bash
./itemize walmart sync --force
```

**What it does:**
- ✅ Bypasses database `IsProcessed()` check (Layer 1)
- ❌ Does NOT bypass `HasSplits` check (Layer 2)

**Use case:**
- Retry an order that's marked "success" but you want to reprocess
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

## Migration to V2: Provider-Aware Deduplication

### Current Problem (V1)
```sql
-- V1 checks only order_id
SELECT 1 FROM processing_records WHERE order_id = ? AND status = 'success'
```

**Issue:** If Walmart order `123` and Costco order `123` both exist, can't distinguish them.

### Solution (V2)
```sql
-- V2 checks order_id + provider
SELECT 1 FROM processing_records_v2
WHERE order_id = ? AND provider = ? AND status = 'success'
```

**Benefits:**
- ✅ Tracks Walmart and Costco separately
- ✅ Same order ID across providers won't conflict
- ✅ More accurate deduplication

### Migration Strategy

**Existing 47 records will be migrated as:**
```sql
INSERT INTO processing_records_v2 (..., provider, ...)
SELECT ..., 'unknown', ...
FROM processing_records
```

**Why `provider='unknown'`?**
- Honest: we don't know if they were Walmart or Costco
- Safe: won't accidentally skip future orders
- Fixable: can manually update if needed

**After migration, dedupe check becomes:**
```go
// V1 (current)
o.storage.IsProcessed(order.GetID())

// V2 (provider-aware)
o.storage.IsProcessed(order.GetID(), order.GetProviderName())
```

### Handling Migrated Records

**Scenario:** Migrated record has `provider='unknown'` and `status='success'`

1. Run Walmart sync with order ID `123`
2. `IsProcessed('123', 'walmart')` checks: `order_id='123' AND provider='walmart'`
3. Finds **NO MATCH** (migrated record has `provider='unknown'`)
4. Proceeds to process order
5. **Layer 2 protects:** If transaction already split, skipped ✅

**If you want to preserve Layer 1 protection for migrated records:**
```sql
-- Update migrated records to specific provider
UPDATE processing_records_v2
SET provider = 'walmart'
WHERE provider = 'unknown' AND status = 'success';
```

## Safety Recommendations

### ✅ Safe Operations
- Delete database and re-run sync (Layer 2 protects)
- Use `--force` flag (Layer 2 still protects)
- Migrate to V2 with `provider='unknown'` (Layer 2 protects)
- Re-process `dry-run` or `failed` orders

### ⚠️ Caution Required
- Manually deleting splits in Monarch, then re-running sync
  - Layer 2 won't detect (no splits = looks processable)
  - Layer 1 will catch if DB record exists
  - Workaround: Delete DB record for that order first

### 🚫 Dangerous (Don't Do)
- Modifying `HasSplits` check in code
- Bypassing both Layer 1 and Layer 2
- Manually changing `status='success'` to `status='failed'` while splits still exist in Monarch

## Testing Deduplication

### Test 1: Database Protection
```bash
# Process an order
./itemize walmart sync --dry-run=false

# Try again (should skip)
./itemize walmart sync --dry-run=false
# Output: "Skipping already processed order"
```

### Test 2: Monarch State Protection
```bash
# Nuke database
rm monarch_sync.db

# Re-run sync
./itemize walmart sync --dry-run=false
# Output: "Transaction already has splits" (Layer 2 kicks in)
```

### Test 3: Force Flag
```bash
# Force reprocess
./itemize walmart sync --force
# Output: "Transaction already has splits" (Layer 2 still protects)
```

## Summary

**Key Takeaway:** Your budget is protected by **two independent layers**:

1. **Database tracking** - Fast, efficient, can be reset
2. **Monarch state check** - Ultimate safety net, can't be bypassed

**Even in worst case (nuked database + force flag):**
- Monarch's `HasSplits` flag prevents duplicate splits
- Your budget stays safe
- System logs skipped transactions

**For V2 migration:**
- Use `provider='unknown'` for migrated records
- Layer 2 protection ensures safety during transition
- Optionally update provider manually after migration

---

## Refactoring History: Single-Category Fix (2024-10-13)

### Problem Fixed
**OLD behavior (WRONG):**
- Single-category orders created 2 fake splits (including 1¢ "Rounding adjustment")
- Lines 379-434 in old orchestrator.go contained the hack
- Every grocery-only order would get: Main split + 1¢ tax split (or fake adjustment)

**NEW behavior (CORRECT):**
- Single-category orders: Use `Transactions.Update()` to set category + notes (NO splits)
- Multi-category orders: Use `Transactions.UpdateSplits()` to create proper splits
- No more fake splits or 1¢ hacks

### Implementation Details
Created new **Splitter package** (now `internal/domain/splitter/`):
- `SplitOrder()`: Categorizes the items once and returns a `SplitResult`: `Splits` for a
  multi-category order, or `CategoryID`/`CategoryName`/`Notes` and no splits for a
  single-category, unassigned, or mixed mapped+unassigned order
- `BuildSplitResult()`: Re-splits already-categorized items without another AI call (review
  edits, deferred consolidation)

Originally this was `CreateSplits()` + `GetSingleCategoryInfo()`, with a per-order
categorization cache on the shared `Splitter` to avoid a second AI call. The stateless
`SplitOrder()` replaced both (#225).

**Orchestrator changes** (`internal/sync/orchestrator.go:121-206`):
- Handles both single and multi-category paths
- Removed 164-line `createSplits()` method
- Added nil check for test compatibility

### Test Coverage Status

#### ✅ Completed Tests (Splitter Package)
- `TestSplitter_TwoCategories` - Basic 2-way split
- `TestSplitter_ThreeCategories` - 3+ categories with tax distribution
- `TestSplitter_NegativeAmount` - Returns/refunds (positive amounts)
- `TestSplitter_ItemDetailsInNotes` - Quantity formatting (x2, x3)
- `TestSplitter_RoundingAdjustment` - Splits sum to transaction amount
- `TestSplitter_RoundingAdjustment_LargeDiscrepancy` - Handles awkward tax rates

**Coverage:** 75% (internal/splitter)

#### ⚠️ Skipped Tests (Orchestrator Integration)

The following tests in `internal/sync/orchestrator_test.go` need updating:

1. **`TestOrchestrator_processOrder`** (line 19)
   - Status: SKIP
   - Reason: "Requires mocking Monarch client and categorizer"
   - **Needs:** Mock splitter + Monarch client, test both Update() and UpdateSplits() paths

2. **`TestOrchestrator_MatchesTransactions`** (line 294)
   - Status: SKIP
   - **Needs:** Test transaction matching with ±1¢ and ±3 days tolerance

3. **`TestOrchestrator_CreatesCorrectSplits`** (line 306)
   - Status: SKIP
   - **Needs:** End-to-end split creation test for both single/multi-category

4. **`TestOrchestrator_HandlesAlreadyProcessed`** (line 317)
   - Status: SKIP
   - **Needs:** Test idempotency with storage and HasSplits checks

5. **`TestOrchestrator_MaxOrders`** (line 327)
   - Status: SKIP
   - **Needs:** Test MaxOrders limit enforcement

6. **`TestOrchestrator_Integration`** (line 336)
   - Status: SKIP
   - **Needs:** Full end-to-end test (consider VCR/replay for API calls)

### Manual Testing Checklist
Before marking refactoring complete, manually test:
- [ ] Single-category Walmart order (should Update, not split)
- [ ] Multi-category Walmart order (should create 2+ splits)
- [ ] Multi-category Costco order (3+ categories)
- [ ] Return/refund (positive amount)
- [ ] Order with quantity > 1 items (verify notes formatting)
- [ ] Dry-run mode
- [ ] Re-run on already processed order (verify idempotency)

### Future Enhancements
- Add "repair" mode to consolidate old fake splits
- Track split creation method in storage (v1 hack vs v2 proper)
- Add metrics: single-category % vs multi-category %
