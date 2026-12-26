package sync

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const provisionalStatus = "provisional"

// transactionReconciliationClient is the subset of Monarch operations needed
// to follow a pending transaction to its posted replacement and restore the
// exact mutation payload cached in SQLite.
type transactionReconciliationClient interface {
	GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error)
	GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error)
	UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error
	UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error
	SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error
}

// reconcileStoredOrder handles an order whose desired Monarch state is already
// cached locally. It returns handled=true whenever normal categorization should
// not run, which prevents repeated LLM calls for provisional orders.
func (o *Orchestrator) reconcileStoredOrder(
	ctx context.Context,
	order providers.Order,
	record *storage.ProcessingRecord,
	providerTransactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (handled, processed, skipped bool, report *OrderReport, err error) {
	if !isSynced(record) {
		return false, false, false, nil, nil
	}
	if o.reconciliationClient == nil || record.TransactionID == "" {
		r := OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    OutcomeSkippedProcessed,
			Reason:     "already processed",
		}
		return true, false, true, &r, nil
	}

	unresolved := func(outcome OrderOutcome, reason string) (bool, bool, bool, *OrderReport, error) {
		return true, false, true, &OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    outcome,
			Reason:     reason,
		}, nil
	}
	resolved, claims, err := o.resolutionFor(ctx, record, providerTransactions, usedTransactionIDs, dryRun)
	if err != nil {
		return true, false, false, nil, err
	}
	switch resolved.state {
	case resolutionReadFailed:
		// A read failure must not fall through to normal processing, which would
		// repeat the LLM call and risk a second mutation. Keep the cached state
		// unchanged and retry reconciliation on the next sync.
		o.logger.Warn("Could not resolve cached Monarch transaction; will retry",
			"order_id", order.GetID(),
			"transaction_id", record.TransactionID,
			"error", resolved.err)
		return unresolved(o.unresolvedReason(record, resolved))
	case resolutionContested:
		o.logger.Warn("Pending transaction replacement may belong to another order; leaving both unmatched",
			"order_id", order.GetID(),
			"transaction_id", resolved.transaction.ID,
			"other_order", resolved.rival)
		return unresolved(o.unresolvedReason(record, resolved))
	case resolutionAmbiguous:
		o.logger.Warn("Pending transaction replacement is ambiguous; leaving cached categorization provisional",
			"order_id", order.GetID(),
			"transaction_id", record.TransactionID,
			"amount", record.TransactionAmount)
		return unresolved(o.unresolvedReason(record, resolved))
	case resolutionWaiting:
		o.logger.Debug("Pending transaction has no posted replacement yet",
			"order_id", order.GetID(),
			"transaction_id", record.TransactionID)
		return unresolved(o.unresolvedReason(record, resolved))
	}

	transaction := resolved.transaction
	others := claims.otherOwners(order.GetID(), transaction.ID)
	if len(others) == 0 {
		// An order that was not looked up can still be recorded with the pending ID.
		others = claims.otherOwners(order.GetID(), record.TransactionID)
	}
	if len(others) > 0 {
		o.logger.Warn("Monarch transaction belongs to another order; leaving it unchanged",
			"order_id", order.GetID(),
			"recorded_transaction_id", record.TransactionID,
			"transaction_id", transaction.ID,
			"other_orders", others)
		if resolved.state == resolutionConflict {
			return unresolved(o.unresolvedReason(record, resolved))
		}
		return unresolved(OutcomeSkipped, fmt.Sprintf("transaction %s is also recorded for order %s; %s",
			transaction.ID, strings.Join(others, ", "), undoHint(append([]string{order.GetID()}, others...)...)))
	}
	if !matchesRecordedAmount(record, transaction) {
		mismatchErr := fmt.Errorf(
			"resolved Monarch transaction amount %.2f does not match cached amount %.2f for order %s; %s",
			transaction.Amount,
			record.TransactionAmount,
			order.GetID(),
			undoHint(order.GetID()),
		)
		r := OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    OutcomeError,
			Reason:     mismatchErr.Error(),
		}
		return true, false, false, &r, mismatchErr
	}
	usedTransactionIDs[transaction.ID] = true

	if transaction.Pending {
		// This also repairs legacy records that were incorrectly marked as a
		// final success while their matched Monarch row was still pending.
		if record.Status == "success" && !dryRun {
			provisional := *record
			provisional.RunID = o.runID
			provisional.Status = provisionalStatus
			provisional.ProcessedAt = time.Now()
			if saveErr := o.storage.SaveRecord(&provisional); saveErr != nil {
				return true, false, false, nil, fmt.Errorf("save provisional record: %w", saveErr)
			}
		}
		o.logger.Debug("Categorized transaction is still pending",
			"order_id", order.GetID(),
			"transaction_id", transaction.ID)
		r := OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    OutcomePending,
			Reason:     "categorized transaction still pending",
		}
		return true, false, true, &r, nil
	}

	redirected := transaction.ID != record.TransactionID
	needsRepair := record.Status == provisionalStatus ||
		redirected ||
		sameIDSafeRepairNeeded(record, transaction)
	if !needsRepair {
		if !dryRun {
			o.resolveUnmatched(order.GetID(), transaction.ID, o.nowTime())
		}
		// A final same-ID transaction with a non-temporary category may have
		// been edited by the user. Leave it alone.
		r := OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    OutcomeSkippedProcessed,
			Reason:     "already processed",
		}
		return true, false, true, &r, nil
	}

	stateMatches, hasExistingSplits, compareErr := o.cachedStateMatches(ctx, record, transaction)
	if compareErr != nil {
		return true, false, false, nil, compareErr
	}
	if resolved.inferred && (transaction.HasSplits || hasExistingSplits) && !stateMatches {
		// Only the amount and date tie this transaction to the order, and its
		// splits are someone else's: the user's or another order's. Leave it
		// to them, and keep waiting for this order's own transaction.
		delete(usedTransactionIDs, transaction.ID)
		if o.claims != nil {
			delete(o.claims.owners[transaction.ID], order.GetID())
		}
		o.logger.Warn("Posted transaction of the same amount already has other splits; leaving cached categorization provisional",
			"order_id", order.GetID(),
			"transaction_id", record.TransactionID,
			"candidate_transaction_id", transaction.ID)
		r := OrderReport{
			OrderID:    order.GetID(),
			OrderDate:  order.GetDate(),
			OrderTotal: order.GetTotal(),
			Outcome:    OutcomePending,
			Reason:     "posted replacement already has other splits",
		}
		return true, false, true, &r, nil
	}

	preservedManualSplits := !resolved.inferred && hasExistingSplits && !stateMatches
	ownerModified := false
	if preservedManualSplits {
		// Monarch confirmed this transaction belongs to the order, and it
		// already has splits that differ from the cached state (likely a
		// manual edit). Preserve them and finalize so `itemize learn` can
		// observe the edit instead of overwriting it.
		o.logger.Warn("Posted transaction already has edited splits; preserving existing splits",
			"order_id", order.GetID(),
			"previous_transaction_id", record.TransactionID,
			"transaction_id", transaction.ID,
			"redirected", redirected,
			"dry_run", dryRun)
	} else if !stateMatches && !dryRun {
		if applyErr := o.applyCachedState(ctx, record, transaction); applyErr != nil {
			if record.Status == "success" && !redirected {
				// Persist provisional so the next sync retries (including
				// post-primary metadata/tag writes via ensureReconciledMetadata)
				// even after sameIDSafeRepairNeeded moves the row off [TEMP].
				provisional := *record
				provisional.RunID = o.runID
				provisional.Status = provisionalStatus
				provisional.ErrorMessage = applyErr.Error()
				provisional.ProcessedAt = time.Now()
				if saveErr := o.storage.SaveRecord(&provisional); saveErr != nil {
					return true, false, false, nil, errors.Join(applyErr, fmt.Errorf("save provisional record: %w", saveErr))
				}
			}
			return true, false, false, nil, applyErr
		}
	} else if stateMatches && (redirected || record.Status == provisionalStatus) && !dryRun {
		var metaErr error
		ownerModified, metaErr = o.ensureReconciledMetadata(ctx, record, transaction)
		if metaErr != nil {
			errReport := buildReconciledRecordReport(order, record, transaction, categoryNameLookup(monarchCategories))
			errReport.Outcome = OutcomeError
			errReport.Reason = metaErr.Error()
			errReport.ReviewThreshold = o.reviewThreshold()
			return true, false, false, &errReport, fmt.Errorf("reconcile posted transaction metadata: %w", metaErr)
		}
	}

	if !dryRun {
		finalized := *record
		finalized.RunID = o.runID
		finalized.TransactionID = transaction.ID
		finalized.TransactionAmount = transaction.Amount
		finalized.Status = "success"
		finalized.ErrorMessage = ""
		finalized.ProcessedAt = time.Now()
		if saveErr := o.storage.SaveRecord(&finalized); saveErr != nil {
			return true, false, false, nil, fmt.Errorf("save reconciled record: %w", saveErr)
		}
		if redirected || ownerModified {
			if retargetErr := o.storage.RetargetTransactionSnapshot(order.GetID(), record.TransactionID, transaction.ID, ownerModified); retargetErr != nil {
				o.logger.Warn("Failed to retarget transaction snapshot after reconciliation",
					"order_id", order.GetID(),
					"previous_transaction_id", record.TransactionID,
					"transaction_id", transaction.ID,
					"error", retargetErr)
			}
			// If an earlier redirected attempt already moved the active snapshot to
			// transaction.ID before failing, record.TransactionID has no active row left.
			if redirected && ownerModified {
				if retargetErr := o.storage.RetargetTransactionSnapshot(order.GetID(), transaction.ID, transaction.ID, true); retargetErr != nil {
					o.logger.Warn("Failed to mark owner change on posted transaction snapshot",
						"order_id", order.GetID(),
						"transaction_id", transaction.ID,
						"error", retargetErr)
				}
			}
		}
		o.resolveUnmatched(order.GetID(), transaction.ID, o.nowTime())
		if saveErr := o.storage.RetargetOrderTransaction(record.TransactionID, &storage.OrderTransaction{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			TransactionID: transaction.ID,
			Role:          "posted_replacement",
			Amount:        transaction.Amount,
			CategoryID:    finalized.CategoryID,
			CategoryName:  finalized.CategoryName,
			Notes:         finalized.MonarchNotes,
		}); saveErr != nil {
			o.logger.Warn("Failed to save posted replacement transaction",
				"order_id", order.GetID(),
				"transaction_id", transaction.ID,
				"error", saveErr)
		}
	}

	o.logger.Info("Reconciled categorized order to posted Monarch transaction",
		"order_id", order.GetID(),
		"previous_transaction_id", record.TransactionID,
		"transaction_id", transaction.ID,
		"redirected", redirected,
		"state_reapplied", !stateMatches && !preservedManualSplits,
		"preserved_manual_splits", preservedManualSplits)
	reconciledReport := buildReconciledRecordReport(order, record, transaction, categoryNameLookup(monarchCategories))
	if preservedManualSplits {
		reconciledReport.Reason = "preserved existing splits on posted transaction"
	}
	reconciledReport.ReviewThreshold = o.reviewThreshold()
	return true, true, false, &reconciledReport, nil
}

