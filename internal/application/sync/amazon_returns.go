package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

type amazonReturnProvider interface {
	FetchReturns(ctx context.Context) ([]amazonprovider.ReturnRecord, error)
}

func (o *Orchestrator) fetchAmazonReturns(ctx context.Context) ([]amazonprovider.ReturnRecord, error) {
	provider, ok := o.provider.(amazonReturnProvider)
	if !ok {
		return nil, nil
	}
	started := time.Now()
	returns, err := provider.FetchReturns(ctx)
	o.logProviderFetch("amazon_returns", map[string]any{}, map[string]any{
		"return_count": len(returns),
	}, err, time.Since(started), 0, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch Amazon returns: %w", err)
	}
	o.logger.Info("Fetched Amazon return ledger", "return_count", len(returns))
	return returns, nil
}

func (o *Orchestrator) processAmazonReturns(
	ctx context.Context,
	returns []amazonprovider.ReturnRecord,
	transactions []*monarch.Transaction,
	claims *TransactionClaims,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
	now time.Time,
	result *Result,
) {
	if o.amazonHandler == nil || result == nil {
		return
	}
	type refundGroup struct {
		key     string
		records []amazonprovider.ReturnRecord
	}
	groupsByKey := make(map[string]*refundGroup)
	groups := make([]*refundGroup, 0)
	taintedKeys := make(map[string]bool)
	for _, record := range returns {
		if opts.OrderID != "" && record.OrderID != opts.OrderID && record.RMAID != opts.OrderID {
			continue
		}
		if !returnFallsWithinLookback(record, opts.LookbackDays, now) {
			continue
		}
		refund := amazonprovider.NewRefundOrder(record)
		// Group by the credit the bank feed shows, not the Return Center total.
		key := fmt.Sprintf("%s|%.2f", record.RefundIssuedAt.Format("2006-01-02"), record.BankRefundAmount())
		if !opts.Force && o.storage != nil {
			processed, err := o.storage.IsProcessed(refund.GetID())
			if err != nil {
				// Do not call o.recordError here: avoid writing to SQLite or appending
				// a spurious processing_attempts row (status='failed') on a dedup read
				// error, including in -dry-run.
				result.ErrorCount++
				wrapped := fmt.Errorf("amazon refund %s (order %s, $%.2f): check processing status: %w", record.RMAID, record.OrderID, record.BankRefundAmount(), err)
				result.Errors = append(result.Errors, wrapped)
				o.logger.Error("Amazon refund deduplication check failed", "order_id", record.OrderID, "rma_id", record.RMAID, "error", err)
				o.recordOrderReport(result, opts, OrderReport{
					OrderID:    record.OrderID,
					OrderDate:  refund.GetDate(),
					OrderTotal: record.BankRefundAmount(),
					Outcome:    OutcomeError,
					Reason:     fmt.Sprintf("check processing status: %v", err),
				})
				taintedKeys[key] = true
				continue
			}
			if processed {
				o.logger.Debug("Skipping already processed Amazon refund", "refund_id", refund.GetID())
				continue
			}
		}
		group := groupsByKey[key]
		if group == nil {
			group = &refundGroup{key: key}
			groupsByKey[key] = group
			groups = append(groups, group)
		}
		group.records = append(group.records, record)
	}

	for _, group := range groups {
		if o.quit {
			return
		}
		if taintedKeys[group.key] {
			const skipReason = "same-amount refund group incomplete after dedup read error"
			for _, record := range group.records {
				refund := amazonprovider.NewRefundOrder(record)
				result.RefundSkippedCount++
				o.logger.Warn("Amazon refund left untouched", "order_id", record.OrderID, "rma_id", record.RMAID, "group", group.key, "reason", skipReason)
				o.recordOrderReport(result, opts, OrderReport{
					OrderID:    record.OrderID,
					OrderDate:  refund.GetDate(),
					OrderTotal: record.BankRefundAmount(),
					Outcome:    OutcomeSkipped,
					Reason:     skipReason,
				})
			}
			continue
		}
		if len(group.records) > 1 {
			o.processAmazonRefundGroup(ctx, group.key, group.records, transactions, claims, catCategories, monarchCategories, opts, result)
			continue
		}
		record := group.records[0]
		refund := amazonprovider.NewRefundOrder(record)
		refundCtx := withAuditContext(ctx, refund.GetID(), opts.DryRun)
		used := claims.usedFor(refund.GetID())
		processed, err := o.amazonHandler.ProcessRefund(refundCtx, refund, transactions, used, catCategories, monarchCategories, opts.DryRun)
		if err != nil || !processed.Processed {
			claims.settle(used, false, false, refund.GetID())
		}
		if err != nil {
			result.ErrorCount++
			wrapped := fmt.Errorf("amazon refund %s (order %s, $%.2f): %w", record.RMAID, record.OrderID, record.RefundAmount, err)
			result.Errors = append(result.Errors, wrapped)
			o.logger.Error("Amazon refund processing failed", "order_id", record.OrderID, "rma_id", record.RMAID, "error", err)
			if !opts.DryRun {
				o.recordError(refund, err.Error(), nil, nil)
			}
			o.recordOrderReport(result, opts, OrderReport{
				OrderID:    record.OrderID,
				OrderDate:  refund.GetDate(),
				OrderTotal: record.BankRefundAmount(),
				Outcome:    OutcomeError,
				Reason:     err.Error(),
			})
			continue
		}
		if processed.QuitRequested {
			o.quit = true
		}
		if handlers.IsUserSkip(processed) {
			result.RefundSkippedCount++
			o.rollbackReview(processed.Review)
			o.recordOrderReport(result, opts, OrderReport{
				OrderID:    record.OrderID,
				OrderDate:  refund.GetDate(),
				OrderTotal: record.BankRefundAmount(),
				Outcome:    OutcomeSkippedByUser,
				Reason:     processed.SkipReason,
			})
			continue
		}
		if processed.Skipped {
			result.RefundSkippedCount++
			o.logger.Warn("Amazon refund left untouched", "order_id", record.OrderID, "rma_id", record.RMAID, "reason", processed.SkipReason)
			o.recordOrderReport(result, opts, OrderReport{
				OrderID:    record.OrderID,
				OrderDate:  refund.GetDate(),
				OrderTotal: record.BankRefundAmount(),
				Outcome:    OutcomeSkipped,
				Reason:     "refund left untouched: " + processed.SkipReason,
			})
			continue
		}
		if processed.Processed {
			saveErr := o.recordSuccessWithResult(refund, processed.Transaction, processed.Splits, opts.DryRun, processed)
			o.warnLeftBehind(opts.DryRun, claims.settle(used, true, false, refund.GetID()), refund.GetID())
			o.persistReview(processed.Review)
			refundReport := buildOrderReportFromHandlerResult(refund, processed, categoryNameLookup(monarchCategories))
			refundReport.OrderID = record.OrderID
			refundReport.StagedOrderID = refund.GetID()
			if saveErr != nil {
				wrapped := wrapLedgerSaveError(opts.DryRun, saveErr)
				result.ErrorCount++
				result.Errors = append(result.Errors, fmt.Errorf("amazon refund %s (rma %s): %w", record.OrderID, record.RMAID, wrapped))
				refundReport.Outcome = OutcomeError
				refundReport.Reason = wrapped.Error()
				o.recordOrderReport(result, opts, refundReport)
				continue
			}
			result.RefundProcessedCount++
			refundReport.Outcome = OutcomeRefund
			o.recordOrderReport(result, opts, refundReport)
		}
	}
}

