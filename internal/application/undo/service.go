// Package undo implements `itemize undo`: it previews and reverts Monarch
// transaction mutations using pre-sync snapshots and resets local order state
// so an order can be safely re-synced without -force.
package undo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MonarchAPI is the narrow Monarch client interface needed to plan and apply undo.
type MonarchAPI interface {
	GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error)
	GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error)
	UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error
	UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error
	SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error
}

// Store is the narrow storage slice needed by the undo service.
type Store interface {
	GetRecord(orderID string) (*storage.ProcessingRecord, error)
	GetLatestProcessedRecord(provider string) (*storage.ProcessingRecord, error)
	GetOrderTransactions(orderID string) ([]storage.OrderTransaction, error)
	TransactionClaims() ([]storage.TransactionClaim, error)
	GetTransactionSnapshots(orderID string) ([]storage.TransactionSnapshot, error)
	GetAPICallsByOrderID(orderID string) ([]storage.APICall, error)
	MarkSnapshotsReverted(orderID string) error
	MarkOrderReverted(orderID, note string) error
	MarkOrderRevertedPreservingSnapshots(orderID, note string, keepTxnIDs []string) error
}

// Sentinel errors returned by Service for structured caller classification.
var (
	// ErrInvalidOptions indicates malformed or mutually exclusive undo options.
	ErrInvalidOptions = errors.New("invalid undo options")
	// ErrOrderNotFound indicates no matching order record exists in local storage.
	ErrOrderNotFound = errors.New("order not found")
	// ErrNotRevertible indicates the order's current status (for example dry-run, or failed/pending without active refund claims) cannot be reverted.
	ErrNotRevertible = errors.New("order cannot be reverted")
	// ErrAlreadyReverted indicates the order has already been reverted.
	ErrAlreadyReverted = errors.New("order has already been reverted")
)

// Options selects which order to undo.
type Options struct {
	OrderID  string
	Last     bool
	Provider string
}

// ValidateOptions checks that opts specifies either an order ID or Last
// (and only allows Provider alongside Last), wrapping ErrInvalidOptions.
func ValidateOptions(opts Options) error {
	orderID := strings.TrimSpace(opts.OrderID)
	provider := strings.TrimSpace(opts.Provider)
	if opts.Last && orderID != "" {
		return fmt.Errorf("%w: cannot specify both an order ID and -last", ErrInvalidOptions)
	}
	if !opts.Last && orderID == "" {
		return fmt.Errorf("%w: order ID or -last is required", ErrInvalidOptions)
	}
	if provider != "" && !opts.Last {
		return fmt.Errorf("%w: -provider can only be used with -last", ErrInvalidOptions)
	}
	return nil
}

// OrderSnapshots holds offline pre-mutation snapshot details for an order.
type OrderSnapshots struct {
	OrderID         string
	SnapshotOrderID string
	RelatedOrderIDs []string
	Provider        string
	Status          string
	Revertible      bool
	HasSnapshots    bool
	Snapshots       []storage.TransactionSnapshot
}

// ActionKind describes how a transaction associated with an order will be handled.
type ActionKind string

const (
	ActionRestore              ActionKind = "restore"
	ActionLegacyUnsplitOnly    ActionKind = "legacy_unsplit_only"
	ActionLegacyNoSnapshot     ActionKind = "legacy_no_snapshot"
	ActionMissingInMonarch     ActionKind = "missing_in_monarch"
	ActionCannotRestoreDeleted ActionKind = "cannot_restore_deleted"
	ActionOwnedByOtherOrder    ActionKind = "owned_by_other_order"
)

// FieldChange describes a single field mutation planned in Monarch.
type FieldChange struct {
	Field  string
	Before string
	After  string
}

// TransactionAction describes the planned operation for one Monarch transaction.
type TransactionAction struct {
	Kind                ActionKind
	Role                string
	TransactionID       string
	TargetTransactionID string
	MerchantName        string
	Amount              float64
	Date                string
	NeedUnsplit         bool
	CurrentSplitCount   int
	UpdateParams        *monarch.UpdateTransactionParams
	SetTags             bool
	TargetTagIDs        []string
	Changes             []FieldChange
	Warnings            []string
}

// Plan represents the complete read-only preview of an undo operation.
type Plan struct {
	OrderID                 string
	SnapshotOrderID         string
	RelatedOrderIDs         []string
	Provider                string
	Status                  string
	OrderDate               time.Time
	ProcessedAt             time.Time
	OrderTotal              float64
	HasSnapshots            bool
	Actions                 []TransactionAction
	Warnings                []string
	preservedSnapshotTxnIDs []string
}

// ApplyResult summarizes the changes applied by Apply.
type ApplyResult struct {
	OrderID              string
	TransactionsRestored int
	TransactionsUnsplit  int
	LocalStateReset      bool
	Warnings             []string
}

// Service plans and applies transaction rollbacks in Monarch and local storage.
type Service struct {
	Monarch MonarchAPI
	Store   Store
	Logger  *slog.Logger
}

// NewService constructs an undo Service wired to store, logger, and (when
// non-nil) the shared MonarchAdapter over monarchClient. Pass nil monarchClient
// for offline Snapshots calls.
func NewService(monarchClient *monarch.Client, store Store, logger *slog.Logger) *Service {
	var adapter MonarchAPI
	if monarchClient != nil {
		adapter = clients.NewMonarchAdapter(monarchClient, clients.MonarchAdapterOptions{Logger: logger})
	}
	return &Service{
		Monarch: adapter,
		Store:   store,
		Logger:  logger,
	}
}

