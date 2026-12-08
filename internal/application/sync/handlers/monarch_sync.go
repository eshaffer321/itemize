package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// SyncMetadataConfig configures Monarch NeedsReview, optional sync-tag, and
// optional transaction owner behavior shared across all provider handlers and
// pending-to-posted reconciliation.
type SyncMetadataConfig struct {
	// SyncTagID is the resolved Monarch Tag UUID to attach to synced transactions.
	// Empty disables sync-tag application.
	SyncTagID string
	// ReviewLowConfidence controls whether low-confidence LLM categorizations
	// mark synced transactions as NeedsReview=true. Defaults to true when nil.
	ReviewLowConfidence *bool
	// ReviewThreshold overrides the confidence threshold below which items are
	// flagged for review (values <= 0 default to categorizer.LowConfidenceThreshold).
	ReviewThreshold float64
	// OwnerUserID configures Monarch transaction ownership:
	//   - nil: leave existing Monarch owner untouched
	//   - pointer to "": set owner to Shared (JSON null)
	//   - pointer to userID: assign to that household user ID
	OwnerUserID *string
	// RecordSnapshot, when set, persists the pre-mutation Monarch transaction
	// state before ApplySingleTransaction or ApplySplitTransaction writes.
	RecordSnapshot SnapshotRecorder
	// RequireSnapshot stops the write when RecordSnapshot fails, because undo
	// could not restore the transaction. Set it only where nothing was written
	// for the order yet: stopping after charges were consolidated would leave
	// the order half done. Otherwise a failure is only logged.
	RequireSnapshot bool
}

// TransactionSnapshotData captures a Monarch transaction's state before itemize mutates it.
type TransactionSnapshotData struct {
	OrderID              string
	TransactionID        string
	Role                 string
	WasSplit             bool
	OriginalAmount       float64
	OriginalDate         string
	OriginalAccountID    string
	OriginalMerchantName string
	OriginalCategoryID   string
	OriginalCategoryName string
	OriginalNotes        string
	OriginalNeedsReview  bool
	OriginalTagIDs       []string
	OriginalOwnerUserID  string
	OwnerModified        bool
}

// SnapshotRecorder persists pre-mutation transaction state before Monarch writes.
type SnapshotRecorder func(ctx context.Context, snap TransactionSnapshotData) error

// BuildTransactionSnapshot extracts pre-mutation fields from a Monarch transaction.
func BuildTransactionSnapshot(
	orderID string,
	tx *monarch.Transaction,
	role string,
	wasSplit bool,
	ownerModified bool,
) TransactionSnapshotData {
	if tx == nil {
		return TransactionSnapshotData{}
	}
	tagIDs, _ := MergeTagIDs(tx.Tags)
	if tagIDs == nil {
		tagIDs = []string{}
	}
	snap := TransactionSnapshotData{
		OrderID:             orderID,
		TransactionID:       tx.ID,
		Role:                role,
		WasSplit:            wasSplit,
		OriginalAmount:      tx.Amount,
		OriginalNotes:       tx.Notes,
		OriginalNeedsReview: tx.NeedsReview,
		OriginalTagIDs:      tagIDs,
		OwnerModified:       ownerModified,
	}
	if !tx.Date.IsZero() {
		snap.OriginalDate = tx.Date.Format("2006-01-02")
	}
	if tx.Account != nil {
		snap.OriginalAccountID = tx.Account.ID
	}
	if tx.Merchant != nil {
		snap.OriginalMerchantName = tx.Merchant.Name
	}
	if tx.Category != nil {
		snap.OriginalCategoryID = tx.Category.ID
		snap.OriginalCategoryName = tx.Category.Name
	}
	if tx.OwnedByUser != nil {
		snap.OriginalOwnerUserID = tx.OwnedByUser.ID
	}
	return snap
}

// OwnerMatches reports whether actual matches the desired OwnerUserID config.
func OwnerMatches(actual *monarch.HouseholdUser, desired *string) bool {
	if desired == nil {
		return true
	}
	want := strings.TrimSpace(*desired)
	if want == "" {
		return actual == nil || strings.TrimSpace(actual.ID) == ""
	}
	return actual != nil && strings.TrimSpace(actual.ID) == want
}

// ShouldReviewLowConfidence reports whether low-confidence LLM categorizations
// should trigger NeedsReview=true in Monarch (defaults to true when nil).
func (c SyncMetadataConfig) ShouldReviewLowConfidence() bool {
	if c.ReviewLowConfidence == nil {
		return true
	}
	return *c.ReviewLowConfidence
}

