package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// Consolidator handles transaction consolidation for multi-delivery orders
type Consolidator struct {
	client  *monarch.Client
	logger  *slog.Logger
	storage storage.Repository
	runID   int64
}

// NewConsolidator creates a new consolidator
func NewConsolidator(client *monarch.Client, logger *slog.Logger, store storage.Repository, runID int64) *Consolidator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Consolidator{
		client:  client,
		logger:  logger.With(slog.String("component", "consolidator")),
		storage: store,
		runID:   runID,
	}
}

// SetRunID updates the run ID for API logging (called after orchestrator creates sync run)
func (c *Consolidator) SetRunID(runID int64) {
	c.runID = runID
}

// logAPICall logs an API call to the database
func (c *Consolidator) logAPICall(orderID, method string, request, response interface{}, err error, durationMs int64) {
	if c.storage == nil || c.runID == 0 {
		return // No storage or no run ID, skip logging
	}

	requestJSON, marshalErr := json.Marshal(request)
	if marshalErr != nil {
		c.logger.Warn("Failed to marshal request for API log", "method", method, "error", marshalErr)
		requestJSON = []byte(fmt.Sprintf(`{"error": "failed to marshal: %v"}`, marshalErr))
	}

	responseJSON, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		c.logger.Warn("Failed to marshal response for API log", "method", method, "error", marshalErr)
		responseJSON = []byte(fmt.Sprintf(`{"error": "failed to marshal: %v"}`, marshalErr))
	}

	errStr := ""
	if err != nil {
		errStr = err.Error()
	}

	apiCall := &storage.APICall{
		RunID:        c.runID,
		OrderID:      orderID,
		Method:       method,
		RequestJSON:  string(requestJSON),
		ResponseJSON: string(responseJSON),
		Error:        errStr,
		DurationMs:   durationMs,
	}

	if logErr := c.storage.LogAPICall(apiCall); logErr != nil {
		c.logger.Warn("Failed to log API call", "method", method, "error", logErr)
	}
}

// logUpdateIntent records that an update of a transaction is about to start.
// SaveTransactionSnapshot relies on it to keep the original values on a retry.
func (c *Consolidator) logUpdateIntent(ctx context.Context, order providers.Order, transactionID string, params *monarch.UpdateTransactionParams) {
	if c.storage == nil || c.runID == 0 {
		return
	}
	orderID := auditOrderID(ctx) // the ID the snapshot is saved under
	if orderID == "" {
		orderID = order.GetID()
	}
	requestJSON, _ := json.Marshal(params)
	if err := c.storage.LogAPICall(&storage.APICall{
		RunID:         c.runID,
		OrderID:       orderID,
		TransactionID: transactionID,
		Phase:         "intent",
		Method:        "Transactions.Update",
		RequestJSON:   string(requestJSON),
	}); err != nil {
		c.logger.Warn("Failed to log API call", "method", "Transactions.Update", "error", err)
	}
}

func (c *Consolidator) saveConsolidationSnapshot(orderID string, tx *monarch.Transaction, role string) error {
	if c.storage == nil || tx == nil || orderID == "" || tx.ID == "" {
		return nil
	}
	data := handlers.BuildTransactionSnapshot(orderID, tx, role, false, false)
	return c.storage.SaveTransactionSnapshot(snapshotFromHandlerData(c.runID, data, true))
}

