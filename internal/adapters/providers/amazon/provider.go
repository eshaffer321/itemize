// Package amazon provides an OrderProvider implementation backed by the
// github.com/eshaffer321/amazon-go client library.
package amazon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// IsSignInRequiredError reports whether err indicates Amazon rejected the
// session and requires re-authentication.
func IsSignInRequiredError(err error) bool {
	return errors.Is(err, amazongo.ErrSignInRequired)
}

// IsBlockedError reports whether err indicates Amazon throttled or blocked
// the request (such as a robot-check/captcha page, HTTP 503, or exhausted 429s).
func IsBlockedError(err error) bool {
	return errors.Is(err, amazongo.ErrBlocked)
}

// FatalFetchError returns a non-nil error when err represents an Amazon
// sign-in requirement, throttling/block, or caller cancellation/deadline so
// callers abort the sync instead of degrading to per-order or non-order errors.
// Per-request HTTP timeouts while ctx is still live return nil.
func FatalFetchError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if IsSignInRequiredError(err) || IsBlockedError(err) || errors.Is(err, context.Canceled) {
		return err
	}
	if ctxErr := contextErr(ctx); ctxErr != nil {
		if errors.Is(err, ctxErr) {
			return err
		}
		return ctxErr
	}
	return nil
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// validProfilePattern matches alphanumeric, dash, and underscore characters only.
var validProfilePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var chromeVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

type amazonClient interface {
	FetchOrdersWithResult(ctx context.Context, opts amazongo.FetchOptions) (amazongo.FetchResult, error)
	FetchOrder(ctx context.Context, orderID string) (*amazongo.Order, error)
	FetchTransactions(ctx context.Context, orderID string) ([]*amazongo.Transaction, error)
	HealthCheck() error
	SaveCookies() error
}

// isValidProfile checks if an account name is safe to use as an Amazon cookie account.
func isValidProfile(profile string) bool {
	if profile == "" {
		return true
	}
	return validProfilePattern.MatchString(profile)
}

// Provider implements the OrderProvider interface for Amazon.
type Provider struct {
	logger             *slog.Logger
	rateLimit          time.Duration
	profile            string
	cookieFile         string
	loadedCookieFile   string
	loadedCookieDigest [sha256.Size]byte
	hasLoadedDigest    bool
	fingerprint        *amazongo.BrowserFingerprint
	client             amazonClient
}

// ProviderConfig holds configuration for the Amazon provider.
type ProviderConfig struct {
	Profile            string // Profile/account name for multi-account support
	CookieFile         string // Optional explicit amazon-go cookie file
	BrowserFingerprint *amazongo.BrowserFingerprint
}

// NewProvider creates a new Amazon provider.
func NewProvider(logger *slog.Logger, cfg *ProviderConfig) *Provider {
	if logger == nil {
		logger = slog.Default()
	}

	profile := ""
	cookieFile := ""
	var fingerprint *amazongo.BrowserFingerprint
	if cfg != nil {
		if cfg.Profile != "" {
			if isValidProfile(cfg.Profile) {
				profile = cfg.Profile
			} else {
				logger.Warn("invalid Amazon account name ignored (must be alphanumeric, dash, or underscore)",
					slog.String("profile", cfg.Profile))
			}
		}
		cookieFile = cfg.CookieFile
		if cfg.BrowserFingerprint != nil {
			copied := *cfg.BrowserFingerprint
			fingerprint = &copied
		}
	}

	return &Provider{
		logger:      logger.With(slog.String("provider", "amazon")),
		rateLimit:   time.Second,
		profile:     profile,
		cookieFile:  cookieFile,
		fingerprint: fingerprint,
	}
}

func guidedSetupBrowserFingerprint(profile string) (*amazongo.BrowserFingerprint, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	versionPath := filepath.Join(homeDir, ".itemize", "amazon", profile, "Last Version")
	// #nosec G304 -- profile is restricted to a single safe path component,
	// and versionPath remains inside Itemize's owner-controlled profile root.
	data, err := os.ReadFile(versionPath)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(string(data))
	if !chromeVersionPattern.MatchString(version) {
		return nil, fmt.Errorf("invalid Chromium version %q in %s", version, versionPath)
	}
	majorVersion := strings.SplitN(version, ".", 2)[0]
	return &amazongo.BrowserFingerprint{
		UserAgent:       fmt.Sprintf("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36", version),
		SecCHUA:         fmt.Sprintf(`"Chromium";v="%s", "Not A(Brand";v="24"`, majorVersion),
		SecCHUAMobile:   "?0",
		SecCHUAPlatform: `"macOS"`,
	}, nil
}