func (o *Orchestrator) cachedStateMatches(
	ctx context.Context,
	record *storage.ProcessingRecord,
	transaction *monarch.Transaction,
) (bool, bool, error) {
	if len(record.Splits) == 0 {
		if transaction.HasSplits {
			return false, true, nil
		}
		if record.CategoryID == "" {
			// Unmapped single-category provisional orders write item notes without a
			// CategoryID; already-reconciled multi-row records carry SplitCount > 0.
			if record.SplitCount == 0 && record.MonarchNotes != "" {
				return transaction.Notes == record.MonarchNotes, false, nil
			}
			return true, false, nil
		}
		if transaction.Category == nil || transaction.Category.ID != record.CategoryID {
			return false, false, nil
		}
		return record.MonarchNotes == "" || transaction.Notes == record.MonarchNotes, false, nil
	}

	current, err := o.reconciliationClient.GetSplits(ctx, transaction.ID)
	if err != nil {
		return false, false, fmt.Errorf("get splits for posted transaction %s: %w", transaction.ID, err)
	}
	return cachedSplitsMatch(record.Splits, current), len(current) > 0, nil
}

func (o *Orchestrator) syncMetaForTransaction(record *storage.ProcessingRecord, transaction *monarch.Transaction) handlers.SyncMetadataConfig {
	meta := o.syncMeta
	if meta.RecordSnapshot == nil || record == nil || transaction == nil {
		return meta
	}
	meta.RequireSnapshot = true // one write; the record is unchanged, so the next sync retries
	origRecorder := meta.RecordSnapshot
	isReplacement := transaction.ID != record.TransactionID
	meta.RecordSnapshot = func(ctx context.Context, snap handlers.TransactionSnapshotData) error {
		if isReplacement && o.storage != nil {
			if err := o.storage.RetargetTransactionSnapshot(record.OrderID, record.TransactionID, transaction.ID, false); err != nil {
				return fmt.Errorf("retarget transaction snapshot before reconciliation write: %w", err)
			}
		}
		snap.OrderID = record.OrderID
		if isReplacement {
			snap.Role = storage.SnapshotRolePostedReplacement
		}
		return origRecorder(ctx, snap)
	}
	return meta
}