// ShouldReviewOrder determines the NeedsReview flag for a synced order or refund.
// Confidently categorized orders default to false so Monarch rules do not overwrite
// them; orders with any low-confidence LLM item (or missing category ID) return true
// when ReviewLowConfidence is enabled.
func ShouldReviewOrder(
	cats []categorizer.ItemCategorization,
	hasValidCategory bool,
	cfg SyncMetadataConfig,
) bool {
	if !cfg.ShouldReviewLowConfidence() {
		return false
	}
	if !hasValidCategory {
		return true
	}
	return categorizer.HasLowConfidenceLLM(cats, cfg.ReviewThreshold)
}

// MergeTagIDs preserves all existing non-empty tag IDs on a transaction in order,
// deduplicating and appending any non-empty addIDs. It returns the merged ID slice
// and whether at least one new ID was added beyond existing.
func MergeTagIDs(existing []*monarch.Tag, addIDs ...string) ([]string, bool) {
	seen := make(map[string]struct{}, len(existing)+len(addIDs))
	merged := make([]string, 0, len(existing)+len(addIDs))

	for _, tag := range existing {
		if tag == nil {
			continue
		}
		id := strings.TrimSpace(tag.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
	}

	changed := false
	for _, raw := range addIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
		changed = true
	}

	return merged, changed
}