// NewProviderWithClient creates a provider with an injected client for tests.
func NewProviderWithClient(logger *slog.Logger, cfg *ProviderConfig, client amazonClient) *Provider {
	provider := NewProvider(logger, cfg)
	provider.client = client
	return provider
}

// Name returns the provider identifier.
func (p *Provider) Name() string {
	return "amazon"
}

// DisplayName returns the human-readable provider name.
func (p *Provider) DisplayName() string {
	return "Amazon"
}

// FetchOrders fetches orders from Amazon within the specified date range.
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (providers.FetchResult, error) {
	if err := contextErr(ctx); err != nil {
		return providers.FetchResult{}, err
	}

	p.logger.Info("fetching orders",
		slog.Time("start_date", opts.StartDate),
		slog.Time("end_date", opts.EndDate),
		slog.Int("max_orders", opts.MaxOrders),
	)

	client, err := p.getClient()
	if err != nil {
		return providers.FetchResult{}, err
	}
	if err := client.HealthCheck(); err != nil {
		return providers.FetchResult{}, p.healthCheckError(ctx, err)
	}

	fetchResult, err := client.FetchOrdersWithResult(ctx, amazongo.FetchOptions{
		StartDate:      opts.StartDate,
		EndDate:        opts.EndDate,
		MaxOrders:      opts.MaxOrders,
		IncludeDetails: opts.IncludeDetails,
	})
	if err != nil {
		return providers.FetchResult{}, p.wrapClientError(ctx, "failed to fetch Amazon orders", err)
	}
	if err := contextErr(ctx); err != nil {
		return providers.FetchResult{}, err
	}

	partialErrors := make([]error, 0, len(fetchResult.PartialErrors))
	for _, partialErr := range fetchResult.PartialErrors {
		if partialErr == nil {
			continue
		}
		if fatalErr := p.fatalFetchError(ctx, partialErr); fatalErr != nil {
			return providers.FetchResult{}, fatalErr
		}
		partialErrors = append(partialErrors, fmt.Errorf("amazon: %w", partialErr))
	}

	orders := make([]providers.Order, 0, len(fetchResult.Orders))
	for _, amazonOrder := range fetchResult.Orders {
		if amazonOrder == nil {
			continue
		}

		order, err := p.buildOrderWithTransactions(ctx, client, amazonOrder)
		if err != nil {
			return providers.FetchResult{}, err
		}
		orders = append(orders, order)
	}

	if len(orders) == 0 && len(partialErrors) > 0 {
		return providers.FetchResult{}, fmt.Errorf("failed to fetch Amazon orders (%d failed): %w", len(partialErrors), errors.Join(partialErrors...))
	}

	p.logger.Info("processed orders",
		slog.Int("count", len(orders)),
		slog.Int("partial_errors", len(partialErrors)))
	p.saveCookies(client)

	return providers.FetchResult{
		Orders:        orders,
		PartialErrors: partialErrors,
	}, nil
}

// GetOrderDetails fetches details for a specific order.
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}

	client, err := p.getClient()
	if err != nil {
		return nil, err
	}

	amazonOrder, err := client.FetchOrder(ctx, orderID)
	if err != nil {
		return nil, p.wrapClientError(ctx, fmt.Sprintf("failed to fetch Amazon order %q", orderID), err)
	}
	if amazonOrder == nil {
		return nil, fmt.Errorf("amazon order %q not found", orderID)
	}

	order, err := p.buildOrderWithTransactions(ctx, client, amazonOrder)
	if err != nil {
		return nil, err
	}
	p.saveCookies(client)

	return order, nil
}

func (p *Provider) buildOrderWithTransactions(ctx context.Context, client amazonClient, amazonOrder *amazongo.Order) (*Order, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}

	transactions, err := client.FetchTransactions(ctx, amazonOrder.ID)
	if err != nil {
		if fatalErr := p.fatalFetchError(ctx, err); fatalErr != nil {
			return nil, fatalErr
		}
		p.logger.Warn("failed to fetch Amazon transactions",
			slog.String("order_id", amazonOrder.ID),
			slog.String("error", err.Error()))
		transactions = nil
	} else if ctxErr := contextErr(ctx); ctxErr != nil {
		return nil, ctxErr
	}

	parsedOrder := convertGoOrder(amazonOrder, transactions)
	parsedOrder.TransactionsErr = err
	return NewOrder(parsedOrder, p.logger), nil
}

// HealthCheck verifies the provider can connect and authenticate.
func (p *Provider) HealthCheck(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	client, err := p.getClient()
	if err != nil {
		return err
	}
	if err := client.HealthCheck(); err != nil {
		return p.healthCheckError(ctx, err)
	}
	return nil
}