func (o *Orchestrator) applyCachedState(
	ctx context.Context,
	record *storage.ProcessingRecord,
	transaction *monarch.Transaction,
) error {
	meta := o.syncMetaForTransaction(record, transaction)
	cats := recordCategorizations(record)
	if len(record.Splits) > 0 {
		splits := make([]*monarch.TransactionSplit, len(record.Splits))
		total := 0.0
		for i, cached := range record.Splits {
			total += cached.Amount
			splits[i] = &monarch.TransactionSplit{
				Amount:     cached.Amount,
				CategoryID: cached.CategoryID,
				Notes:      cached.Notes,
			}
		}
		if math.Abs(total-transaction.Amount) > 0.011 {
			return fmt.Errorf(
				"cached splits total %.2f does not match posted transaction %.2f",
				total,
				transaction.Amount,
			)
		}
		if diff := math.Round((transaction.Amount-total)*100) / 100; diff != 0 {
			largestIdx := 0
			largestAmount := 0.0
			for i, split := range splits {
				if math.Abs(split.Amount) > largestAmount {
					largestAmount = math.Abs(split.Amount)
					largestIdx = i
				}
			}
			splits[largestIdx].Amount = math.Round((splits[largestIdx].Amount+diff)*100) / 100
		}
		needsReview := handlers.ShouldReviewOrder(cats, true, meta)
		if err := handlers.ApplySplitTransaction(
			ctx,
			o.reconciliationClient,
			transaction,
			splits,
			needsReview,
			meta,
			o.logger,
			record.OrderID,
		); err != nil {
			return fmt.Errorf("restore cached splits on transaction %s: %w", transaction.ID, err)
		}
		return nil
	}

	if record.CategoryID == "" {
		if record.SplitCount > 0 || record.MonarchNotes == "" {
			return nil
		}
		notes := record.MonarchNotes
		needsReview := handlers.ShouldReviewOrder(cats, false, meta)
		params := &monarch.UpdateTransactionParams{
			Notes: &notes,
		}
		if err := handlers.ApplySingleTransaction(
			ctx,
			o.reconciliationClient,
			transaction,
			params,
			needsReview,
			meta,
			o.logger,
			record.OrderID,
		); err != nil {
			return fmt.Errorf("restore cached notes on transaction %s: %w", transaction.ID, err)
		}
		return nil
	}
	categoryID := record.CategoryID
	notes := record.MonarchNotes
	needsReview := handlers.ShouldReviewOrder(cats, true, meta)
	params := &monarch.UpdateTransactionParams{
		CategoryID: &categoryID,
		Notes:      &notes,
	}
	if err := handlers.ApplySingleTransaction(
		ctx,
		o.reconciliationClient,
		transaction,
		params,
		needsReview,
		meta,
		o.logger,
		record.OrderID,
	); err != nil {
		return fmt.Errorf("restore cached category on transaction %s: %w", transaction.ID, err)
	}
	return nil
}