// ConsolidateTransactions merges multiple transactions into one
// - Updates first transaction with total amount
// - Adds note explaining consolidation
// - Deletes extra transactions
// Returns the consolidated (updated) transaction
func (c *Consolidator) ConsolidateTransactions(
	ctx context.Context,
	transactions []*monarch.Transaction,
	order providers.Order,
	dryRun bool,
) (*handlers.ConsolidationResult, error) {
	// Validate inputs
	if len(transactions) == 0 {
		return nil, fmt.Errorf("no transactions to consolidate")
	}

	if len(transactions) == 1 {
		c.logger.Warn("Single transaction provided to consolidator (no consolidation needed)")
		return &handlers.ConsolidationResult{
			ConsolidatedTransaction: transactions[0],
			FailedDeletions:         nil,
		}, nil
	}

	c.logger.Info("Consolidating transactions",
		"transaction_count", len(transactions),
		"order_id", order.GetID(),
		"dry_run", dryRun,
	)

	// Use first transaction as primary
	primary := transactions[0]
	extras := transactions[1:]

	if !dryRun && c.storage != nil {
		orderID := auditOrderID(ctx)
		if orderID == "" && order != nil {
			orderID = order.GetID()
		}
		if err := c.saveConsolidationSnapshot(orderID, primary, storage.SnapshotRoleConsolidatedPrimary); err != nil {
			return nil, fmt.Errorf("%w: save snapshot of transaction %s for undo, nothing was written: %w", handlers.ErrPreMergeSnapshot, primary.ID, err)
		}
	}

	// Update primary transaction
	updated, err := c.updatePrimaryTransaction(ctx, primary, order, transactions, dryRun)
	if err != nil {
		return nil, fmt.Errorf("failed to update primary transaction: %w", err)
	}

	// Delete extra transactions
	failedDeletions, deleteErr := c.deleteExtraTransactions(ctx, extras, order, dryRun)
	if deleteErr != nil {
		c.logger.Warn("Some transactions failed to delete",
			"failed_count", len(failedDeletions),
			"error", deleteErr,
		)
		// Keep returning partial result with FailedDeletions so mergeCharges
		// records every undeleted leftover alongside DeleteErr.
	}

	result := &handlers.ConsolidationResult{
		ConsolidatedTransaction: updated,
		FailedDeletions:         failedDeletions,
		DeleteErr:               deleteErr,
	}

	c.logger.Info("Consolidation complete",
		"consolidated_id", updated.ID,
		"deleted_count", len(extras)-len(failedDeletions),
		"failed_deletions", len(failedDeletions),
	)

	return result, nil
}

// updatePrimaryTransaction updates the first transaction with consolidated amount
func (c *Consolidator) updatePrimaryTransaction(
	ctx context.Context,
	primary *monarch.Transaction,
	order providers.Order,
	allTransactions []*monarch.Transaction,
	dryRun bool,
) (*monarch.Transaction, error) {
	// Build consolidation note
	note := c.buildConsolidationNote(allTransactions)
	if handlers.SameAmount(primary.Amount, order.GetTotal()) && handlers.IsMergeNote(primary.Notes) {
		// A prior update may have reached Monarch even if its HTTP response timed
		// out. Preserve the original charge audit note while deleting leftovers.
		note = primary.Notes
	}

	// Calculate new amount (match sign of original transaction)
	newAmount := order.GetTotal()
	if primary.Amount > 0 {
		newAmount = math.Abs(newAmount)
	} else {
		newAmount = -math.Abs(newAmount)
	}

	c.logger.Debug("Updating primary transaction",
		"transaction_id", primary.ID,
		"old_amount", primary.Amount,
		"new_amount", newAmount,
	)

	preservedTags := handlers.MergeTags(allTransactions...)

	if dryRun {
		c.logger.Info("[DRY RUN] Would update transaction",
			"transaction_id", primary.ID,
			"new_amount", newAmount,
			"note", note,
		)
		// Return copy with updated fields for dry-run
		updated := *primary
		updated.Amount = newAmount
		updated.Notes = note
		updated.Tags = preservedTags
		return &updated, nil
	}

	// Update via Monarch API
	params := &monarch.UpdateTransactionParams{
		Amount: &newAmount,
		Notes:  &note,
	}

	const maxAttempts = 2
	var updated *monarch.Transaction
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		c.logUpdateIntent(ctx, order, primary.ID, params)
		start := time.Now()
		updated, err = c.client.Transactions.Update(ctx, primary.ID, params)
		duration := time.Since(start).Milliseconds()
		err, _ = clients.WrapRawMonarchAuth(err)

		// Log every attempt so timeout recovery remains auditable.
		c.logAPICall(order.GetID(), "Transactions.Update", params, updated, err, duration)

		if err == nil {
			break
		}
		if attempt == maxAttempts || !clients.IsRetryableMonarchError(ctx, err) {
			return nil, fmt.Errorf("failed to update transaction %s: %w", primary.ID, err)
		}
		c.logger.Warn("Transient transaction update failed; retrying",
			"transaction_id", primary.ID,
			"attempt", attempt,
			"error", err)
	}

	// Carry forward the full merged tag set from all source transactions so
	// downstream split/tag updates never drop tags from primary or deleted extras.
	if len(preservedTags) > 0 {
		updated.Tags = preservedTags
	}

	// If any extra transaction carried tags not already on primary, persist the
	// merged tag set onto primary BEFORE deleting the extra transactions so user
	// tags are never lost even when sync_tag is disabled or already present.
	allTagIDs, _ := handlers.MergeTagIDs(preservedTags)
	mergedTagIDs, extraTagsAdded := handlers.MergeTagIDs(primary.Tags, allTagIDs...)
	if extraTagsAdded && c.client != nil && c.client.Tags != nil {
		var tagErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			start := time.Now()
			tagErr = c.client.Tags.SetTransactionTags(ctx, primary.ID, mergedTagIDs...)
			duration := time.Since(start).Milliseconds()
			tagErr, _ = clients.WrapRawMonarchAuth(tagErr)
			c.logAPICall(order.GetID(), "Tags.SetTransactionTags", map[string]any{
				"transaction_id": primary.ID,
				"tag_ids":        mergedTagIDs,
			}, map[string]any{"ok": tagErr == nil}, tagErr, duration)
			if tagErr == nil {
				break
			}
			if attempt == maxAttempts || !clients.IsRetryableMonarchError(ctx, tagErr) {
				return nil, fmt.Errorf("failed to preserve tags on consolidated transaction %s: %w", primary.ID, tagErr)
			}
			c.logger.Warn("Transient consolidated tag update failed; retrying",
				"transaction_id", primary.ID,
				"attempt", attempt,
				"error", tagErr)
		}
	}

	c.logger.Info("Updated primary transaction",
		"transaction_id", updated.ID,
		"new_amount", updated.Amount,
	)

	return updated, nil
}