func (s *Service) logger() *slog.Logger {
	if s != nil && s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

type refundGroupMeta struct {
	RefundGroupID  string   `json:"refund_group_id"`
	MemberOrderIDs []string `json:"member_order_ids"`
}

func parseRefundGroupMeta(raw string) (refundGroupMeta, bool) {
	if strings.TrimSpace(raw) == "" {
		return refundGroupMeta{}, false
	}
	var meta refundGroupMeta
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return refundGroupMeta{}, false
	}
	meta.RefundGroupID = strings.TrimSpace(meta.RefundGroupID)
	if meta.RefundGroupID == "" {
		return refundGroupMeta{}, false
	}
	return meta, true
}

func isRevertibleRecord(record *storage.ProcessingRecord) bool {
	return record != nil && !record.DryRun && (record.Status == "success" || record.Status == "provisional")
}

func (s *Service) activeRefundTransactions(record *storage.ProcessingRecord) ([]storage.OrderTransaction, error) {
	if record == nil || record.DryRun || (record.Status != "pending" && record.Status != "failed") || record.KeepsUnfinishedMerge() {
		return nil, nil
	}
	orderTxns, err := s.Store.GetOrderTransactions(record.OrderID)
	if err != nil {
		return nil, fmt.Errorf("load order transactions for %q: %w", record.OrderID, err)
	}
	var refunds []storage.OrderTransaction
	for _, ot := range orderTxns {
		if ot.SupersededAt == "" && ot.Role == storage.OrderTransactionRoleRefund && ot.TransactionID != "" {
			refunds = append(refunds, ot)
		}
	}
	return refunds, nil
}

func refundTransactionIDSet(txns []storage.OrderTransaction) map[string]bool {
	ids := make(map[string]bool, len(txns))
	for _, ot := range txns {
		ids[ot.TransactionID] = true
	}
	return ids
}

func partitionSnapshotsByTransactionID(snapshots []storage.TransactionSnapshot, allowed map[string]bool) (matched, excluded []storage.TransactionSnapshot) {
	matched = make([]storage.TransactionSnapshot, 0, len(snapshots))
	for _, snap := range snapshots {
		if allowed[snap.TransactionID] {
			matched = append(matched, snap)
		} else {
			excluded = append(excluded, snap)
		}
	}
	return matched, excluded
}

func snapshotHasWriteIntent(calls []storage.APICall, snap storage.TransactionSnapshot) bool {
	for _, call := range calls {
		if call.OrderID == snap.OrderID &&
			call.TransactionID == snap.TransactionID &&
			call.RunID == snap.RunID &&
			!call.DryRun &&
			call.Phase == "intent" &&
			(call.Method == "Transactions.Update" || call.Method == "Transactions.UpdateSplits") {
			return true
		}
	}
	return false
}

func resolveSnapshotTarget(record *storage.ProcessingRecord) (snapshotOrderID string, relatedOrderIDs []string, groupWarning string) {
	snapshotOrderID = record.OrderID
	meta, ok := parseRefundGroupMeta(record.MatchDiagnosticsJSON)
	if !ok {
		return snapshotOrderID, nil, ""
	}
	snapshotOrderID = meta.RefundGroupID
	relatedOrderIDs = uniqueNonEmptyStrings(append([]string{record.OrderID}, meta.MemberOrderIDs...))
	groupWarning = fmt.Sprintf(
		"Order %s belongs to Amazon refund group %s (%d return(s)); all Monarch credits in the group will be restored and all member return records will be reset together.",
		record.OrderID,
		meta.RefundGroupID,
		len(relatedOrderIDs),
	)
	return snapshotOrderID, relatedOrderIDs, groupWarning
}

// Snapshots inspects an order's recorded pre-mutation snapshots offline from
// local storage without requiring a Monarch client. Amazon refund-group member
// orders transparently resolve snapshots stored under meta.RefundGroupID.
func (s *Service) Snapshots(orderID string) (*OrderSnapshots, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("undo service store is not configured")
	}
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil, fmt.Errorf("%w: order ID is required", ErrInvalidOptions)
	}

	record, err := s.Store.GetRecord(orderID)
	if err != nil {
		return nil, fmt.Errorf("load order %q: %w", orderID, err)
	}
	if record == nil {
		return nil, fmt.Errorf("%w: order %q not found in local storage", ErrOrderNotFound, orderID)
	}

	revertible := isRevertibleRecord(record)
	var refundIDs map[string]bool
	if !revertible {
		refundTxns, err := s.activeRefundTransactions(record)
		if err != nil {
			return nil, err
		}
		if len(refundTxns) > 0 {
			revertible = true
			refundIDs = refundTransactionIDSet(refundTxns)
		}
	}

	snapshotOrderID, relatedOrderIDs, _ := resolveSnapshotTarget(record)
	snapshots, err := s.Store.GetTransactionSnapshots(snapshotOrderID)
	if err != nil {
		return nil, fmt.Errorf("load transaction snapshots for %q: %w", snapshotOrderID, err)
	}
	if len(refundIDs) > 0 {
		snapshots, _ = partitionSnapshotsByTransactionID(snapshots, refundIDs)
	}
	if snapshots == nil {
		snapshots = []storage.TransactionSnapshot{}
	}

	return &OrderSnapshots{
		OrderID:         record.OrderID,
		SnapshotOrderID: snapshotOrderID,
		RelatedOrderIDs: relatedOrderIDs,
		Provider:        record.Provider,
		Status:          record.Status,
		Revertible:      revertible,
		HasSnapshots:    len(snapshots) > 0,
		Snapshots:       snapshots,
	}, nil
}

