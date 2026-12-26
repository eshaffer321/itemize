package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/adapters/providers/target"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
)

// TargetSessionDir returns the directory where Target session files are stored,
// honoring ITEMIZE_TARGET_DIR and defaulting to ~/.itemize/target.
func TargetSessionDir() (string, error) {
	dir := os.Getenv("ITEMIZE_TARGET_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get home directory: %w", err)
		}
		dir = filepath.Join(home, ".itemize", "target")
	}
	return dir, nil
}

// TargetSessionPath returns where the Target session for account is saved:
// <ITEMIZE_TARGET_DIR>/session-<account>.json, with ITEMIZE_TARGET_DIR defaulting to ~/.itemize/target.
func TargetSessionPath(account string) (string, error) {
	dir, err := TargetSessionDir()
	if err != nil {
		return "", err
	}
	return targetgo.SessionPath(dir, account)
}

// ListTargetAccounts returns the sorted account names for saved Target sessions
// (files named session-<account>.json under TargetSessionDir).
func ListTargetAccounts() ([]string, error) {
	dir, err := TargetSessionDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read Target session directory: %w", err)
	}

	var accounts []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "session-") && strings.HasSuffix(name, ".json") {
			account := strings.TrimSuffix(strings.TrimPrefix(name, "session-"), ".json")
			if account != "" && targets.IsValidAccountName(account) {
				accounts = append(accounts, account)
			}
		}
	}
	sort.Strings(accounts)
	return accounts, nil
}

// HasTargetCredentials reports whether the session file for account exists and is non-empty.
func HasTargetCredentials(account string) (bool, string) {
	path, err := TargetSessionPath(account)
	if err != nil {
		return false, err.Error()
	}
	return checkNonEmptyCredentialFile(path)
}

// OpenTargetSession opens a saved Target session without calling EnsureFresh so
// diagnostics (itemize doctor) never block on Target's 15-minute expiry wait or
// rotate refresh tokens.
func OpenTargetSession(account string, base *slog.Logger) (*targetgo.Client, string, error) {
	targetLogger := logging.WithSystem(base, "target")
	path, err := TargetSessionPath(account)
	if err != nil {
		return nil, "", err
	}
	opts := []targetgo.ClientOption{targetgo.WithLogger(targetLogger)}
	if dir := os.Getenv("ITEMIZE_TARGET_DUMP_DIR"); dir != "" {
		opts = append(opts, targetgo.WithDumpDir(dir))
	}
	client, err := targetgo.Open(path, opts...)
	if err != nil {
		return nil, httpsec.ShortenHomePath(path), err
	}
	return client, httpsec.ShortenHomePath(path), nil
}

// targetRenewWindow: a token with less than this left is renewed before a run. Target only renews
// an expired token, so a token about to expire is waited out first (at most this long).
const targetRenewWindow = 15 * time.Minute

// NewTargetProviderWithLogger creates a Target provider deriving its logger from base.
func NewTargetProviderWithLogger(cfg *config.Config, base *slog.Logger, account string) (*target.Provider, error) {
	return NewTargetProviderWithContext(context.Background(), cfg, base, account)
}

// NewTargetProviderWithContext creates a Target provider using ctx for any expiry
// wait / token renewal so cancellations abort immediately instead of blocking up to 15m.
func NewTargetProviderWithContext(ctx context.Context, _ *config.Config, base *slog.Logger, account string) (*target.Provider, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Promote target-go's long-running expiry wait message so it remains visible
	// even on a WARN-level CLI console and stays structured in serve JSON logs.
	targetLogger := logging.PromoteMessageToWarn(
		logging.WithSystem(base, "target"),
		"waiting for the Target login to expire",
	)

	path, err := TargetSessionPath(account)
	if err != nil {
		return nil, err
	}
	opts := []targetgo.ClientOption{targetgo.WithLogger(targetLogger)}
	if dir := os.Getenv("ITEMIZE_TARGET_DUMP_DIR"); dir != "" {
		opts = append(opts, targetgo.WithDumpDir(dir))
	}
	client, err := targetgo.Open(path, opts...)
	if err != nil {
		return nil, err
	}
	if _, err := client.EnsureFresh(ctx, targetRenewWindow); err != nil {
		return nil, err
	}
	return target.NewProvider(client, targetLogger), nil
}

// RunTargetRefresh renews the account's login now and saves it.
func RunTargetRefresh(ctx context.Context, cfg *config.Config, verbose bool, account string, out io.Writer) error {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	targetLogger := logging.WithSystem(base, "target")
	path, err := TargetSessionPath(account)
	if err != nil {
		return err
	}
	client, err := targetgo.Open(path, targetgo.WithLogger(targetLogger))
	if err != nil {
		return err
	}
	if err := client.Refresh(ctx); err != nil {
		return err
	}
	exp, _ := client.Session().AccessTokenExpiry()
	_, _ = fmt.Fprintf(out, "Renewed and saved %s; the new access token expires %s.\n", path, exp.Local().Format("2006-01-02 15:04 MST"))
	return nil
}