func (p *Provider) getClient() (amazonClient, error) {
	if p.client != nil {
		return p.client, nil
	}

	cookieFile, err := p.resolvedCookieFile()
	if err != nil {
		return nil, err
	}
	fingerprint, err := p.resolveBrowserFingerprint(cookieFile)
	if err != nil {
		return nil, err
	}

	opts := []amazongo.Option{
		amazongo.WithLogger(p.logger),
		amazongo.WithRateLimit(p.rateLimit),
		amazongo.WithAutoSave(false),
	}
	if fingerprint != nil {
		opts = append(opts, amazongo.WithBrowserFingerprint(*fingerprint))
	}
	if p.profile != "" {
		opts = append(opts, amazongo.WithAccount(p.profile))
	}
	if p.cookieFile != "" {
		opts = append(opts, amazongo.WithCookieFile(p.cookieFile))
	}

	// Snapshot the file digest before amazongo.NewClient loads it so a concurrent
	// connect refresh landing during or after load is never clobbered on save.
	digest, digestErr := cookieFileDigest(cookieFile)
	if digestErr != nil {
		p.logger.Warn("failed to snapshot Amazon cookie file digest before load; cookie saves will be skipped",
			slog.String("path", cookieFile),
			slog.String("error", digestErr.Error()))
	}

	client, err := amazongo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Amazon client: %w", err)
	}
	p.loadedCookieFile = cookieFile
	p.loadedCookieDigest = digest
	p.hasLoadedDigest = digestErr == nil
	p.client = client
	return client, nil
}

