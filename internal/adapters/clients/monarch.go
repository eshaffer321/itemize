package clients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const (
	// MonarchCallPhaseIntent marks an audit event recorded immediately before a
	// Monarch write attempt is dispatched.
	MonarchCallPhaseIntent = "intent"
	// MonarchCallPhaseCompleted marks an audit event recorded after a Monarch
	// SDK attempt finishes (whether it succeeded or failed).
	MonarchCallPhaseCompleted = "completed"

	monarchQueryPageLimit = 500
)

var (
	errMonarchTransactionsNotConfigured = errors.New("monarch transactions client is not configured")
	errMonarchTagsNotConfigured         = errors.New("monarch tags service is not configured")
	errMonarchHouseholdNotConfigured    = errors.New("monarch household service is not configured")
)

// MonarchCallEvent describes a single Monarch SDK attempt for optional audit
// observers (such as sync's api_calls log).
type MonarchCallEvent struct {
	Phase         string
	Method        string
	TransactionID string
	Request       any
	Response      any
	Err           error
	Duration      time.Duration
}

// MonarchRetryPolicy configures per-operation maximum attempt counts for
// MonarchAdapter. Values <= 1 execute a single attempt with no retry.
// UpdateSplits is intentionally excluded because ambiguous split-replacement
// responses make blind replays unsafe.
type MonarchRetryPolicy struct {
	UpdateTransaction  int
	SetTransactionTags int
	ListTags           int
	CreateTag          int
	GetHousehold       int
}

// MonarchAdapterOptions configures optional logging, per-operation retry
// budgets, and per-attempt call observation for MonarchAdapter.
type MonarchAdapterOptions struct {
	Logger      *slog.Logger
	RetryPolicy MonarchRetryPolicy
	OnCall      func(ctx context.Context, event MonarchCallEvent)
}

// MonarchAdapter provides one concrete implementation of the overlapping
// Monarch SDK operations used by sync, undo, and learn while letting each
// consumer keep its own narrow interface, retry policy, and audit hook.
type MonarchAdapter struct {
	client *monarch.Client
	logger *slog.Logger
	retry  MonarchRetryPolicy
	onCall func(ctx context.Context, event MonarchCallEvent)
}

// NewMonarchAdapter wraps client with the configured retry and call-observation
// policy. Zero options execute every operation once with no retries or hooks.
func NewMonarchAdapter(client *monarch.Client, opts MonarchAdapterOptions) *MonarchAdapter {
	return &MonarchAdapter{
		client: client,
		logger: opts.Logger,
		retry:  opts.RetryPolicy,
		onCall: opts.OnCall,
	}
}

// IsRetryableMonarchError reports whether err is a transient Monarch failure
// safe to retry while ctx has not been canceled or expired.
func IsRetryableMonarchError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled) {
		return false
	}
	if monarch.IsRetryable(err) {
		return true
	}

	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// GetTransaction fetches full Monarch transaction details by ID.
func (a *MonarchAdapter) GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	if a == nil || a.client == nil || a.client.Transactions == nil {
		return nil, errMonarchTransactionsNotConfigured
	}
	start := time.Now()
	transaction, err := a.client.Transactions.Get(ctx, id)
	a.emitCompleted(ctx, id, "Transactions.Get", transaction, err, time.Since(start))
	return transaction, err
}

// GetSplits fetches the current splits for a Monarch transaction.
func (a *MonarchAdapter) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if a == nil || a.client == nil || a.client.Transactions == nil {
		return nil, errMonarchTransactionsNotConfigured
	}
	start := time.Now()
	splits, err := a.client.Transactions.GetSplits(ctx, id)
	a.emitCompleted(ctx, id, "Transactions.GetSplits", splits, err, time.Since(start))
	return splits, err
}

func wrapMonarchAuthError(err error) error {
	if err == nil || errors.Is(err, ErrMonarchAuth) || !IsRawMonarchAuthError(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrMonarchAuth, err)
}