// Plan resolves the target order and inspects live Monarch state without making any writes.
func (s *Service) Plan(ctx context.Context, opts Options) (*Plan, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("undo service store is not configured")
	}
	if s.Monarch == nil {
		return nil, errors.New("undo service Monarch client is not configured")
	}
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}

	orderID := strings.TrimSpace(opts.OrderID)
	provider := strings.TrimSpace(opts.Provider)

	var (
		record *storage.ProcessingRecord
		err    error
	)
	if opts.Last {
		record, err = s.Store.GetLatestProcessedRecord(provider)
		if err != nil {
			return nil, fmt.Errorf("find latest processed order: %w", err)
		}
		if record == nil {
			if provider != "" {
				return nil, fmt.Errorf("%w: no processed orders found for provider %q", ErrOrderNotFound, provider)
			}
			return nil, fmt.Errorf("%w: no processed orders found", ErrOrderNotFound)
		}
	} else {
		record, err = s.Store.GetRecord(orderID)
		if err != nil {
			return nil, fmt.Errorf("load order %q: %w", orderID, err)
		}
		if record == nil {
			return nil, fmt.Errorf("%w: order %q not found in local storage", ErrOrderNotFound, orderID)
		}
	}

	if record.DryRun || record.Status == "dry-run" {
		return nil, fmt.Errorf("%w: order %q only has a dry-run record; nothing to revert", ErrNotRevertible, record.OrderID)
	}
	if record.Status == "reverted" {
		return nil, fmt.Errorf("%w: order %q has already been reverted", ErrAlreadyReverted, record.OrderID)
	}
	var (
		refundTxns []storage.OrderTransaction
		refundIDs  map[string]bool
	)
	if !isRevertibleRecord(record) {
		refundTxns, err = s.activeRefundTransactions(record)
		if err != nil {
			return nil, err
		}
		if len(refundTxns) == 0 {
			return nil, fmt.Errorf("%w: order %q has status %q and cannot be reverted", ErrNotRevertible, record.OrderID, record.Status)
		}
		refundIDs = refundTransactionIDSet(refundTxns)
	}

	snapshotOrderID, relatedOrderIDs, groupWarning := resolveSnapshotTarget(record)

	snapshots, err := s.Store.GetTransactionSnapshots(snapshotOrderID)
	if err != nil {
		return nil, fmt.Errorf("load transaction snapshots for %q: %w", snapshotOrderID, err)
	}
	var skippedSnapshots []storage.TransactionSnapshot
	if len(refundIDs) > 0 {
		snapshots, skippedSnapshots = partitionSnapshotsByTransactionID(snapshots, refundIDs)
	}

	plan := &Plan{
		OrderID:         record.OrderID,
		SnapshotOrderID: snapshotOrderID,
		RelatedOrderIDs: relatedOrderIDs,
		Provider:        record.Provider,
		Status:          record.Status,
		OrderDate:       record.OrderDate,
		ProcessedAt:     record.ProcessedAt,
		OrderTotal:      record.OrderTotal,
		HasSnapshots:    len(snapshots) > 0,
	}
	if groupWarning != "" {
		plan.Warnings = append(plan.Warnings, groupWarning)
	}
	if len(skippedSnapshots) > 0 {
		calls, err := s.Store.GetAPICallsByOrderID(snapshotOrderID)
		if err != nil {
			return nil, fmt.Errorf("load API calls for %q: %w", snapshotOrderID, err)
		}
		kept := make([]string, 0, len(skippedSnapshots))
		for _, snap := range skippedSnapshots {
			kept = append(kept, snap.TransactionID)
			if snapshotHasWriteIntent(calls, snap) {
				runInfo := ""
				if snap.RunID != 0 {
					runInfo = fmt.Sprintf(" from run %d", snap.RunID)
				}
				plan.Warnings = append(plan.Warnings, fmt.Sprintf(
					"Non-refund transaction %s (%s) has an active snapshot and a logged Monarch write intent%s, so Monarch may already reflect itemize's changes. It will not be restored; its snapshot will be preserved.",
					snap.TransactionID, snap.Role, runInfo,
				))
			} else {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf(
					"Non-refund transaction %s (%s) has an active snapshot and will not be restored; its snapshot will be preserved.",
					snap.TransactionID, snap.Role,
				))
			}
		}
		plan.preservedSnapshotTxnIDs = uniqueNonEmptyStrings(kept)
	}

	others, err := s.otherOwners(append([]string{record.OrderID}, relatedOrderIDs...))
	if err != nil {
		return nil, err
	}

	if len(snapshots) > 0 {
		if err := s.planFromSnapshots(ctx, snapshots, others, plan); err != nil {
			return nil, err
		}
		return plan, nil
	}

	if len(refundIDs) > 0 {
		refundOnlyRecord := *record
		refundOnlyRecord.TransactionID = ""
		if err := s.planLegacy(ctx, &refundOnlyRecord, refundTxns, others, plan); err != nil {
			return nil, err
		}
		return plan, nil
	}
	orderTxns, err := s.Store.GetOrderTransactions(record.OrderID)
	if err != nil {
		return nil, fmt.Errorf("load order transactions for %q: %w", record.OrderID, err)
	}
	if err := s.planLegacy(ctx, record, orderTxns, others, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// ownership has what the orders other than those being undone own.
type ownership struct {
	byTransaction map[string][]string
	// pending has the transactions that may still be pending, so Monarch may
	// now redirect them to a posted one: those of provisional orders and the
	// secondary ones, such as refund credits, of any synced order.
	pending map[string][]string
	live    map[string]string // pending ID -> where Monarch redirects it, once looked up
}

// otherOwners loads which synced orders own each Monarch transaction, leaving
// out the orders being undone.
func (s *Service) otherOwners(undoing []string) (*ownership, error) {
	claims, err := s.Store.TransactionClaims()
	if err != nil {
		return nil, fmt.Errorf("load transactions claimed by other orders: %w", err)
	}
	skip := make(map[string]bool, len(undoing))
	for _, id := range undoing {
		skip[id] = true
	}
	o := &ownership{byTransaction: make(map[string][]string), pending: make(map[string][]string), live: make(map[string]string)}
	for _, claim := range claims {
		if skip[claim.OrderID] {
			continue
		}
		o.byTransaction[claim.TransactionID] = append(o.byTransaction[claim.TransactionID], claim.OrderID)
		if claim.Status == "provisional" || claim.Role != "" {
			o.pending[claim.TransactionID] = append(o.pending[claim.TransactionID], claim.OrderID)
		}
	}
	return o, nil
}

// ownersOf returns the owners of a live transaction. Another order's claim can
// still be stored under the pending ID that Monarch redirected from: the one
// this order recorded, or another pending one that now redirects to the same
// transaction.
func (s *Service) ownersOf(ctx context.Context, o *ownership, liveID, recordedID string) ([]string, error) {
	if owners := o.byTransaction[liveID]; len(owners) > 0 {
		return owners, nil
	}
	if owners := o.byTransaction[recordedID]; len(owners) > 0 {
		return owners, nil
	}
	// Even a transaction that kept its ID may be what another order's pending
	// one posted as.
	var owners []string
	pendingIDs := make([]string, 0, len(o.pending))
	for id := range o.pending {
		pendingIDs = append(pendingIDs, id)
	}
	sort.Strings(pendingIDs)
	for _, pendingID := range pendingIDs {
		if pendingID == recordedID {
			continue
		}
		live, looked := o.live[pendingID]
		if !looked {
			details, err := s.Monarch.GetTransaction(ctx, pendingID)
			switch {
			case errors.Is(err, monarch.ErrNotFound):
			case err != nil:
				return nil, clients.WrapMonarchError(fmt.Sprintf("fetch Monarch transaction %s", pendingID), err)
			case details != nil && details.Transaction != nil:
				live = details.ID
			}
			o.live[pendingID] = live
		}
		if live == liveID {
			owners = append(owners, o.pending[pendingID]...)
		}
	}
	return owners, nil
}

// ownedByOtherAction leaves a transaction alone that another order owns. This
// happens when the order's pending transaction posted as one that another order
// matched, or when -force moved the order to a different transaction.
func ownedByOtherAction(role, recordedID string, liveTx *monarch.Transaction, owners []string) TransactionAction {
	action := TransactionAction{
		Kind:                ActionOwnedByOtherOrder,
		Role:                role,
		TransactionID:       recordedID,
		TargetTransactionID: liveTx.ID,
		Amount:              liveTx.Amount,
		Warnings: []string{
			fmt.Sprintf("Transaction %s belongs to order %s and will be left unchanged.", liveTx.ID, strings.Join(owners, ", ")),
		},
	}
	if liveTx.Merchant != nil {
		action.MerchantName = liveTx.Merchant.Name
	}
	if !liveTx.Date.IsZero() {
		action.Date = liveTx.Date.Format("2006-01-02")
	}
	return action
}

func (s *Service) planFromSnapshots(ctx context.Context, snapshots []storage.TransactionSnapshot, others *ownership, plan *Plan) error {
	var restorable []storage.TransactionSnapshot
	var deleted []storage.TransactionSnapshot
	for _, snap := range snapshots {
		if snap.Role == storage.SnapshotRoleConsolidatedDeleted {
			deleted = append(deleted, snap)
		} else {
			restorable = append(restorable, snap)
		}
	}

	var deletedTagIDs []string
	for _, del := range deleted {
		deletedTagIDs = append(deletedTagIDs, del.OriginalTagIDs...)
	}
	deletedTagIDs = uniqueNonEmptyStrings(deletedTagIDs)

	// Prefer posted_replacement over an older pending snapshot if both point to the same live Monarch ID.
	ordered := make([]storage.TransactionSnapshot, 0, len(restorable))
	for _, snap := range restorable {
		if snap.Role == storage.SnapshotRolePostedReplacement {
			ordered = append(ordered, snap)
		}
	}
	for _, snap := range restorable {
		if snap.Role != storage.SnapshotRolePostedReplacement {
			ordered = append(ordered, snap)
		}
	}

	// Another order may own the live transaction under only one of its IDs.
	actionFor := make(map[string]int, len(ordered)) // live ID -> index in plan.Actions
	for _, snap := range ordered {
		action, err := s.buildSnapshotAction(ctx, snap, others, len(deleted), deletedTagIDs)
		if err != nil {
			return err
		}
		if action.TargetTransactionID != "" {
			if i, seen := actionFor[action.TargetTransactionID]; seen {
				if action.Kind == ActionOwnedByOtherOrder {
					plan.Actions[i] = action
				}
				continue
			}
			actionFor[action.TargetTransactionID] = len(plan.Actions)
		}
		plan.Actions = append(plan.Actions, action)
	}

	for _, del := range deleted {
		plan.Actions = append(plan.Actions, TransactionAction{
			Kind:          ActionCannotRestoreDeleted,
			Role:          del.Role,
			TransactionID: del.TransactionID,
			MerchantName:  del.OriginalMerchantName,
			Amount:        del.OriginalAmount,
			Date:          del.OriginalDate,
			Warnings: []string{
				fmt.Sprintf(
					"Deleted charge %s ($%.2f on %s, %s) was removed during multi-delivery consolidation and cannot be recreated via the Monarch API.",
					del.TransactionID,
					math.Abs(del.OriginalAmount),
					displayOr(del.OriginalDate, "unknown date"),
					displayOr(del.OriginalMerchantName, "unknown merchant"),
				),
			},
		})
	}
	return nil
}

func (s *Service) buildSnapshotAction(
	ctx context.Context,
	snap storage.TransactionSnapshot,
	others *ownership,
	deletedCount int,
	deletedTagIDs []string,
) (TransactionAction, error) {
	details, err := s.Monarch.GetTransaction(ctx, snap.TransactionID)
	if errors.Is(err, monarch.ErrNotFound) {
		return TransactionAction{
			Kind:          ActionMissingInMonarch,
			Role:          snap.Role,
			TransactionID: snap.TransactionID,
			MerchantName:  snap.OriginalMerchantName,
			Amount:        snap.OriginalAmount,
			Date:          snap.OriginalDate,
			Warnings: []string{
				fmt.Sprintf("Transaction %s (%s) no longer exists in Monarch and cannot be restored.", snap.TransactionID, snap.Role),
			},
		}, nil
	}
	if err != nil {
		return TransactionAction{}, clients.WrapMonarchError(fmt.Sprintf("fetch Monarch transaction %s", snap.TransactionID), err)
	}
	if details == nil || details.Transaction == nil {
		return TransactionAction{
			Kind:          ActionMissingInMonarch,
			Role:          snap.Role,
			TransactionID: snap.TransactionID,
			Warnings: []string{
				fmt.Sprintf("Transaction %s (%s) was not returned by Monarch and cannot be restored.", snap.TransactionID, snap.Role),
			},
		}, nil
	}

	liveTx := details.Transaction
	owners, err := s.ownersOf(ctx, others, liveTx.ID, snap.TransactionID)
	if err != nil {
		return TransactionAction{}, err
	}
	if len(owners) > 0 {
		return ownedByOtherAction(snap.Role, snap.TransactionID, liveTx, owners), nil
	}
	liveSplits, err := s.Monarch.GetSplits(ctx, liveTx.ID)
	if err != nil {
		return TransactionAction{}, clients.WrapMonarchError(fmt.Sprintf("fetch splits for Monarch transaction %s", liveTx.ID), err)
	}
	needUnsplit := len(liveSplits) > 0

	origNotes := snap.OriginalNotes
	origNeedsReview := snap.OriginalNeedsReview
	params := &monarch.UpdateTransactionParams{
		Notes:       &origNotes,
		NeedsReview: &origNeedsReview,
	}

	var warnings []string
	if snap.OriginalCategoryID != "" {
		origCatID := snap.OriginalCategoryID
		params.CategoryID = &origCatID
	} else {
		warnings = append(warnings, fmt.Sprintf("Snapshot for %s has no original category ID; category will be left unchanged.", liveTx.ID))
	}

	if snap.OwnerModified {
		origOwnerID := snap.OriginalOwnerUserID
		params.OwnerUserID = &origOwnerID
	}

	targetTagIDs := nonNilStrings(snap.OriginalTagIDs)
	migratedCount := 0
	if snap.Role == storage.SnapshotRoleConsolidatedPrimary && deletedCount > 0 {
		if len(deletedTagIDs) > 0 {
			beforeLen := len(uniqueNonEmptyStrings(targetTagIDs))
			targetTagIDs = uniqueNonEmptyStrings(append(targetTagIDs, deletedTagIDs...))
			migratedCount = len(targetTagIDs) - beforeLen
		}
		warnMsg := fmt.Sprintf(
			"Transaction %s was consolidated from %d charges; splits and metadata will be restored, while amount ($%.2f) remains unchanged because %d deleted charge(s) cannot be recreated automatically.",
			liveTx.ID,
			1+deletedCount,
			math.Abs(liveTx.Amount),
			deletedCount,
		)
		if migratedCount > 0 {
			warnMsg += fmt.Sprintf(" %d tag(s) from deleted charges will be preserved.", migratedCount)
		}
		warnings = append(warnings, warnMsg)
	}

	liveTagIDs := sortedTagIDs(liveTx.Tags)
	setTags := needUnsplit || !equalStringSlices(liveTagIDs, sortedStringsCopy(targetTagIDs))

	changes := buildRestoreChanges(liveTx, liveSplits, snap, setTags, targetTagIDs)

	merchantName := snap.OriginalMerchantName
	if liveTx.Merchant != nil && liveTx.Merchant.Name != "" {
		merchantName = liveTx.Merchant.Name
	}
	txDate := snap.OriginalDate
	if !liveTx.Date.IsZero() {
		txDate = liveTx.Date.Format("2006-01-02")
	}

	return TransactionAction{
		Kind:                ActionRestore,
		Role:                snap.Role,
		TransactionID:       snap.TransactionID,
		TargetTransactionID: liveTx.ID,
		MerchantName:        merchantName,
		Amount:              liveTx.Amount,
		Date:                txDate,
		NeedUnsplit:         needUnsplit,
		CurrentSplitCount:   len(liveSplits),
		UpdateParams:        params,
		SetTags:             setTags,
		TargetTagIDs:        targetTagIDs,
		Changes:             changes,
		Warnings:            warnings,
	}, nil
}

func (s *Service) planLegacy(
	ctx context.Context,
	record *storage.ProcessingRecord,
	orderTxns []storage.OrderTransaction,
	others *ownership,
	plan *Plan,
) error {
	plan.Warnings = append(plan.Warnings, fmt.Sprintf(
		"Order %s predates pre-sync snapshot capture; original category, notes, needsReview, and tags cannot be restored automatically.",
		record.OrderID,
	))

	deletedSet := make(map[string]bool)
	if md, err := record.GetMultiDeliveryInfo(); err == nil && md != nil && md.IsMultiDelivery {
		for _, id := range md.OriginalTransactionIDs {
			id = strings.TrimSpace(id)
			if id == "" || id == md.ConsolidatedTransactionID {
				continue
			}
			deletedSet[id] = true
			plan.Actions = append(plan.Actions, TransactionAction{
				Kind:          ActionCannotRestoreDeleted,
				Role:          storage.SnapshotRoleConsolidatedDeleted,
				TransactionID: id,
				Warnings: []string{
					fmt.Sprintf("Consolidated charge %s was deleted during multi-delivery consolidation and cannot be restored via the Monarch API.", id),
				},
			})
		}
	}

	txnIDs := collectLegacyTransactionIDs(record, orderTxns, deletedSet)
	if len(txnIDs) == 0 && len(plan.Actions) == 0 {
		plan.Warnings = append(plan.Warnings, "No Monarch transaction ID is recorded for this order; only local deduplication state will be reset.")
		return nil
	}

	actionFor := make(map[string]int, len(txnIDs)) // live ID -> index in plan.Actions
	for _, txnID := range txnIDs {
		details, err := s.Monarch.GetTransaction(ctx, txnID)
		if errors.Is(err, monarch.ErrNotFound) {
			plan.Actions = append(plan.Actions, TransactionAction{
				Kind:          ActionMissingInMonarch,
				Role:          "matched",
				TransactionID: txnID,
				Warnings: []string{
					fmt.Sprintf("Transaction %s no longer exists in Monarch and cannot be restored.", txnID),
				},
			})
			continue
		}
		if err != nil {
			return clients.WrapMonarchError(fmt.Sprintf("fetch Monarch transaction %s", txnID), err)
		}
		if details == nil || details.Transaction == nil {
			plan.Actions = append(plan.Actions, TransactionAction{
				Kind:          ActionMissingInMonarch,
				Role:          "matched",
				TransactionID: txnID,
				Warnings: []string{
					fmt.Sprintf("Transaction %s was not returned by Monarch and cannot be restored.", txnID),
				},
			})
			continue
		}

		liveTx := details.Transaction
		owners, err := s.ownersOf(ctx, others, liveTx.ID, txnID)
		if err != nil {
			return err
		}
		if i, seen := actionFor[liveTx.ID]; seen {
			if len(owners) > 0 {
				plan.Actions[i] = ownedByOtherAction("matched", txnID, liveTx, owners)
			}
			continue
		}
		actionFor[liveTx.ID] = len(plan.Actions)
		if len(owners) > 0 {
			plan.Actions = append(plan.Actions, ownedByOtherAction("matched", txnID, liveTx, owners))
			continue
		}

		liveSplits, err := s.Monarch.GetSplits(ctx, liveTx.ID)
		if err != nil {
			return clients.WrapMonarchError(fmt.Sprintf("fetch splits for Monarch transaction %s", liveTx.ID), err)
		}

		merchantName := ""
		if liveTx.Merchant != nil {
			merchantName = liveTx.Merchant.Name
		}
		txDate := ""
		if !liveTx.Date.IsZero() {
			txDate = liveTx.Date.Format("2006-01-02")
		}

		if len(liveSplits) > 0 {
			plan.Actions = append(plan.Actions, TransactionAction{
				Kind:                ActionLegacyUnsplitOnly,
				Role:                "matched",
				TransactionID:       txnID,
				TargetTransactionID: liveTx.ID,
				MerchantName:        merchantName,
				Amount:              liveTx.Amount,
				Date:                txDate,
				NeedUnsplit:         true,
				CurrentSplitCount:   len(liveSplits),
				Changes: []FieldChange{
					{
						Field:  "Splits",
						Before: fmt.Sprintf("%d split(s)", len(liveSplits)),
						After:  "unsplit",
					},
				},
				Warnings: []string{
					fmt.Sprintf("Original pre-sync category, notes, needsReview, and tags for %s were not captured; only splits will be cleared.", liveTx.ID),
				},
			})
		} else {
			plan.Actions = append(plan.Actions, TransactionAction{
				Kind:                ActionLegacyNoSnapshot,
				Role:                "matched",
				TransactionID:       txnID,
				TargetTransactionID: liveTx.ID,
				MerchantName:        merchantName,
				Amount:              liveTx.Amount,
				Date:                txDate,
				Warnings: []string{
					fmt.Sprintf("Original pre-sync metadata for %s was not captured and the transaction has no splits; Monarch transaction will be left untouched.", liveTx.ID),
				},
			})
		}
	}
	return nil
}

// Apply executes the planned Monarch restorations and then resets local order dedup state.
// If any Monarch write fails, local state is NOT marked reverted so the user can retry safely.
func (s *Service) Apply(ctx context.Context, plan *Plan) (*ApplyResult, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("undo service store is not configured")
	}
	if s.Monarch == nil {
		return nil, errors.New("undo service Monarch client is not configured")
	}
	if plan == nil || strings.TrimSpace(plan.OrderID) == "" {
		return nil, fmt.Errorf("%w: undo plan is empty", ErrInvalidOptions)
	}

	res := &ApplyResult{
		OrderID:  plan.OrderID,
		Warnings: append([]string(nil), plan.Warnings...),
	}

	for _, action := range plan.Actions {
		res.Warnings = append(res.Warnings, action.Warnings...)

		switch action.Kind {
		case ActionRestore:
			targetID := action.TargetTransactionID
			if targetID == "" {
				targetID = action.TransactionID
			}
			// Clear splits BEFORE updating parent fields so Monarch re-activates the
			// parent row and does not clobber restored metadata.
			if action.NeedUnsplit {
				if err := s.Monarch.UpdateSplits(ctx, targetID, []*monarch.TransactionSplit{}); err != nil {
					return nil, clients.WrapMonarchError(fmt.Sprintf("clear splits on Monarch transaction %s", targetID), err)
				}
				res.TransactionsUnsplit++
			}
			if action.UpdateParams != nil {
				if err := s.Monarch.UpdateTransaction(ctx, targetID, action.UpdateParams); err != nil {
					return nil, clients.WrapMonarchError(fmt.Sprintf("restore Monarch transaction %s", targetID), err)
				}
			}
			if action.SetTags {
				tags := action.TargetTagIDs
				if tags == nil {
					tags = []string{}
				}
				if err := s.Monarch.SetTransactionTags(ctx, targetID, tags...); err != nil {
					return nil, clients.WrapMonarchError(fmt.Sprintf("restore tags on Monarch transaction %s", targetID), err)
				}
			}
			res.TransactionsRestored++
			s.logger().Info("Restored Monarch transaction",
				"order_id", plan.OrderID,
				"transaction_id", targetID,
				"unsplit", action.NeedUnsplit)

		case ActionLegacyUnsplitOnly:
			targetID := action.TargetTransactionID
			if targetID == "" {
				targetID = action.TransactionID
			}
			if err := s.Monarch.UpdateSplits(ctx, targetID, []*monarch.TransactionSplit{}); err != nil {
				return nil, clients.WrapMonarchError(fmt.Sprintf("clear splits on Monarch transaction %s", targetID), err)
			}
			res.TransactionsUnsplit++
			res.TransactionsRestored++
			s.logger().Info("Cleared splits on legacy Monarch transaction",
				"order_id", plan.OrderID,
				"transaction_id", targetID)
		}
	}

	note := fmt.Sprintf("reverted via itemize undo (%d transaction(s) restored, %d unsplit)", res.TransactionsRestored, res.TransactionsUnsplit)
	if len(plan.preservedSnapshotTxnIDs) > 0 {
		note += fmt.Sprintf("; preserved %d un-reverted snapshot(s)", len(plan.preservedSnapshotTxnIDs))
	}
	if len(plan.RelatedOrderIDs) > 0 {
		for _, memberID := range plan.RelatedOrderIDs {
			rec, err := s.Store.GetRecord(memberID)
			if err != nil {
				return nil, fmt.Errorf("load related order %q: %w", memberID, err)
			}
			if rec == nil || rec.Status == "reverted" {
				continue
			}
			if err := s.Store.MarkOrderReverted(memberID, note); err != nil {
				return nil, fmt.Errorf("reset local order state for %q: %w", memberID, err)
			}
		}
		if plan.SnapshotOrderID != "" && plan.SnapshotOrderID != plan.OrderID {
			if err := s.Store.MarkSnapshotsReverted(plan.SnapshotOrderID); err != nil {
				return nil, fmt.Errorf("mark group snapshots reverted for %q: %w", plan.SnapshotOrderID, err)
			}
		}
	} else if len(plan.preservedSnapshotTxnIDs) > 0 {
		if err := s.Store.MarkOrderRevertedPreservingSnapshots(plan.OrderID, note, plan.preservedSnapshotTxnIDs); err != nil {
			return nil, fmt.Errorf("reset local order state: %w", err)
		}
	} else {
		if err := s.Store.MarkOrderReverted(plan.OrderID, note); err != nil {
			return nil, fmt.Errorf("reset local order state: %w", err)
		}
	}
	res.LocalStateReset = true
	return res, nil
}