// MergeTags deduplicates and preserves Tag structs across one or more Monarch
// transactions (e.g., when consolidating multi-delivery charges).
func MergeTags(transactions ...*monarch.Transaction) []*monarch.Tag {
	var merged []*monarch.Tag
	seen := make(map[string]struct{})
	for _, tx := range transactions {
		if tx == nil {
			continue
		}
		for _, tag := range tx.Tags {
			if tag == nil {
				continue
			}
			id := strings.TrimSpace(tag.ID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			tagCopy := *tag
			merged = append(merged, &tagCopy)
		}
	}
	return merged
}

// ApplySingleTransaction updates a single-category Monarch transaction with
// explicit NeedsReview and, if configured, merges and applies SyncTagID while
// preserving any existing user-applied tags.
func ApplySingleTransaction(
	ctx context.Context,
	client MonarchClient,
	tx *monarch.Transaction,
	params *monarch.UpdateTransactionParams,
	needsReview bool,
	cfg SyncMetadataConfig,
	logger *slog.Logger,
	orderID string,
) error {
	if client == nil || tx == nil {
		return nil
	}
	if params == nil {
		params = &monarch.UpdateTransactionParams{}
	}
	params.NeedsReview = &needsReview
	if cfg.OwnerUserID != nil {
		ownerID := *cfg.OwnerUserID
		params.OwnerUserID = &ownerID
	}
	if cfg.RecordSnapshot != nil {
		snap := BuildTransactionSnapshot(orderID, tx, "", false, cfg.OwnerUserID != nil)
		if err := cfg.RecordSnapshot(ctx, snap); err != nil {
			if cfg.RequireSnapshot {
				return fmt.Errorf("save snapshot of transaction %s for undo, nothing was written: %w", tx.ID, err)
			}
			logSyncWarn(logger, "Failed to record pre-sync transaction snapshot",
				"order_id", orderID,
				"transaction_id", tx.ID,
				"error", err)
		}
	}
	if err := client.UpdateTransaction(ctx, tx.ID, params); err != nil {
		return err
	}

	if cfg.SyncTagID != "" {
		merged, changed := MergeTagIDs(tx.Tags, cfg.SyncTagID)
		if changed {
			if err := client.SetTransactionTags(ctx, tx.ID, merged...); err != nil {
				logSyncWarn(logger, "Failed to apply sync tag to transaction",
					"order_id", orderID,
					"transaction_id", tx.ID,
					"tag_id", cfg.SyncTagID,
					"error", err)
			}
		}
	}

	return nil
}

// ApplySplitTransaction applies multi-category splits to a Monarch transaction
// and synchronizes NeedsReview and tags across both the parent container and
// visible child split rows.
//
// Monarch's updateTransactionSplit hides the parent from allTransactions, resets
// needsReview=false on child splits, and does not copy parent tags onto child
// splits. Therefore:
//  1. Parent NeedsReview is always updated so Monarch rules do not re-categorize it.
//  2. Whenever needsReview is true OR desiredTags is non-empty (from existing
//     user tags on tx.Tags and/or SyncTagID), GetSplits is queried so child
//     splits receive NeedsReview=true and/or the preserved+sync tag set.
func ApplySplitTransaction(
	ctx context.Context,
	client MonarchClient,
	tx *monarch.Transaction,
	splits []*monarch.TransactionSplit,
	needsReview bool,
	cfg SyncMetadataConfig,
	logger *slog.Logger,
	orderID string,
) error {
	if client == nil || tx == nil {
		return nil
	}
	splitsToWrite := splits
	if cfg.OwnerUserID != nil && len(splits) > 0 {
		splitsToWrite = make([]*monarch.TransactionSplit, len(splits))
		for i, sp := range splits {
			if sp == nil {
				continue
			}
			cp := *sp
			ownerID := *cfg.OwnerUserID
			cp.OwnerUserID = &ownerID
			splitsToWrite[i] = &cp
		}
	}
	if cfg.RecordSnapshot != nil {
		snap := BuildTransactionSnapshot(orderID, tx, "", true, cfg.OwnerUserID != nil)
		if err := cfg.RecordSnapshot(ctx, snap); err != nil {
			if cfg.RequireSnapshot {
				return fmt.Errorf("save snapshot of transaction %s for undo, nothing was written: %w", tx.ID, err)
			}
			logSyncWarn(logger, "Failed to record pre-sync split transaction snapshot",
				"order_id", orderID,
				"transaction_id", tx.ID,
				"error", err)
		}
	}
	if err := client.UpdateSplits(ctx, tx.ID, splitsToWrite); err != nil {
		return err
	}

	parentParams := &monarch.UpdateTransactionParams{
		NeedsReview: &needsReview,
	}
	if cfg.OwnerUserID != nil {
		ownerID := *cfg.OwnerUserID
		parentParams.OwnerUserID = &ownerID
	}
	if err := client.UpdateTransaction(ctx, tx.ID, parentParams); err != nil {
		logSyncWarn(logger, "Failed to update review state on split transaction",
			"order_id", orderID,
			"transaction_id", tx.ID,
			"needs_review", needsReview,
			"error", err)
	}

	desiredTags, parentTagsChanged := MergeTagIDs(tx.Tags, cfg.SyncTagID)
	if parentTagsChanged {
		if err := client.SetTransactionTags(ctx, tx.ID, desiredTags...); err != nil {
			logSyncWarn(logger, "Failed to apply sync tag to split parent transaction",
				"order_id", orderID,
				"transaction_id", tx.ID,
				"tag_id", cfg.SyncTagID,
				"error", err)
		}
	}

	if !needsReview && len(desiredTags) == 0 && cfg.OwnerUserID == nil {
		return nil
	}

	childSplits, err := client.GetSplits(ctx, tx.ID)
	if err != nil {
		logSyncWarn(logger, "Failed to load split children for metadata sync",
			"order_id", orderID,
			"transaction_id", tx.ID,
			"error", err)
		return nil
	}

	for _, child := range childSplits {
		if child == nil || strings.TrimSpace(child.ID) == "" {
			continue
		}
		childNeedsOwner := cfg.OwnerUserID != nil && !OwnerMatches(child.OwnedByUser, cfg.OwnerUserID)
		if needsReview || childNeedsOwner {
			childParams := &monarch.UpdateTransactionParams{}
			if needsReview {
				childParams.NeedsReview = &needsReview
			}
			if childNeedsOwner {
				ownerID := *cfg.OwnerUserID
				childParams.OwnerUserID = &ownerID
			}
			if err := client.UpdateTransaction(ctx, child.ID, childParams); err != nil {
				logSyncWarn(logger, "Failed to update metadata on split child transaction",
					"order_id", orderID,
					"transaction_id", child.ID,
					"parent_transaction_id", tx.ID,
					"error", err)
			}
		}
		if len(desiredTags) > 0 {
			if err := client.SetTransactionTags(ctx, child.ID, desiredTags...); err != nil {
				logSyncWarn(logger, "Failed to apply tags to split child transaction",
					"order_id", orderID,
					"transaction_id", child.ID,
					"parent_transaction_id", tx.ID,
					"error", err)
			}
		}
	}

	return nil
}

func logSyncWarn(logger *slog.Logger, msg string, args ...any) {
	if logger != nil {
		logger.Warn(msg, args...)
	}
}