func (o *Orchestrator) markOwnerModifiedForUndo(orderID, recordedTxnID, currentTxnID string) error {
	if o.storage == nil {
		return nil
	}
	if recordedTxnID != "" {
		if err := o.storage.RetargetTransactionSnapshot(orderID, recordedTxnID, recordedTxnID, true); err != nil {
			return fmt.Errorf("mark owner change for undo: %w", err)
		}
	}
	if currentTxnID != "" && currentTxnID != recordedTxnID {
		if err := o.storage.RetargetTransactionSnapshot(orderID, currentTxnID, currentTxnID, true); err != nil {
			return fmt.Errorf("mark owner change for undo: %w", err)
		}
	}
	return nil
}

func (o *Orchestrator) ensureReconciledMetadata(
	ctx context.Context,
	record *storage.ProcessingRecord,
	transaction *monarch.Transaction,
) (bool, error) {
	if record == nil || transaction == nil {
		return false, nil
	}
	// Already-split read-only reconciled records (SplitCount > 0 with no Splits/CategoryID) make no mutations.
	if len(record.Splits) == 0 && record.CategoryID == "" && (record.SplitCount > 0 || record.MonarchNotes == "") {
		return false, nil
	}

	hasValidCategory := len(record.Splits) > 0 || record.CategoryID != ""
	expectedNeedsReview := handlers.ShouldReviewOrder(recordCategorizations(record), hasValidCategory, o.syncMeta)
	needsReviewUpdate := transaction.NeedsReview != expectedNeedsReview
	needsOwnerUpdate := o.syncMeta.OwnerUserID != nil && !handlers.OwnerMatches(transaction.OwnedByUser, o.syncMeta.OwnerUserID)
	ownerModified := false
	var failures []error

	var desiredTags []string
	var parentChanged bool
	if o.syncMeta.SyncTagID != "" {
		desiredTags, parentChanged = handlers.MergeTagIDs(transaction.Tags, o.syncMeta.SyncTagID)
	} else {
		desiredTags, _ = handlers.MergeTagIDs(transaction.Tags)
	}

	if needsReviewUpdate || needsOwnerUpdate {
		params := &monarch.UpdateTransactionParams{}
		if needsReviewUpdate {
			params.NeedsReview = &expectedNeedsReview
		}
		if needsOwnerUpdate {
			// Undo restores the owner only if the snapshot says it was changed.
			// Mark before mutating so a partial parent/child failure stays undoable.
			if o.storage != nil && (record.TransactionID != "" || transaction.ID != "") {
				if retargetErr := o.markOwnerModifiedForUndo(record.OrderID, record.TransactionID, transaction.ID); retargetErr != nil {
					return false, retargetErr
				}
				ownerModified = true
			}
			ownerID := *o.syncMeta.OwnerUserID
			params.OwnerUserID = &ownerID
		}
		if err := o.reconciliationClient.UpdateTransaction(ctx, transaction.ID, params); err != nil {
			failures = append(failures, err)
			o.logger.Warn("Failed to reconcile metadata on posted transaction",
				"order_id", record.OrderID,
				"transaction_id", transaction.ID,
				"needs_review", expectedNeedsReview,
				"error", err)
		} else if needsOwnerUpdate {
			ownerModified = true
		}
	}

	if parentChanged {
		if err := o.reconciliationClient.SetTransactionTags(ctx, transaction.ID, desiredTags...); err != nil {
			failures = append(failures, err)
			o.logger.Warn("Failed to apply sync tag to posted transaction",
				"order_id", record.OrderID,
				"transaction_id", transaction.ID,
				"tag_id", o.syncMeta.SyncTagID,
				"error", err)
		}
	}

	if len(record.Splits) == 0 || (!expectedNeedsReview && len(desiredTags) == 0 && o.syncMeta.OwnerUserID == nil) {
		return ownerModified, errors.Join(failures...)
	}

	splits, err := o.reconciliationClient.GetSplits(ctx, transaction.ID)
	if err != nil {
		failures = append(failures, err)
		o.logger.Warn("Failed to load split children for posted metadata sync",
			"order_id", record.OrderID,
			"transaction_id", transaction.ID,
			"error", err)
		return ownerModified, errors.Join(failures...)
	}
	for _, child := range splits {
		if child == nil || strings.TrimSpace(child.ID) == "" {
			continue
		}
		childDetails, getErr := o.reconciliationClient.GetTransaction(ctx, child.ID)
		if getErr != nil || childDetails == nil || childDetails.Transaction == nil {
			if getErr != nil && !errors.Is(getErr, monarch.ErrNotFound) {
				failures = append(failures, getErr) // a vanished child cannot be retried
			}
			o.logger.Warn("Could not load split child details; skipping child metadata sync to preserve existing tags",
				"order_id", record.OrderID,
				"transaction_id", child.ID,
				"parent_transaction_id", transaction.ID,
				"error", getErr)
			continue
		}
		childNeedsReview := expectedNeedsReview && !childDetails.NeedsReview
		childNeedsOwner := o.syncMeta.OwnerUserID != nil && !handlers.OwnerMatches(childDetails.OwnedByUser, o.syncMeta.OwnerUserID)
		if childNeedsReview || childNeedsOwner {
			childParams := &monarch.UpdateTransactionParams{}
			if childNeedsReview {
				childParams.NeedsReview = &expectedNeedsReview
			}
			if childNeedsOwner {
				if !ownerModified && o.storage != nil && (record.TransactionID != "" || transaction.ID != "") {
					if retargetErr := o.markOwnerModifiedForUndo(record.OrderID, record.TransactionID, transaction.ID); retargetErr != nil {
						return false, retargetErr
					}
					ownerModified = true
				}
				ownerID := *o.syncMeta.OwnerUserID
				childParams.OwnerUserID = &ownerID
			}
			if err := o.reconciliationClient.UpdateTransaction(ctx, child.ID, childParams); err != nil {
				failures = append(failures, err)
				o.logger.Warn("Failed to reconcile metadata on posted split child",
					"order_id", record.OrderID,
					"transaction_id", child.ID,
					"error", err)
			} else if childNeedsOwner {
				ownerModified = true
			}
		}
		if len(desiredTags) > 0 {
			childTags, childChanged := handlers.MergeTagIDs(childDetails.Tags, desiredTags...)
			if childChanged {
				if err := o.reconciliationClient.SetTransactionTags(ctx, child.ID, childTags...); err != nil {
					failures = append(failures, err)
					o.logger.Warn("Failed to apply tags to posted split child",
						"order_id", record.OrderID,
						"transaction_id", child.ID,
						"error", err)
				}
			}
		}
	}
	return ownerModified, errors.Join(failures...)
}