// UpdateTransaction updates a Monarch transaction, retrying transient failures
// up to RetryPolicy.UpdateTransaction attempts.
func (a *MonarchAdapter) UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error {
	if a == nil || a.client == nil || a.client.Transactions == nil {
		return errMonarchTransactionsNotConfigured
	}
	err := a.doWithRetry(ctx, a.retry.UpdateTransaction, "transaction update", []any{"transaction_id", id}, func() error {
		a.emitIntent(ctx, id, "Transactions.Update", params)
		start := time.Now()
		updated, err := a.client.Transactions.Update(ctx, id, params)
		a.emitCompleted(ctx, id, "Transactions.Update", updated, err, time.Since(start))
		return err
	})
	return wrapMonarchAuthError(err)
}

// UpdateSplits replaces a transaction's splits in a single attempt (never
// retried because an ambiguous failure could replay over already-applied splits).
func (a *MonarchAdapter) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	if a == nil || a.client == nil || a.client.Transactions == nil {
		return errMonarchTransactionsNotConfigured
	}
	a.emitIntent(ctx, id, "Transactions.UpdateSplits", splits)
	start := time.Now()
	err := a.client.Transactions.UpdateSplits(ctx, id, splits)
	if a.onCall != nil {
		a.emitCompleted(ctx, id, "Transactions.UpdateSplits", map[string]any{
			"ok":          err == nil,
			"split_count": len(splits),
		}, err, time.Since(start))
	}
	return wrapMonarchAuthError(err)
}

// SetTransactionTags replaces a transaction's tags. When the Tags service is
// unconfigured it returns nil to preserve optional-tag behavior. Nil tagIDs are
// normalized to a non-nil empty slice so Monarch's GraphQL variable encodes []
// (clear tags) rather than null.
func (a *MonarchAdapter) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if a == nil || a.client == nil || a.client.Tags == nil {
		return nil
	}
	if tagIDs == nil {
		tagIDs = []string{}
	}
	return a.doWithRetry(ctx, a.retry.SetTransactionTags, "transaction tag update", []any{"transaction_id", id}, func() error {
		if a.onCall != nil {
			a.emitIntent(ctx, id, "Tags.SetTransactionTags", map[string]any{"tagIds": tagIDs})
		}
		start := time.Now()
		err := a.client.Tags.SetTransactionTags(ctx, id, tagIDs...)
		if a.onCall != nil {
			a.emitCompleted(ctx, id, "Tags.SetTransactionTags", map[string]any{
				"ok":        err == nil,
				"tag_count": len(tagIDs),
			}, err, time.Since(start))
		}
		return err
	})
}

// ListTags lists household transaction tags.
func (a *MonarchAdapter) ListTags(ctx context.Context) ([]*monarch.Tag, error) {
	if a == nil || a.client == nil || a.client.Tags == nil {
		return nil, errMonarchTagsNotConfigured
	}
	var tags []*monarch.Tag
	err := a.doWithRetry(ctx, a.retry.ListTags, "tag list fetch", nil, func() error {
		start := time.Now()
		var callErr error
		tags, callErr = a.client.Tags.List(ctx)
		a.emitCompleted(ctx, "", "Tags.List", tags, callErr, time.Since(start))
		return callErr
	})
	return tags, err
}

// CreateTag creates a household transaction tag, defaulting an empty color to
// config.DefaultSyncTagColor.
func (a *MonarchAdapter) CreateTag(ctx context.Context, name, color string) (*monarch.Tag, error) {
	if a == nil || a.client == nil || a.client.Tags == nil {
		return nil, errMonarchTagsNotConfigured
	}
	if color == "" {
		color = config.DefaultSyncTagColor
	}
	var tag *monarch.Tag
	err := a.doWithRetry(ctx, a.retry.CreateTag, "tag creation", []any{"tag_name", name}, func() error {
		if a.onCall != nil {
			a.emitIntent(ctx, "", "Tags.Create", map[string]any{"name": name, "color": color})
		}
		start := time.Now()
		var callErr error
		tag, callErr = a.client.Tags.Create(ctx, name, color)
		a.emitCompleted(ctx, "", "Tags.Create", tag, callErr, time.Since(start))
		return callErr
	})
	return tag, err
}

