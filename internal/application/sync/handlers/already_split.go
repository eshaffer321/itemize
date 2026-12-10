package handlers

import (
	"log/slog"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// skipIfAlreadySplit enforces dedup layer 2 (docs/deduplication-safety.md):
// itemize never consolidates, reviews or rewrites a Monarch transaction that
// already carries splits, not even with -force. Handlers call it right after
// matching and before claiming, reviewing, consolidating or writing.
//
// It returns nil when no transaction is split. Otherwise it reserves only the
// first split transaction for this run (unsplit siblings stay free, as with a
// single-transaction match) and returns the skip result for it. A caller whose
// other transactions are already this order's, such as an interrupted merge,
// reserves those itself.
func skipIfAlreadySplit(logger *slog.Logger, orderID string, used map[string]bool, txns ...*monarch.Transaction) *ProcessResult {
	tx := firstSplit(txns)
	if tx == nil {
		return nil
	}
	used[tx.ID] = true
	if logger != nil {
		logger.Debug("Transaction already has splits; leaving the order alone",
			"order_id", orderID,
			"transaction_id", tx.ID)
	}
	return &ProcessResult{Transaction: tx, Skipped: true, SkipReason: SkipReasonAlreadySplit}
}

// firstSplit returns the first of txns that already carries splits, or nil.
func firstSplit(txns []*monarch.Transaction) *monarch.Transaction {
	for _, tx := range txns {
		if tx != nil && tx.HasSplits {
			return tx
		}
	}
	return nil
}

// IsAlreadySplit reports whether res is the skip skipIfAlreadySplit returns.
func IsAlreadySplit(res *ProcessResult) bool {
	return res != nil && res.Skipped && res.SkipReason == SkipReasonAlreadySplit
}