func (o *Orchestrator) processAmazonRefundGroup(
	ctx context.Context,
	groupKey string,
	records []amazonprovider.ReturnRecord,
	transactions []*monarch.Transaction,
	claims *TransactionClaims,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
	result *Result,
) {
	refunds := make([]*amazonprovider.RefundOrder, 0, len(records))
	memberIDs := make([]string, 0, len(records))
	for _, record := range records {
		refund := amazonprovider.NewRefundOrder(record)
		refunds = append(refunds, refund)
		memberIDs = append(memberIDs, refund.GetID())
	}
	groupCtx := withAuditContext(ctx, "amazon-refund-group:"+groupKey, opts.DryRun)
	used := claims.usedFor(memberIDs...)
	processed, skipReason, err := o.amazonHandler.ProcessRefundGroup(groupCtx, refunds, transactions, used, catCategories, monarchCategories, opts.DryRun)
	// The members share the credits: nothing tells which one belongs to which.
	defer func() {
		o.warnLeftBehind(opts.DryRun, claims.settle(used, err == nil && skipReason == "" && len(processed) == len(records), false, memberIDs...), memberIDs...)
	}()
	var groupMetaJSON string
	if !opts.DryRun {
		if rawMeta, marshalErr := json.Marshal(map[string]any{
			"refund_group_id":  "amazon-refund-group:" + groupKey,
			"member_order_ids": memberIDs,
		}); marshalErr == nil {
			groupMetaJSON = string(rawMeta)
		}
	}
	if err != nil {
		result.ErrorCount++
		wrapped := fmt.Errorf("amazon refund group %s: %w", groupKey, err)
		result.Errors = append(result.Errors, wrapped)
		o.logger.Error("Amazon refund group processing failed", "group", groupKey, "error", err)
		if !opts.DryRun && len(processed) > 0 {
			o.persistReview(processed[0].Review)
			metaResult := &handlers.ProcessResult{MatchDiagnosticsJSON: groupMetaJSON}
			for _, refund := range refunds {
				o.recordError(refund, err.Error(), metaResult, nil)
			}
		}
		o.recordOrderReport(result, opts, OrderReport{
			OrderID:   groupKey,
			Outcome:   OutcomeError,
			GroupSize: len(records),
			Reason:    err.Error(),
		})
		return
	}
	if skipReason != "" {
		result.RefundSkippedCount += len(records)
		var first *handlers.ProcessResult
		if len(processed) > 0 {
			first = processed[0]
		}
		if first != nil {
			o.rollbackReview(first.Review)
			if first.QuitRequested {
				o.quit = true
			}
			if handlers.IsUserSkip(first) {
				o.logger.Info("Amazon refund group skipped during review", "group", groupKey, "refund_count", len(records))
				o.recordOrderReport(result, opts, OrderReport{
					OrderID:   groupKey,
					Outcome:   OutcomeSkippedByUser,
					GroupSize: len(records),
					Reason:    skipReason,
				})
				return
			}
		}
		o.logger.Warn("Amazon refund group left untouched", "group", groupKey, "refund_count", len(records), "reason", skipReason)
		o.recordOrderReport(result, opts, OrderReport{
			OrderID:   groupKey,
			Outcome:   OutcomeSkipped,
			GroupSize: len(records),
			Reason:    "refund group left untouched: " + skipReason,
		})
		return
	}
	if len(processed) != len(records) {
		result.ErrorCount++
		result.Errors = append(result.Errors, fmt.Errorf("amazon refund group %s returned %d results for %d records", groupKey, len(processed), len(records)))
		return
	}
	groupItems := make([]string, 0, len(records))
	var groupSplits []SplitReport
	catNames := categoryNameLookup(monarchCategories)
	threshold := o.reviewThreshold()
	if result != nil && result.ReviewThreshold > 0 {
		threshold = result.ReviewThreshold
	}
	var saveErrs []error
	for i, refund := range refunds {
		// Record each authoritative return as complete for deduplication, but do
		// not persist an individual Monarch transaction association: Amazon and
		// the bank feed cannot identify which indistinguishable credit belongs
		// to which returned item.
		auditResult := *processed[i]
		auditResult.Transaction = nil
		if groupMetaJSON != "" {
			auditResult.MatchDiagnosticsJSON = groupMetaJSON
		}
		if saveErr := o.recordSuccessWithResult(refund, nil, processed[i].Splits, opts.DryRun, &auditResult); saveErr != nil {
			saveErrs = append(saveErrs, fmt.Errorf("%s: %w", refund.GetID(), saveErr))
		}
		if len(records[i].Items) > 0 {
			groupItems = append(groupItems, records[i].Items[0].Name)
		}
		for _, c := range processed[i].Categorizations {
			tallyReportSources(OrderReport{
				ReviewThreshold: threshold,
				Splits: []SplitReport{{
					Items: []ItemReport{{
						Source:            c.Source,
						CacheSource:       c.CacheSource,
						Confidence:        c.Confidence,
						ConfidenceUnknown: c.ConfidenceUnknown,
						NeedsReview:       c.NeedsReview,
					}},
				}},
			}, &result.Sources)
		}
	}
	if len(processed) > 0 {
		o.persistReview(processed[0].Review)
		bankAmount := records[0].BankRefundAmount()
		groupSplits = []SplitReport{{
			CategoryID:   processed[0].CategoryID,
			CategoryName: resolveCategoryName(processed[0].CategoryID, processed[0].CategoryName, processed[0].MonarchNotes, catNames),
			Amount:       bankAmount,
		}}
		var issued time.Time
		if records[0].RefundIssuedAt != nil {
			issued = *records[0].RefundIssuedAt
		}
		groupReport := OrderReport{
			OrderID:                 groupKey,
			OrderDate:               issued,
			OrderTotal:              bankAmount,
			Outcome:                 OutcomeRefundGroup,
			TransactionAmount:       bankAmount,
			MatchedTransactionCount: len(processed),
			Splits:                  groupSplits,
			GroupSize:               len(records),
			GroupItems:              groupItems,
			ReviewThreshold:         threshold,
		}
		if len(saveErrs) > 0 {
			wrapped := wrapLedgerSaveError(opts.DryRun, errors.Join(saveErrs...))
			result.ErrorCount++
			result.Errors = append(result.Errors, fmt.Errorf("amazon refund group %s: %w", groupKey, wrapped))
			groupReport.Outcome = OutcomeError
			groupReport.Reason = singleLineError(wrapped)
		}
		result.OrderReports = append(result.OrderReports, groupReport)
		if opts.OrderCallback != nil {
			opts.OrderCallback(groupReport)
		}
	}
	if len(saveErrs) == 0 {
		result.RefundProcessedCount += len(processed)
	}
}

func returnFallsWithinLookback(record amazonprovider.ReturnRecord, lookbackDays int, now time.Time) bool {
	if record.RefundIssuedAt == nil {
		return false
	}
	cutoff := now.AddDate(0, 0, -lookbackDays)
	issuedKey := dateKey(*record.RefundIssuedAt)
	return issuedKey >= dateKey(cutoff) && issuedKey <= dateKey(now)
}

func dateKey(value time.Time) int {
	year, month, day := value.Date()
	return year*10000 + int(month)*100 + day
}