func recordCategorizations(record *storage.ProcessingRecord) []categorizer.ItemCategorization {
	if record == nil || len(record.Items) == 0 {
		return nil
	}
	var cats []categorizer.ItemCategorization
	for _, item := range record.Items {
		if item.Source == "" {
			continue
		}
		catID := ""
		if !item.Unmapped && item.Source != categorizer.SourceNone {
			catID = item.CategoryID
			if catID == "" {
				catID = record.CategoryID
			}
			if catID == "" && item.Category != "" {
				catID = item.Category
			}
		}
		cats = append(cats, categorizer.ItemCategorization{
			ItemName:     item.Name,
			CategoryID:   catID,
			CategoryName: item.Category,
			Confidence:   item.Confidence,
			NeedsReview:  item.NeedsReview,
			Source:       item.Source,
			CacheSource:  item.CacheSource,
		})
	}
	return cats
}

// findPostedReplacement looks for the posted transaction that replaced a
// record's pending one when Monarch does not say. Transactions in use are
// skipped. If several remain, the one that carries the order's notes wins, then
// the one closest to the record's date. A tie is ambiguous.
func findPostedReplacement(
	record *storage.ProcessingRecord,
	transactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
) (*monarch.Transaction, bool) {
	candidates := replacementCandidates(record, transactions, usedTransactionIDs, false)
	if len(candidates) == 0 {
		return nil, false
	}
	if len(candidates) == 1 {
		return candidates[0], false
	}
	var withNotes []*monarch.Transaction
	for _, candidate := range candidates {
		if carriesNotes(candidate, record) {
			withNotes = append(withNotes, candidate)
		}
	}
	if len(withNotes) > 0 {
		candidates = withNotes // purchases of the same item have the same notes
	}

	closest, tied := candidates[0], false
	for _, candidate := range candidates[1:] {
		switch diff := daysApart(record, candidate) - daysApart(record, closest); {
		case diff < 0:
			closest, tied = candidate, false
		case diff == 0:
			tied = true
		}
	}
	if tied {
		return nil, true
	}
	return closest, false
}