// deleteExtraTransactions removes the extra transactions after consolidation
// Returns list of transaction IDs that failed to delete
func (c *Consolidator) deleteExtraTransactions(
	ctx context.Context,
	extras []*monarch.Transaction,
	order providers.Order,
	dryRun bool,
) ([]string, error) {
	var failedDeletions []string
	var lastError error

	for i, txn := range extras {
		// Check if transaction has splits (safety check)
		if txn.HasSplits {
			c.logger.Error("Cannot delete transaction with splits",
				"transaction_id", txn.ID,
			)
			failedDeletions = append(failedDeletions, txn.ID)
			lastError = fmt.Errorf("transaction %s has splits", txn.ID)
			continue
		}

		c.logger.Debug("Deleting extra transaction", "transaction_id", txn.ID)

		if dryRun {
			c.logger.Info("[DRY RUN] Would delete transaction",
				"transaction_id", txn.ID,
				"amount", txn.Amount,
			)
			continue
		}

		// Delete via Monarch API
		start := time.Now()
		err := c.client.Transactions.Delete(ctx, txn.ID)
		duration := time.Since(start).Milliseconds()
		err, _ = clients.WrapRawMonarchAuth(err)

		// Log API call
		c.logAPICall(order.GetID(), "Transactions.Delete", map[string]string{"transaction_id": txn.ID}, nil, err, duration)

		if err != nil {
			c.logger.Error("Failed to delete transaction",
				"transaction_id", txn.ID,
				"error", err,
			)
			failedDeletions = append(failedDeletions, txn.ID)
			lastError = err
			if errors.Is(err, clients.ErrMonarchAuth) {
				// Stop issuing doomed calls while keeping UnfinishedMerge.Undeleted complete.
				for _, remaining := range extras[i+1:] {
					failedDeletions = append(failedDeletions, remaining.ID)
				}
				break
			}
			continue
		}

		if c.storage != nil {
			orderID := auditOrderID(ctx)
			if orderID == "" && order != nil {
				orderID = order.GetID()
			}
			if snapErr := c.saveConsolidationSnapshot(orderID, txn, storage.SnapshotRoleConsolidatedDeleted); snapErr != nil {
				c.logger.Warn("Failed to save post-delete consolidation transaction snapshot",
					"order_id", orderID,
					"transaction_id", txn.ID,
					"role", storage.SnapshotRoleConsolidatedDeleted,
					"error", snapErr)
			}
		}

		c.logger.Info("Deleted extra transaction", "transaction_id", txn.ID)
	}

	if len(failedDeletions) > 0 {
		return failedDeletions, fmt.Errorf(
			"failed to delete %d of %d transactions: %w",
			len(failedDeletions), len(extras), lastError,
		)
	}

	return nil, nil
}

// buildConsolidationNote creates a note explaining the consolidation
func (c *Consolidator) buildConsolidationNote(transactions []*monarch.Transaction) string {
	if len(transactions) == 0 {
		return ""
	}

	amounts := make([]float64, len(transactions))
	for i, txn := range transactions {
		amounts[i] = txn.Amount
	}
	return handlers.MergeNote(amounts)
}