func buildRestoreChanges(
	liveTx *monarch.Transaction,
	liveSplits []*monarch.TransactionSplit,
	snap storage.TransactionSnapshot,
	setTags bool,
	targetTagIDs []string,
) []FieldChange {
	var changes []FieldChange
	needUnsplit := len(liveSplits) > 0
	if needUnsplit {
		changes = append(changes, FieldChange{
			Field:  "Splits",
			Before: fmt.Sprintf("%d split(s)", len(liveSplits)),
			After:  "unsplit",
		})
	}
	if snap.OriginalCategoryID != "" {
		liveCatID := ""
		if liveTx.Category != nil {
			liveCatID = strings.TrimSpace(liveTx.Category.ID)
		}
		if liveCatID != strings.TrimSpace(snap.OriginalCategoryID) || needUnsplit {
			beforeCat := categoryDisplay(liveTx.Category)
			if needUnsplit {
				beforeCat = "(split)"
			}
			afterCat := displayOr(snap.OriginalCategoryName, snap.OriginalCategoryID)
			changes = append(changes, FieldChange{
				Field:  "Category",
				Before: beforeCat,
				After:  afterCat,
			})
		}
	}
	if liveTx.Notes != snap.OriginalNotes || needUnsplit {
		changes = append(changes, FieldChange{
			Field:  "Notes",
			Before: quoteOrEmpty(liveTx.Notes),
			After:  quoteOrEmpty(snap.OriginalNotes),
		})
	}
	if liveTx.NeedsReview != snap.OriginalNeedsReview || needUnsplit {
		changes = append(changes, FieldChange{
			Field:  "NeedsReview",
			Before: fmt.Sprintf("%t", liveTx.NeedsReview),
			After:  fmt.Sprintf("%t", snap.OriginalNeedsReview),
		})
	}
	if setTags {
		changes = append(changes, FieldChange{
			Field:  "Tags",
			Before: formatTagList(liveTx.Tags),
			After:  formatTargetTagList(targetTagIDs, liveTx.Tags),
		})
	}
	if snap.OwnerModified {
		liveOwnerID := ""
		if liveTx.OwnedByUser != nil {
			liveOwnerID = strings.TrimSpace(liveTx.OwnedByUser.ID)
		}
		origOwnerID := strings.TrimSpace(snap.OriginalOwnerUserID)
		if liveOwnerID != origOwnerID || needUnsplit {
			beforeOwner := ownerDisplay(liveTx.OwnedByUser)
			afterOwner := "Shared"
			if origOwnerID != "" {
				if liveTx.OwnedByUser != nil && strings.TrimSpace(liveTx.OwnedByUser.ID) == origOwnerID {
					afterOwner = ownerDisplay(liveTx.OwnedByUser)
				} else {
					afterOwner = origOwnerID
				}
			}
			changes = append(changes, FieldChange{
				Field:  "Owner",
				Before: beforeOwner,
				After:  afterOwner,
			})
		}
	}
	return changes
}