// RunTargetSetSession reads a "Copy as cURL" (or a Cookie header) from in, checks that Target accepts
// it, and only then saves it as the account's session.
func RunTargetSetSession(ctx context.Context, account string, in io.Reader, out io.Writer) error {
	path, err := TargetSessionPath(account)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil {
		return err
	}
	session, err := targetgo.ParseSession(string(raw), time.Now().UTC())
	if err != nil {
		return err
	}

	// Test the login by replaying the request it was copied from, which target.com itself just made.
	client := targetgo.NewClient(session, targetgo.WithLogger(logging.WithSystem(nil, "target")))
	if session.SourceURL != "" {
		err = client.Check(ctx, session.SourceURL)
	} else {
		_, err = client.OrderHistory(ctx, targetgo.PurchaseOnline, 1, 10)
	}
	if err != nil {
		return fmt.Errorf("not saved, Target refused the login: %w", err)
	}
	if err := targetgo.SaveSession(path, session); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Saved to %s. Target accepted the login.\n", path)

	// Report whether the order lists itemize reads still answer (their paths have changed before).
	for _, purchaseType := range []string{targetgo.PurchaseOnline, targetgo.PurchaseStore} {
		if history, err := client.OrderHistory(ctx, purchaseType, 1, 10); err != nil {
			_, _ = fmt.Fprintf(out, "Warning: the %s order list failed: %v\n", purchaseType, err)
		} else {
			_, _ = fmt.Fprintf(out, "%s order list: %d orders on record.\n", purchaseType, history.TotalOrders)
		}
	}
	if exp, ok := session.AccessTokenExpiry(); ok {
		_, _ = fmt.Fprintf(out, "The access token in these cookies expires %s (in %s).\n",
			exp.Local().Format("2006-01-02 15:04 MST"), time.Until(exp).Round(time.Minute))
	}
	return nil
}

// TargetOrderJSON is how `itemize target orders` prints an order.
type TargetOrderJSON struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Date     string          `json:"date"`
	Total    float64         `json:"total"`
	Subtotal float64         `json:"subtotal"`
	Tax      float64         `json:"tax"`
	Items    []TargetItemRow `json:"items"`
}

// TargetItemRow is one item of TargetOrderJSON.
type TargetItemRow struct {
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
	Price    float64 `json:"price"`
	SKU      string  `json:"sku,omitempty"`
	Category string  `json:"target_category,omitempty"`
}

// PrintTargetOrders writes orders as JSON, the way itemize would see them, without touching Monarch.
func PrintTargetOrders(w io.Writer, orders []providers.Order) error {
	rows := make([]TargetOrderJSON, 0, len(orders))
	for _, order := range orders {
		row := TargetOrderJSON{
			ID:       order.GetID(),
			Date:     order.GetDate().Format(time.RFC3339),
			Total:    order.GetTotal(),
			Subtotal: order.GetSubtotal(),
			Tax:      order.GetTax(),
			Items:    []TargetItemRow{},
		}
		if o, ok := order.(*target.Order); ok {
			row.Kind = o.Kind()
		}
		for _, item := range order.GetItems() {
			row.Items = append(row.Items, TargetItemRow{
				Name:     item.GetName(),
				Quantity: item.GetQuantity(),
				Price:    item.GetPrice(),
				SKU:      item.GetSKU(),
				Category: item.GetCategory(),
			})
		}
		rows = append(rows, row)
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(rows)
}

func runTargetOrders(ctx context.Context, provider *target.Provider, flags SyncFlags, out io.Writer) error {
	var orders []providers.Order
	var partialErrors []error
	if flags.OrderID != "" {
		var err error
		orders, err = provider.FetchOrder(ctx, flags.OrderID)
		if err != nil {
			return fmt.Errorf("failed to fetch Target orders: %w", err)
		}
	} else {
		end := time.Now()
		fetched, err := provider.FetchOrders(ctx, providers.FetchOptions{
			StartDate:      end.AddDate(0, 0, -flags.LookbackDays),
			EndDate:        end,
			MaxOrders:      flags.MaxOrders,
			IncludeDetails: true,
		})
		if err != nil {
			return fmt.Errorf("failed to fetch Target orders: %w", err)
		}
		orders = fetched.Orders
		partialErrors = fetched.PartialErrors
	}
	if err := PrintTargetOrders(out, orders); err != nil {
		return fmt.Errorf("failed to print Target orders: %w", err)
	}
	if len(partialErrors) > 0 {
		return fmt.Errorf("target orders fetch incomplete (%d errors): %w", len(partialErrors), errors.Join(partialErrors...))
	}
	return nil
}