// replacementCandidates returns the transactions not in use that have the
// record's amount and are within 5 days of its date. Pending ones are optional.
func replacementCandidates(
	record *storage.ProcessingRecord,
	transactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	includePending bool,
) []*monarch.Transaction {
	var candidates []*monarch.Transaction
	for _, transaction := range transactions {
		if transaction == nil || (transaction.Pending && !includePending) || transaction.IsSplitTransaction || usedTransactionIDs[transaction.ID] {
			continue
		}
		if matchesRecordedAmount(record, transaction) && daysApart(record, transaction) <= 5 {
			candidates = append(candidates, transaction)
		}
	}
	return candidates
}

// daysApart returns the whole days between a record's date and a transaction, or 0
// if either date is unknown.
func daysApart(record *storage.ProcessingRecord, transaction *monarch.Transaction) int {
	return calendarDays(record.OrderDate, transaction.Date.Time)
}

// transactionByID looks up transaction id: in this run's list or, when the
// list lacks it, in Monarch, whose Get follows a pending transaction to the one
// that replaced it when it posted (so the result can carry another ID). It
// returns nil, and no error, when Monarch has no transaction for id.
func (o *Orchestrator) transactionByID(ctx context.Context, id string, transactions []*monarch.Transaction) (*monarch.TransactionDetails, error) {
	if details := transactionDetailsByID(transactions, id); details != nil {
		return details, nil
	}
	if o.reconciliationClient == nil {
		return nil, errors.New("no Monarch client to look it up")
	}
	details, err := o.reconciliationClient.GetTransaction(ctx, id)
	if errors.Is(err, monarch.ErrNotFound) {
		return nil, nil
	}
	return details, err
}