func collectLegacyTransactionIDs(record *storage.ProcessingRecord, orderTxns []storage.OrderTransaction, deletedSet map[string]bool) []string {
	seen := make(map[string]bool)
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] || deletedSet[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	add(record.TransactionID)
	for _, ot := range orderTxns {
		if ot.SupersededAt == "" {
			add(ot.TransactionID)
		}
	}
	return ids
}

func uniqueNonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func sortedStringsCopy(in []string) []string {
	out := nonNilStrings(in)
	sort.Strings(out)
	return out
}

func sortedTagIDs(tags []*monarch.Tag) []string {
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if t == nil {
			continue
		}
		id := strings.TrimSpace(t.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func categoryDisplay(cat *monarch.TransactionCategory) string {
	if cat == nil {
		return "(none)"
	}
	return displayOr(cat.Name, displayOr(cat.ID, "(none)"))
}

func ownerDisplay(u *monarch.HouseholdUser) string {
	if u == nil || strings.TrimSpace(u.ID) == "" {
		return "Shared"
	}
	return displayOr(u.DisplayName, u.ID)
}

func formatTagList(tags []*monarch.Tag) string {
	ids := sortedTagIDs(tags)
	if len(ids) == 0 {
		return "(none)"
	}
	names := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, t := range tags {
		if t == nil || strings.TrimSpace(t.ID) == "" || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		names = append(names, displayOr(t.Name, t.ID))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func formatTargetTagList(ids []string, liveTags []*monarch.Tag) string {
	if len(ids) == 0 {
		return "(none)"
	}
	nameByID := make(map[string]string, len(liveTags))
	for _, t := range liveTags {
		if t != nil && strings.TrimSpace(t.ID) != "" {
			nameByID[strings.TrimSpace(t.ID)] = displayOr(t.Name, t.ID)
		}
	}
	labels := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if name, ok := nameByID[id]; ok {
			labels = append(labels, name)
		} else {
			labels = append(labels, id)
		}
	}
	if len(labels) == 0 {
		return "(none)"
	}
	sort.Strings(labels)
	return strings.Join(labels, ", ")
}

func quoteOrEmpty(s string) string {
	if s == "" {
		return "(empty)"
	}
	const maxLen = 60
	clean := strings.ReplaceAll(s, "\n", " / ")
	runes := []rune(clean)
	if len(runes) > maxLen {
		clean = string(runes[:maxLen]) + "..."
	}
	return fmt.Sprintf("%q", clean)
}

func displayOr(val, fallback string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return fallback
}