func cookieFileDigest(path string) ([sha256.Size]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if !info.Mode().IsRegular() {
		return [sha256.Size]byte{}, fmt.Errorf("cookie path is not a regular file: %s", path)
	}
	// #nosec G304 -- path is the provider's validated Amazon cookie snapshot path.
	data, err := os.ReadFile(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func (p *Provider) resolveBrowserFingerprint(cookieFile string) (*amazongo.BrowserFingerprint, error) {
	if p.fingerprint != nil {
		copied := *p.fingerprint
		return &copied, nil
	}

	store, err := amazongo.NewCookieStore(cookieFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load Amazon session: %w", err)
	}
	if saved := store.BrowserFingerprint(); saved != nil {
		return saved, nil
	}
	if p.profile == "" {
		return nil, nil
	}

	fingerprint, err := guidedSetupBrowserFingerprint(p.profile)
	if err == nil {
		return fingerprint, nil
	}
	if !os.IsNotExist(err) {
		p.logger.Warn("failed to read Amazon browser version; using amazon-go default fingerprint",
			slog.String("error", err.Error()))
	}
	return nil, nil
}

func (p *Provider) saveCookies(client amazonClient) {
	cookiePath := p.loadedCookieFile
	if cookiePath == "" {
		cookiePath = p.cookieFile
	}
	if cookiePath != "" {
		if _, dirErr := os.Stat(filepath.Dir(cookiePath)); errors.Is(dirErr, os.ErrNotExist) {
			p.logger.Debug("skipping Amazon cookie save because cookie directory no longer exists", slog.String("path", cookiePath))
			return
		}
		lease, lockErr := connectadapter.AcquireAmazonCookieLease(cookiePath, "save amazon cookies")
		if lockErr != nil {
			p.logger.Warn("skipping Amazon cookie save while connect/disconnect holds lease", slog.String("error", lockErr.Error()))
			return
		}
		defer lease.Release()
		if _, statErr := os.Lstat(cookiePath); errors.Is(statErr, os.ErrNotExist) {
			p.logger.Debug("skipping Amazon cookie save because cookie snapshot was removed", slog.String("path", cookiePath))
			return
		}
		if p.loadedCookieFile != "" && !p.hasLoadedDigest {
			p.logger.Warn("skipping Amazon cookie save because cookie snapshot digest is unavailable",
				slog.String("path", cookiePath))
			return
		}
		if p.hasLoadedDigest {
			curDigest, digestErr := cookieFileDigest(cookiePath)
			if digestErr != nil {
				p.logger.Warn("skipping Amazon cookie save because cookie snapshot could not be verified",
					slog.String("path", cookiePath),
					slog.String("error", digestErr.Error()))
				return
			}
			if curDigest != p.loadedCookieDigest {
				p.logger.Info("skipping Amazon cookie save because cookie snapshot changed since load",
					slog.String("path", cookiePath))
				return
			}
		}
	}
	if err := client.SaveCookies(); err != nil {
		p.logger.Warn("failed to save Amazon cookies", slog.String("error", err.Error()))
		return
	}
	if cookiePath != "" && p.hasLoadedDigest {
		if updatedDigest, digestErr := cookieFileDigest(cookiePath); digestErr == nil {
			p.loadedCookieDigest = updatedDigest
		} else {
			p.logger.Warn("failed to refresh Amazon cookie file digest after save; subsequent cookie saves will be skipped",
				slog.String("path", cookiePath),
				slog.String("error", digestErr.Error()))
			p.hasLoadedDigest = false
		}
	}
}

func (p *Provider) loginCommand() string {
	accountArg := ""
	if p.profile != "" {
		accountArg = " -account " + p.profile
	}
	if p.cookieFile != "" {
		return fmt.Sprintf("run 'itemize amazon setup -account <name> -cookie-file %q' to authenticate", p.cookieFile)
	}
	return fmt.Sprintf("run 'itemize amazon setup%s' to authenticate", accountArg)
}

// wrappedError presents a user-facing message while keeping the original
// upstream sentinel reachable via errors.Is / errors.As.
type wrappedError struct {
	msg   string
	cause error
}

func (e *wrappedError) Error() string { return e.msg }
func (e *wrappedError) Unwrap() error { return e.cause }

func (p *Provider) authCheckError(err error) error {
	message := err.Error()
	if strings.Contains(strings.ToLower(message), "cookies are expired") {
		message = "Amazon rejected the saved cookies or opened a sign-in page"
	}
	return &wrappedError{
		msg:   fmt.Sprintf("amazon auth check failed: %s. %s", message, p.loginCommand()),
		cause: err,
	}
}

func (p *Provider) blockedError(err error) error {
	return &wrappedError{
		msg:   "Amazon is throttling or blocking requests; wait a few minutes and retry",
		cause: err,
	}
}

func (p *Provider) fatalFetchError(ctx context.Context, err error) error {
	fatal := FatalFetchError(ctx, err)
	if fatal == nil {
		return nil
	}
	switch {
	case IsSignInRequiredError(fatal):
		return p.authCheckError(fatal)
	case IsBlockedError(fatal):
		return p.blockedError(fatal)
	default:
		return fatal
	}
}

func (p *Provider) healthCheckError(ctx context.Context, err error) error {
	if fatalErr := p.fatalFetchError(ctx, err); fatalErr != nil {
		return fatalErr
	}
	// Go's net/http timeoutError matches context.DeadlineExceeded even when the
	// caller context is still active; surface timeouts directly rather than
	// blaming saved cookies.
	if errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return p.authCheckError(err)
}

func (p *Provider) wrapClientError(ctx context.Context, prefix string, err error) error {
	if fatalErr := p.fatalFetchError(ctx, err); fatalErr != nil {
		return fatalErr
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func convertGoOrder(order *amazongo.Order, transactions []*amazongo.Transaction) *ParsedOrder {
	parsed := &ParsedOrder{
		ID:       order.ID,
		Date:     order.Date,
		Total:    order.Total,
		Subtotal: order.Subtotal,
		Tax:      order.Tax,
		Shipping: order.ShippingFees,
		Items:    make([]*ParsedOrderItem, 0, len(order.Items)),
	}

	for _, item := range order.Items {
		if item == nil {
			continue
		}
		price := item.Price
		if price == 0 && item.UnitPrice != 0 && item.Quantity != 0 {
			price = item.UnitPrice * item.Quantity
		}
		quantity := int(item.Quantity)
		if quantity == 0 {
			quantity = 1
		}
		parsed.Items = append(parsed.Items, &ParsedOrderItem{
			Name:     item.Name,
			Price:    price,
			Quantity: quantity,
			SKU:      strings.TrimSpace(item.ASIN),
		})
	}

	for _, tx := range transactions {
		if tx == nil {
			continue
		}
		parsed.Transactions = append(parsed.Transactions, convertGoTransaction(tx))
	}

	return parsed
}

func convertGoTransaction(tx *amazongo.Transaction) *ParsedTransaction {
	txType := "charge"
	status := strings.ToLower(tx.Status)
	if tx.IsRefund || strings.Contains(status, "refund") {
		txType = "refund"
	}
	if strings.Contains(status, "pending") {
		txType = "pending"
	}

	description := tx.PaymentMethod
	if description == "" {
		description = tx.CardType
	}

	return &ParsedTransaction{
		Date:        tx.Date,
		Amount:      tx.Amount,
		Type:        txType,
		Last4:       tx.LastFour,
		Description: description,
	}
}