func transactionDetailsByID(
	transactions []*monarch.Transaction,
	transactionID string,
) *monarch.TransactionDetails {
	for _, transaction := range transactions {
		if transaction != nil && transaction.ID == transactionID {
			return &monarch.TransactionDetails{Transaction: transaction}
		}
	}
	return nil
}

// matchesRecordedAmount compares signed amounts: a credit never stands in for a
// charge of the same size.
func matchesRecordedAmount(record *storage.ProcessingRecord, transaction *monarch.Transaction) bool {
	if transaction == nil {
		return false
	}
	return math.Abs(record.TransactionAmount-transaction.Amount) <= 0.011
}

func sameIDSafeRepairNeeded(record *storage.ProcessingRecord, transaction *monarch.Transaction) bool {
	if len(record.Splits) > 0 {
		return false
	}
	if record.CategoryID == "" {
		return false
	}
	if transaction.Category != nil &&
		transaction.Category.ID == record.CategoryID &&
		(record.MonarchNotes == "" || transaction.Notes == record.MonarchNotes) {
		return false
	}
	return transaction.Category == nil ||
		strings.Contains(strings.ToLower(transaction.Category.Name), "temp")
}

func cachedSplitsMatch(cached []storage.SplitDetail, current []*monarch.TransactionSplit) bool {
	if len(cached) != len(current) {
		return false
	}
	matched := make([]bool, len(current))
	for _, expected := range cached {
		found := false
		for i, actual := range current {
			if matched[i] || actual == nil {
				continue
			}
			categoryID := actual.CategoryID
			if categoryID == "" && actual.Category != nil {
				categoryID = actual.Category.ID
			}
			if categoryID == expected.CategoryID &&
				math.Abs(actual.Amount-expected.Amount) <= 0.011 &&
				actual.Notes == expected.Notes {
				matched[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