// GetHousehold fetches the current user's Monarch household and members.
func (a *MonarchAdapter) GetHousehold(ctx context.Context) (*monarch.Household, error) {
	if a == nil || a.client == nil || a.client.Household == nil {
		return nil, errMonarchHouseholdNotConfigured
	}
	var hh *monarch.Household
	err := a.doWithRetry(ctx, a.retry.GetHousehold, "household fetch", nil, func() error {
		start := time.Now()
		var callErr error
		hh, callErr = a.client.Household.Get(ctx)
		a.emitCompleted(ctx, "", "Household.Get", hh, callErr, time.Since(start))
		return callErr
	})
	return hh, err
}

// QueryTransactions pages through Monarch transactions within [startDate, endDate],
// filtering out split-child rows so callers inspect parent transactions only.
func (a *MonarchAdapter) QueryTransactions(ctx context.Context, startDate, endDate time.Time) ([]*monarch.Transaction, error) {
	if a == nil || a.client == nil || a.client.Transactions == nil {
		return nil, errMonarchTransactionsNotConfigured
	}
	var all []*monarch.Transaction
	offset := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		start := time.Now()
		list, err := a.client.Transactions.Query().
			Between(startDate, endDate).
			Limit(monarchQueryPageLimit).
			Offset(offset).
			Execute(ctx)
		a.emitCompleted(ctx, "", "Transactions.Query", list, err, time.Since(start))
		if err != nil {
			return nil, err
		}
		if list == nil {
			break
		}
		for _, tx := range list.Transactions {
			if tx != nil && !tx.IsSplitTransaction {
				all = append(all, tx)
			}
		}
		if !list.HasMore || len(list.Transactions) == 0 {
			break
		}
		if list.NextOffset > offset {
			offset = list.NextOffset
		} else {
			offset += len(list.Transactions)
		}
	}
	return all, nil
}

// ListCategories returns all Monarch transaction categories.
func (a *MonarchAdapter) ListCategories(ctx context.Context) ([]*monarch.TransactionCategory, error) {
	if a == nil || a.client == nil || a.client.Transactions == nil || a.client.Transactions.Categories() == nil {
		return nil, errMonarchTransactionsNotConfigured
	}
	start := time.Now()
	cats, err := a.client.Transactions.Categories().List(ctx)
	a.emitCompleted(ctx, "", "Transactions.Categories.List", cats, err, time.Since(start))
	return cats, err
}

func (a *MonarchAdapter) doWithRetry(
	ctx context.Context,
	maxAttempts int,
	opName string,
	logAttrs []any,
	fn func() error,
) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = fn()
		if err == nil || attempt == maxAttempts || !IsRetryableMonarchError(ctx, err) {
			return err
		}
		if a.logger != nil {
			attrs := make([]any, 0, len(logAttrs)+4)
			attrs = append(attrs, logAttrs...)
			attrs = append(attrs, "attempt", attempt, "error", err)
			a.logger.Warn("Transient "+opName+" failed; retrying", attrs...)
		}
	}
	return err
}

func (a *MonarchAdapter) emitIntent(ctx context.Context, transactionID, method string, request any) {
	if a == nil || a.onCall == nil {
		return
	}
	a.onCall(ctx, MonarchCallEvent{
		Phase:         MonarchCallPhaseIntent,
		Method:        method,
		TransactionID: transactionID,
		Request:       request,
	})
}

func (a *MonarchAdapter) emitCompleted(ctx context.Context, transactionID, method string, response any, callErr error, duration time.Duration) {
	if a == nil || a.onCall == nil {
		return
	}
	a.onCall(ctx, MonarchCallEvent{
		Phase:         MonarchCallPhaseCompleted,
		Method:        method,
		TransactionID: transactionID,
		Response:      response,
		Err:           callErr,
		Duration:      duration,
	})
}
