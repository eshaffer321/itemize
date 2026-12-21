package connect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

const (
	TargetCostco             = "costco"
	costcoOrdersURL          = "https://www.costco.com/myaccount/#/app/all/orderhistory"
	costcoOrigin             = "https://www.costco.com"
	costcoSignInHost         = "signin.costco.com"
	maxCostcoValRetries      = 3
	costcoPollInterval       = 500 * time.Millisecond
	costcoValTimeout         = 30 * time.Second
	maxCostcoValidationBytes = 1 << 20 // 1 MiB
	MaxCostcoTokenFileBytes  = maxCookieSnapshotBytes
)

var (
	ErrCostcoTokenNotFound   = errors.New("costco tokens not found")
	ErrCostcoTokenSymlink    = errors.New("costco token path is a symlink")
	ErrCostcoTokenNonRegular = errors.New("costco token path is not a regular file")
	ErrCostcoTokenEmpty      = errors.New("costco token file is empty")
	ErrCostcoTokenTooLarge   = errors.New("costco token file exceeds maximum size")

	ErrCostcoConfigNotFound   = errors.New("costco session config not found")
	ErrCostcoConfigSymlink    = errors.New("costco session config path is a symlink")
	ErrCostcoConfigNonRegular = errors.New("costco session config path is not a regular file")
	ErrCostcoConfigEmpty      = errors.New("costco session config file is empty")
	ErrCostcoConfigTooLarge   = errors.New("costco session config file exceeds maximum size")
	errCostcoConfigMalformed  = errors.New("costco session config file is malformed")
)

// CostcoStoredConfig preserves the legacy email until disconnect removes it.
type CostcoStoredConfig struct {
	Email           string `json:"email"`
	WarehouseNumber string `json:"warehouse_number"`
}

type costcoCapturedSession struct {
	Tokens           *costcogo.StoredTokens
	Email            string
	Warehouse        string
	RequestWarehouse string
}

// CostcoConnector guides Costco sign-in in an ephemeral isolated Chromium
// window with zero page CDP during authentication (reading MSAL tokens from
// post-login DOMStorage on www.costco.com), or imports a pasted OAuth token
// response JSON, validates the session live against Costco's GraphQL endpoint
// without mutating process-global state, and atomically writes
// ~/.costco/tokens.json and ~/.costco/config.json with 0600 permissions.
type CostcoConnector struct {
	cfg             *config.Config
	logger          *slog.Logger
	launchBrowser   func(ctx context.Context, opts browserauth.LaunchOptions) (browserSession, error)
	validateTokens  func(ctx context.Context, tokens *costcogo.StoredTokens, warehouse string) error
	httpClient      *http.Client
	graphQLEndpoint string
	pollInterval    time.Duration
	valTimeout      time.Duration
	now             func() time.Time
	renameFile      func(oldpath, newpath string) error
}

// NewCostcoConnector constructs a CostcoConnector.
func NewCostcoConnector(cfg *config.Config, logger *slog.Logger) *CostcoConnector {
	c := &CostcoConnector{
		cfg:             cfg,
		logger:          logger,
		launchBrowser:   defaultLaunchBrowser,
		httpClient:      httpsec.NewSafeClient(costcoValTimeout, "Costco", true),
		graphQLEndpoint: costcogo.GraphQLEndpoint,
		pollInterval:    costcoPollInterval,
		valTimeout:      costcoValTimeout,
		now:             time.Now,
		renameFile:      os.Rename,
	}
	c.validateTokens = c.defaultValidateTokens
	return c
}

// DefaultCostcoDir returns the base Costco credential directory (~/.costco),
// honoring COSTCO_TEST_CONFIG_PATH verbatim to match costco-go's path resolution.
func DefaultCostcoDir() (string, error) {
	if override := os.Getenv("COSTCO_TEST_CONFIG_PATH"); override != "" {
		return override, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".costco"), nil
}

// CostcoDirForAccount returns the Costco credential directory for account:
// legacy ~/.costco when account is empty, or ~/.costco/accounts/<account> for a
// named account. Account names are validated via targets.ValidateAccountName to
// prevent path traversal.
func CostcoDirForAccount(account string) (string, error) {
	acct := strings.TrimSpace(account)
	if err := targets.ValidateAccountName(targets.ProviderCostco, acct); err != nil {
		return "", err
	}
	base, err := DefaultCostcoDir()
	if err != nil {
		return "", err
	}
	if acct == "" {
		return base, nil
	}
	return filepath.Join(base, "accounts", acct), nil
}

// CostcoDisplayPath returns the shortened display path for a Costco credential
// or config file, honoring COSTCO_TEST_CONFIG_PATH via CostcoDirForAccount and
// falling back to tilde-prefixed ~/.costco/ paths if home lookup fails.
func CostcoDisplayPath(account, filename string) string {
	acct := strings.TrimSpace(account)
	if dir, err := CostcoDirForAccount(acct); err == nil {
		return httpsec.ShortenHomePath(filepath.Join(dir, filename))
	}
	if acct == "" {
		return "~/.costco/" + filename
	}
	return fmt.Sprintf("~/.costco/accounts/%s/%s", acct, filename)
}

// CostcoTokenPathForAccount returns the canonical Costco tokens path for
// account (~/.costco/tokens.json or ~/.costco/accounts/<account>/tokens.json).
func CostcoTokenPathForAccount(account string) (string, error) {
	dir, err := CostcoDirForAccount(account)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "tokens.json"), nil
}

// CostcoConfigPathForAccount returns the canonical Costco config path for
// account (~/.costco/config.json or ~/.costco/accounts/<account>/config.json).
func CostcoConfigPathForAccount(account string) (string, error) {
	dir, err := CostcoDirForAccount(account)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// ListCostcoAccounts returns the sorted names of saved Costco named accounts
// discovered under ~/.costco/accounts/<name>/. Accounts with broken or
// malformed token/config files are included so doctor and sync surface loud
// failures rather than silently skipping them.
func ListCostcoAccounts() ([]string, error) {
	base, err := DefaultCostcoDir()
	if err != nil {
		return nil, err
	}
	return listNamedCostcoAccountsIn(base)
}

func listNamedCostcoAccountsIn(base string) ([]string, error) {
	accountsDir := filepath.Join(base, "accounts")
	entries, err := os.ReadDir(accountsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read Costco accounts directory: %w", err)
	}

	var accounts []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == "" || !targets.IsValidAccountName(name) {
			continue
		}
		if hasCostcoDirState(filepath.Join(accountsDir, name), name) {
			accounts = append(accounts, name)
		}
	}
	sort.Strings(accounts)
	return accounts, nil
}

// DiscoverCostcoState inspects ~/.costco/ and ~/.costco/accounts/* once,
// returning all runnable/broken Costco accounts ("" first if legacy ~/.costco/
// has state, followed by sorted named accounts) plus whether
// ~/.costco/accounts/default/ contains any token or config file on disk
// (including empty or config-only remnants after disconnect).
func DiscoverCostcoState() (accounts []string, hasNamedDefault bool, err error) {
	base, err := DefaultCostcoDir()
	if err != nil {
		return nil, false, err
	}
	named, err := listNamedCostcoAccountsIn(base)
	if err != nil {
		return nil, false, err
	}
	if hasCostcoDirState(base, "") {
		accounts = append(accounts, "")
	}
	accounts = append(accounts, named...)
	hasNamedDefault = hasCostcoDirFiles(filepath.Join(base, "accounts", "default"))
	return accounts, hasNamedDefault, nil
}

// ListAllCostcoAccounts returns all discovered Costco accounts on disk:
// "" first if the legacy ~/.costco/ directory has tokens or broken credential
// files, followed by sorted named accounts from ~/.costco/accounts/<name>/.
func ListAllCostcoAccounts() ([]string, error) {
	accounts, _, err := DiscoverCostcoState()
	return accounts, err
}

// HasCostcoNamedDefault reports whether ~/.costco/accounts/default/ contains
// any token or config file (valid, empty, config-only, or malformed), so legacy
// ~/.costco/ operations stay isolated from a distinct named "default" account.
func HasCostcoNamedDefault() (bool, error) {
	base, err := DefaultCostcoDir()
	if err != nil {
		return false, err
	}
	return hasCostcoDirFiles(filepath.Join(base, "accounts", "default")), nil
}

func hasCostcoDirFiles(dir string) bool {
	for _, name := range []string{"tokens.json", "config.json"} {
		_, err := os.Lstat(filepath.Join(dir, name))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func hasCostcoDirState(dir, account string) bool {
	tokPath := filepath.Join(dir, "tokens.json")
	if _, err := InspectCostcoTokenFile(tokPath, account); err != nil {
		if !errors.Is(err, ErrCostcoTokenNotFound) && !errors.Is(err, ErrCostcoTokenEmpty) {
			return true
		}
	} else {
		tokens, loadErr := LoadCostcoTokens(tokPath, account)
		if loadErr != nil {
			return true
		}
		if tokens != nil && (strings.TrimSpace(tokens.IDToken) != "" || strings.TrimSpace(tokens.RefreshToken) != "") {
			return true
		}
	}

	cfgPath := filepath.Join(dir, "config.json")
	if _, err := InspectCostcoConfigFile(cfgPath, account); err != nil {
		if !errors.Is(err, ErrCostcoConfigNotFound) && !errors.Is(err, ErrCostcoConfigEmpty) {
			return true
		}
	} else {
		if _, loadErr := LoadCostcoConfig(cfgPath, account); loadErr != nil {
			return true
		}
	}
	return false
}

// AcquireCostcoTokenLease acquires the shared cross-process advisory lease for
// tokenPath so connect, disconnect, and sync serialize safely.
func AcquireCostcoTokenLease(tokenPath, operation string) (*procguard.Guard, error) {
	return acquireResourceLease(TargetCostco, tokenPath, operation)
}

// AcquireCostcoTokenLeaseIfDirExists acquires the shared Costco token lease
// only when tokenPath's parent directory already exists, returning
// ErrCostcoTokenNotFound with an account-aware remediation command without
// creating missing directories otherwise.
func AcquireCostcoTokenLeaseIfDirExists(tokenPath, account, operation string) (*procguard.Guard, error) {
	fixCmd := targets.FixCommand(targets.ProviderCostco, strings.TrimSpace(account), "")
	return acquireResourceLeaseIfDirExists(
		TargetCostco,
		tokenPath,
		operation,
		fmt.Errorf("%w (%s); run '%s'", ErrCostcoTokenNotFound, tokenPath, fixCmd),
	)
}

func costcoTokenInspectSpec(account string) snapshotInspectSpec {
	return snapshotInspectSpec{
		label:       "Costco token",
		fixCmd:      targets.FixCommand(targets.ProviderCostco, strings.TrimSpace(account), ""),
		maxBytes:    MaxCostcoTokenFileBytes,
		errNotFound: ErrCostcoTokenNotFound,
		errSymlink:  ErrCostcoTokenSymlink,
		errNonReg:   ErrCostcoTokenNonRegular,
		errEmpty:    ErrCostcoTokenEmpty,
		errTooLarge: ErrCostcoTokenTooLarge,
	}
}

func costcoConfigInspectSpec(account string) snapshotInspectSpec {
	return snapshotInspectSpec{
		label:       "Costco config",
		fixCmd:      targets.FixCommand(targets.ProviderCostco, strings.TrimSpace(account), ""),
		maxBytes:    MaxCostcoTokenFileBytes,
		errNotFound: ErrCostcoConfigNotFound,
		errSymlink:  ErrCostcoConfigSymlink,
		errNonReg:   ErrCostcoConfigNonRegular,
		errEmpty:    ErrCostcoConfigEmpty,
		errTooLarge: ErrCostcoConfigTooLarge,
	}
}

// InspectCostcoTokenFile validates metadata for a Costco tokens file without
// following a leaf symlink (Lstat), enforcing regular, non-empty, <= 4 MiB
// invariants uniformly across Status, discovery, doctor, and sync.
func InspectCostcoTokenFile(path, account string) (os.FileInfo, error) {
	return inspectSnapshotFile(path, costcoTokenInspectSpec(account))
}

// InspectCostcoConfigFile validates metadata for a Costco config file without
// following a leaf symlink (Lstat), enforcing regular, non-empty, <= 4 MiB
// invariants uniformly across discovery, doctor, sync, and connect.
func InspectCostcoConfigFile(path, account string) (os.FileInfo, error) {
	return inspectSnapshotFile(path, costcoConfigInspectSpec(account))
}

// LoadCostcoTokens safely opens path without following a leaf symlink,
// validates the opened regular file, and decodes ~/.costco/tokens.json without
// a path-based reopen. Missing or zero-byte files return (nil, nil); broken
// paths (symlink, non-regular, >4 MiB) return typed ErrCostcoToken* sentinels.
func LoadCostcoTokens(path, account string) (*costcogo.StoredTokens, error) {
	data, err := readSnapshotFile(path, costcoTokenInspectSpec(account))
	if err != nil {
		if errors.Is(err, ErrCostcoTokenNotFound) || errors.Is(err, ErrCostcoTokenEmpty) {
			return nil, nil
		}
		return nil, err
	}
	var stored costcogo.StoredTokens
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("parse Costco token file: %w", err)
	}
	return &stored, nil
}

// LoadCostcoConfig safely opens path without following a leaf symlink,
// validates the opened regular file, and decodes ~/.costco/config.json without
// a path-based reopen. Missing or zero-byte files return (nil, nil); broken
// paths (symlink, non-regular, >4 MiB) return typed ErrCostcoConfig* sentinels.
func LoadCostcoConfig(path, account string) (*CostcoStoredConfig, error) {
	data, err := readSnapshotFile(path, costcoConfigInspectSpec(account))
	if err != nil {
		if errors.Is(err, ErrCostcoConfigNotFound) || errors.Is(err, ErrCostcoConfigEmpty) {
			return nil, nil
		}
		return nil, err
	}
	var stored CostcoStoredConfig
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("parse Costco config file: %w: %w", errCostcoConfigMalformed, err)
	}
	return &stored, nil
}

func (c *CostcoConnector) currentTime() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *CostcoConnector) Descriptor() appconnect.TargetDescriptor {
	return appconnect.TargetDescriptor{
		Name:             TargetCostco,
		DisplayName:      "Costco",
		SupportsAccounts: true,
		SupportsPaste:    true,
	}
}

func (c *CostcoConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	acct := strings.TrimSpace(req.Account)
	tokenPath, err := CostcoTokenPathForAccount(acct)
	if err != nil {
		return "", err
	}
	return "file:" + filepath.Clean(tokenPath), nil
}

func (c *CostcoConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	discovered, err := ListAllCostcoAccounts()
	if err != nil {
		return appconnect.TargetStatus{}, err
	}

	var (
		connected       []string
		earliest        time.Time
		hasLegacy       bool
		hasNamedDefault bool
	)
	for _, acct := range discovered {
		tokPath, pErr := CostcoTokenPathForAccount(acct)
		if pErr != nil {
			return appconnect.TargetStatus{}, pErr
		}
		stored, lErr := LoadCostcoTokens(tokPath, acct)
		if lErr != nil {
			return appconnect.TargetStatus{}, lErr
		}
		if stored != nil && (strings.TrimSpace(stored.IDToken) != "" || strings.TrimSpace(stored.RefreshToken) != "") {
			connected = append(connected, acct)
			switch acct {
			case "":
				hasLegacy = true
			case "default":
				hasNamedDefault = true
			}
			if !stored.TokenExpiry.IsZero() && (earliest.IsZero() || stored.TokenExpiry.Before(earliest)) {
				earliest = stored.TokenExpiry
			}
		}
	}

	if len(connected) == 0 {
		return appconnect.TargetStatus{Connected: false, Source: "file"}, nil
	}

	hasDuplicateDefault := hasLegacy && hasNamedDefault
	labels := make([]string, 0, len(connected))
	for _, acct := range connected {
		switch {
		case acct == "" && hasDuplicateDefault:
			labels = append(labels, "~/.costco")
		case acct == "":
			labels = append(labels, "default")
		default:
			labels = append(labels, acct)
		}
	}
	sort.Strings(labels)
	return appconnect.TargetStatus{
		Connected: true,
		Accounts:  labels,
		Source:    "file",
		ExpiresAt: earliest,
	}, nil
}

func (c *CostcoConnector) Connect(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if req.PasteInput != "" {
		return c.connectPaste(ctx, req, emit, commit)
	}
	return c.connectBrowser(ctx, req, emit, commit)
}

func (c *CostcoConnector) connectPaste(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if strings.TrimSpace(req.BrowserPath) != "" {
		return nil, errors.New("cannot combine -paste with -browser")
	}

	captured, err := ParseCostcoPasteInput(req.PasteInput, c.currentTime())
	if err != nil {
		return nil, err
	}

	account := strings.TrimSpace(req.Account)
	tokenPath, err := CostcoTokenPathForAccount(account)
	if err != nil {
		return nil, err
	}
	configPath, err := CostcoConfigPathForAccount(account)
	if err != nil {
		return nil, err
	}

	leaseOp := "connect costco"
	if account != "" {
		leaseOp = "connect costco:" + account
	}
	lease, err := AcquireCostcoTokenLease(tokenPath, leaseOp)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	reqWarehouse, persistWarehouse, err := resolveCostcoWarehouseForAccount(configPath, c.cfg, account, "")
	if err != nil {
		return nil, err
	}
	emit(appconnect.StateValidating, "Validating pasted Costco session...")
	if err := c.validateTokens(ctx, captured.Tokens, reqWarehouse); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("costco rejected the pasted session: %w", err)
	}

	captured.RequestWarehouse = reqWarehouse
	captured.Warehouse = persistWarehouse
	return c.persistCostcoSession(account, tokenPath, configPath, captured, commit)
}

func (c *CostcoConnector) connectBrowser(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (summary *appconnect.ConnectionSummary, err error) {
	account := strings.TrimSpace(req.Account)
	tokenPath, err := CostcoTokenPathForAccount(account)
	if err != nil {
		return nil, err
	}
	configPath, err := CostcoConfigPathForAccount(account)
	if err != nil {
		return nil, err
	}

	leaseOp := "connect costco"
	if account != "" {
		leaseOp = "connect costco:" + account
	}
	lease, err := AcquireCostcoTokenLease(tokenPath, leaseOp)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	// Fail fast before launching Chrome if config.json is unreadable or unsafe.
	if _, _, err := resolveCostcoWarehouseForAccount(configPath, c.cfg, account, ""); err != nil {
		return nil, err
	}

	emit(appconnect.StateStarting, "Launching browser for Costco sign-in...")
	sess, err := c.launchBrowser(ctx, browserauth.LaunchOptions{
		BinaryPath: req.BrowserPath,
		StartURL:   costcoOrdersURL,
		Ephemeral:  true,
		Logger:     c.logger,
	})
	if err != nil {
		if errors.Is(err, browserauth.ErrBrowserUnsupported) {
			pasteCmd := targets.FixCommand(targets.ProviderCostco, account, "") + " -paste"
			return nil, fmt.Errorf("%w; use '%s' instead", err, pasteCmd)
		}
		return nil, err
	}
	browserClosed := false
	defer func() {
		if browserClosed {
			return
		}
		if closeErr := sess.Close(); closeErr != nil {
			wrapped := fmt.Errorf("close Costco sign-in browser: %w", closeErr)
			if err != nil {
				err = errors.Join(err, wrapped)
			} else {
				err = wrapped
			}
		}
	}()

	emit(appconnect.StateWaitingForLogin, "Sign in to Costco in the browser window. Itemize will continue automatically once authenticated...")

	var (
		sawSignIn bool
		retries   = validationRetryTracker{
			target:      TargetCostco,
			displayName: "Costco",
			maxRetries:  maxCostcoValRetries,
			emit:        emit,
		}
	)

	captured, err := pollBrowserTargets(ctx, sess, c.pollInterval, func(targets []browserauth.TargetInfo) (*costcoCapturedSession, bool, error) {
		if hasCostcoSignInTarget(targets) {
			sawSignIn = true
			return nil, false, nil
		}
		if !sawSignIn {
			// Ephemeral Chrome always starts signed out; strictly keep zero
			// page-level CDP attached until signin.costco.com has been observed
			// and navigation returns to www.costco.com.
			return nil, false, nil
		}
		pageTarget, ok := findAuthenticatedCostcoPage(targets)
		if !ok {
			return nil, false, nil
		}

		localEntries, lOK, lErr := readCostcoDOMStorage(ctx, sess, pageTarget.TargetID, true)
		if lErr != nil || !lOK {
			return nil, false, lErr
		}

		// Keep the localStorage-only fast path when no active-account metadata
		// is present or the active account already has a complete pair; if
		// active-account metadata is present without a complete pair in
		// localStorage, read sessionStorage while keeping the active-account
		// filter enforced so another cached account is never saved instead.
		cand, found := extractCostcoMSALSession(localEntries, nil, c.currentTime())
		if !found {
			sessionEntries, sOK, sErr := readCostcoDOMStorage(ctx, sess, pageTarget.TargetID, false)
			if sErr != nil || !sOK {
				return nil, false, sErr
			}
			cand, found = extractCostcoMSALSession(localEntries, sessionEntries, c.currentTime())
		}
		if !found {
			return nil, false, nil
		}

		reqWarehouse, persistWarehouse, wErr := resolveCostcoWarehouseForAccount(configPath, c.cfg, account, cand.Warehouse)
		if wErr != nil {
			return nil, false, wErr
		}
		cand.RequestWarehouse = reqWarehouse
		cand.Warehouse = persistWarehouse

		emit(appconnect.StateValidating, "Validating Costco session...")
		if valErr := c.validateTokens(ctx, cand.Tokens, reqWarehouse); valErr != nil {
			if failErr := retries.handleFailure(ctx, hashCostcoTokens(cand.Tokens), valErr); failErr != nil {
				return nil, false, failErr
			}
			return nil, false, nil
		}
		return cand, true, nil
	})
	if err != nil {
		return nil, err
	}

	// Close the ephemeral browser before entering StateCommitting so Wait
	// reports the settled credential write without blocking on teardown, and
	// abort the commit if Chromium teardown fails.
	browserClosed = true
	if closeErr := sess.Close(); closeErr != nil {
		return nil, fmt.Errorf("close Costco sign-in browser before saving session: %w", closeErr)
	}
	return c.persistCostcoSession(account, tokenPath, configPath, captured, commit)
}

func readCostcoDOMStorage(
	ctx context.Context,
	sess browserSession,
	targetID string,
	isLocalStorage bool,
) ([]browserauth.DOMStorageEntry, bool, error) {
	entries, err := sess.GetDOMStorageItems(ctx, targetID, costcoOrigin, isLocalStorage)
	if err != nil {
		if fatalErr, fatal := classifyBrowserPollErr(sess, err); fatal {
			return nil, false, fatalErr
		}
		return nil, false, nil
	}
	return entries, true, nil
}

func (c *CostcoConnector) persistCostcoSession(
	account, tokenPath, configPath string,
	captured *costcoCapturedSession,
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if captured == nil || captured.Tokens == nil {
		return nil, errors.New("costco session is empty")
	}
	persistWarehouse := strings.TrimSpace(captured.Warehouse)
	displayWarehouse := strings.TrimSpace(captured.RequestWarehouse)
	if displayWarehouse == "" {
		displayWarehouse = persistWarehouse
	}
	if displayWarehouse == "" {
		displayWarehouse = costcogo.DefaultWarehouse
	}

	var cfgForFallback *config.Config
	if account == "" {
		cfgForFallback = c.cfg
	}
	if err := commit(func(_ context.Context) error {
		return replaceCostcoCredentials(account, tokenPath, configPath, captured.Tokens, captured.Email, persistWarehouse, cfgForFallback, c.renameFile)
	}); err != nil {
		return nil, fmt.Errorf("failed to save Costco session: %w", err)
	}

	return &appconnect.ConnectionSummary{
		Target:          TargetCostco,
		Account:         account,
		StorageBackend:  "file",
		StorageLocation: tokenPath,
		ExpiresAt:       captured.Tokens.TokenExpiry,
		Details: map[string]any{
			"warehouse":         displayWarehouse,
			"has_refresh_token": strings.TrimSpace(captured.Tokens.RefreshToken) != "",
		},
	}, nil
}

func (c *CostcoConnector) Disconnect(_ context.Context, account string) (*appconnect.DisconnectSummary, error) {
	acct := strings.TrimSpace(account)
	tokenPath, err := CostcoTokenPathForAccount(acct)
	if err != nil {
		return nil, err
	}
	configPath, err := CostcoConfigPathForAccount(acct)
	if err != nil {
		return nil, err
	}

	leaseOp := "disconnect costco"
	retryCmd := "itemize disconnect costco"
	if acct != "" {
		leaseOp = "disconnect costco:" + acct
		retryCmd = "itemize disconnect costco -account " + acct
	}
	lease, lockErr := acquireResourceLeaseIfDirExists(TargetCostco, tokenPath, leaseOp, appconnect.ErrNotConnected)
	if lockErr != nil {
		return nil, lockErr
	}
	defer lease.Release()

	removeErr := removeRegularFileNoSymlink(tokenPath, "Costco token", nil)
	if removeErr != nil {
		if !errors.Is(removeErr, appconnect.ErrNotConnected) {
			return nil, removeErr
		}
		// Allow retrying a partial prior disconnect if tokens.json is already gone
		// but config.json still requires cleanup or holds an unsafe state.
		savedCfg, checkErr := LoadCostcoConfig(configPath, acct)
		if checkErr != nil {
			return nil, fmt.Errorf("failed to inspect Costco config during disconnect: %w", checkErr)
		}
		if !needsCostcoConfigCleanup(savedCfg) {
			return nil, appconnect.ErrNotConnected
		}
		if err := cleanupCostcoConfigOnDisconnect(configPath, acct); err != nil {
			return nil, fmt.Errorf("failed to clean up Costco config (re-run '%s' to retry): %w", retryCmd, err)
		}
		return &appconnect.DisconnectSummary{
			Target:          TargetCostco,
			Account:         acct,
			StorageLocation: configPath,
		}, nil
	}

	// Clear saved email from config.json (or remove a default-only
	// config file) so HasCostcoCredentials cleanly reports Costco disconnected
	// while preserving any user-customized warehouse_number.
	if err := cleanupCostcoConfigOnDisconnect(configPath, acct); err != nil {
		return nil, fmt.Errorf("removed Costco tokens, but failed to clean up Costco config (re-run '%s' to retry): %w", retryCmd, err)
	}

	return &appconnect.DisconnectSummary{
		Target:          TargetCostco,
		Account:         acct,
		StorageLocation: tokenPath,
	}, nil
}

func needsCostcoConfigCleanup(saved *CostcoStoredConfig) bool {
	if saved == nil {
		return false
	}
	warehouse := strings.TrimSpace(saved.WarehouseNumber)
	return warehouse == "" || warehouse == costcogo.DefaultWarehouse || strings.TrimSpace(saved.Email) != ""
}

func cleanupCostcoConfigOnDisconnect(configPath, account string) error {
	saved, err := LoadCostcoConfig(configPath, account)
	if err != nil {
		// Leave symlinks, non-regular entries, oversized files, malformed JSON,
		// and unreadable files untouched on disk, and surface the actionable
		// error so disconnect and discovery stay consistent.
		return err
	}
	if !needsCostcoConfigCleanup(saved) {
		return nil
	}
	warehouse := strings.TrimSpace(saved.WarehouseNumber)
	if warehouse == "" || warehouse == costcogo.DefaultWarehouse {
		if err := os.Remove(configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	saved.Email = ""
	updated, err := encodeIndentedJSON(saved)
	if err != nil {
		return err
	}
	return writeAtomicNoSymlink(configPath, updated, "Costco config")
}

func (c *CostcoConnector) defaultValidateTokens(ctx context.Context, tokens *costcogo.StoredTokens, warehouse string) error {
	if tokens == nil || strings.TrimSpace(tokens.IDToken) == "" {
		return errors.New("costco id_token is empty")
	}
	if strings.TrimSpace(warehouse) == "" {
		warehouse = costcogo.DefaultWarehouse
	}

	timeout := c.valTimeout
	if timeout <= 0 {
		timeout = costcoValTimeout
	}
	valCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	now := c.currentTime()
	reqPayload := costcogo.GraphQLRequest{
		Query: costcogo.OnlineOrdersQuery,
		Variables: map[string]any{
			"startDate":       now.AddDate(0, 0, -1).Format("2006-01-02"),
			"endDate":         now.Format("2006-01-02"),
			"pageNumber":      1,
			"pageSize":        1,
			"warehouseNumber": warehouse,
		},
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return fmt.Errorf("encode Costco validation request: %w", err)
	}

	endpoint := strings.TrimSpace(c.graphQLEndpoint)
	if endpoint == "" {
		endpoint = costcogo.GraphQLEndpoint
	}
	req, err := http.NewRequestWithContext(valCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build Costco validation request: %w", err)
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set(costcogo.HeaderContentType, costcogo.HeaderContentTypeJSON)
	req.Header.Set("Origin", costcoOrigin)
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Referer", costcoOrigin+"/")
	req.Header.Set("User-Agent", costcogo.HeaderUserAgent)
	req.Header.Set(costcogo.HeaderClientIdentifier, costcogo.ClientIdentifier)
	req.Header.Set(costcogo.HeaderAuthorization, "Bearer "+tokens.IDToken)
	req.Header.Set(costcogo.HeaderWCSClientID, costcogo.WCSClientID)
	req.Header.Set(costcogo.HeaderCostcoEnv, costcogo.CostcoEnvironment)
	req.Header.Set(costcogo.HeaderCostcoService, costcogo.CostcoService)

	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = httpsec.NewSafeClient(timeout, "Costco", true)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && errors.Is(valCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("costco validation request timed out after %s", timeout)
		}
		return fmt.Errorf("costco validation request failed: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCostcoValidationBytes))
	if readErr != nil {
		return fmt.Errorf("read Costco validation response: %w", readErr)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("costco authentication rejected (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("costco API returned HTTP %d", resp.StatusCode)
	}

	var ordersData struct {
		GetOnlineOrders []costcogo.OnlineOrdersResponse `json:"getOnlineOrders"`
	}
	gqlResp := costcogo.GraphQLResponse{Data: &ordersData}
	if err := json.Unmarshal(respBody, &gqlResp); err != nil {
		return fmt.Errorf("decode Costco validation response: %w", err)
	}
	if len(gqlResp.Errors) > 0 {
		msg := sanitizeCostcoGraphQLError(gqlResp.Errors[0].Message)
		if msg == "" {
			return errors.New("costco GraphQL returned an error")
		}
		return fmt.Errorf("costco GraphQL returned error: %s", msg)
	}
	if len(ordersData.GetOnlineOrders) == 0 {
		return errors.New("costco GraphQL returned no order data")
	}
	return nil
}

func sanitizeCostcoGraphQLError(raw string) string {
	cleaned := strings.Join(strings.Fields(httpsec.SanitizeDiagnosticText(raw)), " ")
	runes := []rune(cleaned)
	const maxGraphQLErrorRunes = 200
	if len(runes) > maxGraphQLErrorRunes {
		return string(runes[:maxGraphQLErrorRunes]) + "..."
	}
	return cleaned
}

func replaceCostcoCredentials(
	account, tokenPath, configPath string,
	tokens *costcogo.StoredTokens,
	email, warehouse string,
	cfg *config.Config,
	renameFn func(oldpath, newpath string) error,
) error {
	if renameFn == nil {
		renameFn = os.Rename
	}
	if err := ensureWritableNoSymlink(tokenPath, "Costco token"); err != nil {
		return err
	}
	if err := ensureWritableNoSymlink(configPath, "Costco config"); err != nil {
		return err
	}

	existing, err := loadExistingCostcoConfig(configPath, account)
	if err != nil {
		return err
	}
	resolvedEmail := strings.TrimSpace(email)
	if resolvedEmail == "" {
		if existing != nil {
			resolvedEmail = strings.TrimSpace(existing.Email)
		}
		if resolvedEmail == "" && cfg != nil {
			resolvedEmail = strings.TrimSpace(cfg.GetAPIKey(cfg.Providers.Costco.Email, "COSTCO_EMAIL"))
		}
	}
	resolvedWarehouse := strings.TrimSpace(warehouse)
	if resolvedWarehouse == "" && existing != nil {
		if w := strings.TrimSpace(existing.WarehouseNumber); w != "" && w != costcogo.DefaultWarehouse {
			resolvedWarehouse = w
		}
	}

	tokenData, err := encodeIndentedJSON(tokens)
	if err != nil {
		return fmt.Errorf("encode Costco tokens: %w", err)
	}
	cfgData, err := encodeIndentedJSON(&CostcoStoredConfig{
		Email:           resolvedEmail,
		WarehouseNumber: resolvedWarehouse,
	})
	if err != nil {
		return fmt.Errorf("encode Costco config: %w", err)
	}

	// Snapshot any prior tokens.json bytes before staging/publishing so a
	// failed config publish can restore the previous session cleanly.
	var (
		prevTokenBytes []byte
		prevHadTokens  bool
	)
	prevBytes, prevErr := readSnapshotFile(tokenPath, costcoTokenInspectSpec(account))
	switch {
	case prevErr == nil:
		prevTokenBytes = prevBytes
		prevHadTokens = true
	case errors.Is(prevErr, ErrCostcoTokenEmpty):
		prevHadTokens = true
	case errors.Is(prevErr, ErrCostcoTokenNotFound):
		prevHadTokens = false
	default:
		return prevErr
	}

	// Stage and fsync BOTH temp files before renaming either live destination.
	tokTmp, err := credentials.StageFileAtomic(filepath.Dir(tokenPath), tokenData)
	if err != nil {
		return fmt.Errorf("stage Costco token file: %w", err)
	}
	tokCleanup := true
	defer func() {
		if tokCleanup {
			_ = os.Remove(tokTmp)
		}
	}()

	cfgTmp, err := credentials.StageFileAtomic(filepath.Dir(configPath), cfgData)
	if err != nil {
		return fmt.Errorf("stage Costco config file: %w", err)
	}
	cfgCleanup := true
	defer func() {
		if cfgCleanup {
			_ = os.Remove(cfgTmp)
		}
	}()

	if err := ensureWritableNoSymlink(tokenPath, "Costco token"); err != nil {
		return err
	}
	if err := ensureWritableNoSymlink(configPath, "Costco config"); err != nil {
		return err
	}

	if err := renameFn(tokTmp, tokenPath); err != nil {
		return fmt.Errorf("failed to replace Costco token file: %w", err)
	}
	tokCleanup = false

	if err := renameFn(cfgTmp, configPath); err != nil {
		var rollbackErr error
		if prevHadTokens {
			rollbackErr = credentials.WriteFileAtomic(tokenPath, prevTokenBytes)
		} else {
			if rmErr := os.Remove(tokenPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				rollbackErr = rmErr
			}
		}
		if rollbackErr != nil {
			return fmt.Errorf("failed to replace Costco config file (%w); rollback of Costco tokens also failed (%w) — saved Costco session may have partially changed", err, rollbackErr)
		}
		return fmt.Errorf("failed to replace Costco config file (previous Costco tokens preserved): %w", err)
	}
	cfgCleanup = false

	tokDir := filepath.Dir(tokenPath)
	if err := credentials.SyncDir(tokDir); err != nil {
		return fmt.Errorf("saved Costco session files, but syncing directory %s failed: %w", tokDir, err)
	}
	cfgDir := filepath.Dir(configPath)
	if cfgDir != tokDir {
		if err := credentials.SyncDir(cfgDir); err != nil {
			return fmt.Errorf("saved Costco session files, but syncing directory %s failed: %w", cfgDir, err)
		}
	}
	return nil
}

func loadExistingCostcoConfig(configPath, account string) (*CostcoStoredConfig, error) {
	saved, err := LoadCostcoConfig(configPath, account)
	if err != nil {
		// Allow connect to repair a malformed regular config.json while
		// propagating unsafe paths and I/O errors so existing config is never
		// overwritten blindly after a read failure.
		if errors.Is(err, errCostcoConfigMalformed) {
			return nil, nil
		}
		return nil, err
	}
	return saved, nil
}

func explicitCostcoWarehouse(cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	return strings.TrimSpace(cfg.GetAPIKey(cfg.Providers.Costco.WarehouseNumber, "COSTCO_WAREHOUSE"))
}

// ResolveCostcoClientConfig is the single source of truth for resolving Costco
// SDK settings for account and configDir. Global providers.costco.warehouse_number
// and COSTCO_WAREHOUSE apply only to the unnamed default account (account == "");
// named accounts use strictly their own saved config.json and fall back to
// costco-go's DefaultWarehouse.
func ResolveCostcoClientConfig(cfg *config.Config, account, configDir string, saved *CostcoStoredConfig, logger *slog.Logger) costcogo.Config {
	warehouse := ""
	if strings.TrimSpace(account) == "" {
		warehouse = explicitCostcoWarehouse(cfg)
	}
	if saved != nil {
		if warehouse == "" {
			warehouse = strings.TrimSpace(saved.WarehouseNumber)
		}
	}
	if warehouse == "" {
		warehouse = costcogo.DefaultWarehouse
	}
	return costcogo.Config{
		WarehouseNumber: warehouse,
		ConfigDir:       configDir,
		Logger:          logger,
	}
}

// resolveCostcoWarehouseForAccount returns the warehouse number to use for live
// API validation (requestWarehouse, always non-empty) and the warehouse number
// to persist into config.json (persistWarehouse, empty when falling back to
// costco-go's built-in default so later overrides are not shadowed). Global
// COSTCO_WAREHOUSE / providers.costco.warehouse_number apply only when account
// is empty.
func resolveCostcoWarehouseForAccount(configPath string, cfg *config.Config, account, discovered string) (requestWarehouse, persistWarehouse string, err error) {
	existing, err := loadExistingCostcoConfig(configPath, account)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(account) == "" {
		if w := explicitCostcoWarehouse(cfg); w != "" {
			return w, w, nil
		}
	}
	if existing != nil {
		if w := strings.TrimSpace(existing.WarehouseNumber); w != "" && w != costcogo.DefaultWarehouse {
			return w, w, nil
		}
	}
	if w := strings.TrimSpace(discovered); w != "" {
		if w == costcogo.DefaultWarehouse {
			return costcogo.DefaultWarehouse, "", nil
		}
		return w, w, nil
	}
	return costcogo.DefaultWarehouse, "", nil
}

// ParseCostcoPasteInput parses a pasted POST signin.costco.com/.../oauth2/v2.0/token
// JSON response body into a costco-go StoredTokens payload, validating required
// id_token and refresh_token fields and rejecting CR/LF control characters.
func ParseCostcoPasteInput(raw string, now time.Time) (*costcoCapturedSession, error) {
	if len(raw) > MaxPasteBytes {
		return nil, fmt.Errorf("pasted input exceeds %d bytes", MaxPasteBytes)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("pasted Costco token JSON is empty")
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, errors.New("invalid Costco paste input: expected the JSON response body from POST signin.costco.com/.../oauth2/v2.0/token")
	}

	var tokResp costcogo.TokenResponse
	if err := json.Unmarshal([]byte(trimmed), &tokResp); err != nil {
		return nil, fmt.Errorf("invalid Costco token JSON: %w", err)
	}
	tokResp.IDToken = strings.TrimSpace(tokResp.IDToken)
	tokResp.RefreshToken = strings.TrimSpace(tokResp.RefreshToken)
	if strings.ContainsAny(tokResp.IDToken, "\r\n") || strings.ContainsAny(tokResp.RefreshToken, "\r\n") {
		return nil, errors.New("invalid Costco token: contains CR/LF control characters")
	}

	stored, err := buildCostcoStoredTokens(&tokResp, now)
	if err != nil {
		return nil, err
	}
	return &costcoCapturedSession{
		Tokens: stored,
		Email:  extractCostcoEmailFromJWT(stored.IDToken),
	}, nil
}

func buildCostcoStoredTokens(resp *costcogo.TokenResponse, now time.Time) (*costcogo.StoredTokens, error) {
	stored, err := costcogo.ImportTokenResponse(resp)
	if err != nil {
		return nil, err
	}
	ts := now.UTC()
	stored.UpdatedAt = ts
	if resp.RefreshTokenExpiresIn > 0 {
		stored.RefreshTokenExpiresAt = ts.Add(time.Duration(resp.RefreshTokenExpiresIn) * time.Second)
	} else {
		// MSAL localStorage RefreshToken entries omit expiresOn; keep zero so
		// tokens.json does not record an already-expired timestamp before
		// costco-go populates the exact refresh expiry on first renewal.
		stored.RefreshTokenExpiresAt = time.Time{}
	}
	return stored, nil
}

func hasCostcoSignInTarget(targets []browserauth.TargetInfo) bool {
	for _, t := range targets {
		if t.Type != "page" && t.Type != "iframe" {
			continue
		}
		if isCostcoSignInURL(t.URL) {
			return true
		}
	}
	return false
}

func findAuthenticatedCostcoPage(targets []browserauth.TargetInfo) (browserauth.TargetInfo, bool) {
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		if isCostcoSignInURL(t.URL) {
			return browserauth.TargetInfo{}, false
		}
	}
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(t.URL))
		if err != nil {
			continue
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host != "www.costco.com" && host != "costco.com" {
			continue
		}
		return t, true
	}
	return browserauth.TargetInfo{}, false
}

func isCostcoSignInURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if host == costcoSignInHost || strings.Contains(host, "b2clogin") || host == "login.costco.com" {
		return true
	}
	if host != "www.costco.com" && host != "costco.com" {
		return false
	}
	path := strings.ToLower(strings.TrimSpace(u.Path))
	for _, marker := range []string{"/logon", "/signin", "/login", "/oauth"} {
		if strings.Contains(path, marker) {
			return true
		}
	}
	return false
}

type msalCredentialEntry struct {
	HomeAccountID  string `json:"homeAccountId"`
	Environment    string `json:"environment"`
	CredentialType string `json:"credentialType"`
	Secret         string `json:"secret"`
	ClientID       string `json:"clientId"`
	ExpiresOn      string `json:"expiresOn"`
}

func extractCostcoMSALSession(
	localEntries, sessionEntries []browserauth.DOMStorageEntry,
	now time.Time,
) (*costcoCapturedSession, bool) {
	all := make([]browserauth.DOMStorageEntry, 0, len(localEntries)+len(sessionEntries))
	all = append(all, localEntries...)
	all = append(all, sessionEntries...)

	activeHomeID, activeLocalID := extractMSALActiveAccount(all)
	hasActiveMetadata := activeHomeID != "" || activeLocalID != ""
	warehouse := extractPreferredWarehouse(localEntries)

	type accountPairKey struct {
		homeAccountID string
		environment   string
	}
	type tokenCandidate struct {
		key      string
		secret   string
		expInSec int
		hasExp   bool
	}
	type accountGroup struct {
		idTok         tokenCandidate
		refreshTok    tokenCandidate
		score         int
		matchesActive bool
	}

	groups := make(map[accountPairKey]*accountGroup)
	nowUnix := now.UTC().Unix()

	for _, item := range all {
		var entry msalCredentialEntry
		if err := json.Unmarshal([]byte(item.Value), &entry); err != nil {
			continue
		}
		if entry.CredentialType != "IdToken" && entry.CredentialType != "RefreshToken" {
			continue
		}
		secret := strings.TrimSpace(entry.Secret)
		if secret == "" || strings.ContainsAny(secret, "\r\n") {
			continue
		}
		// costco-go hardcodes ClientID on token refresh; only accept MSAL
		// credentials issued for Costco's OAuth client.
		if !strings.EqualFold(strings.TrimSpace(entry.ClientID), costcogo.ClientID) {
			continue
		}

		homeID := strings.TrimSpace(entry.HomeAccountID)
		env := strings.TrimSpace(entry.Environment)
		if homeID == "" {
			continue
		}

		groupKey := accountPairKey{
			homeAccountID: strings.ToLower(homeID),
			environment:   strings.ToLower(env),
		}
		grp := groups[groupKey]
		if grp == nil {
			score := 0
			if strings.EqualFold(env, costcoSignInHost) {
				score += 2
			}
			isActive := matchesActiveMSALAccount(homeID, activeHomeID, activeLocalID)
			if isActive {
				score += 4
			}
			grp = &accountGroup{score: score, matchesActive: isActive}
			groups[groupKey] = grp
		}

		if entry.CredentialType == "IdToken" {
			if exp := extractCostcoJWTExpiry(secret); exp > 0 && exp <= nowUnix {
				continue
			}
			if grp.idTok.secret == "" || item.Key < grp.idTok.key {
				grp.idTok = tokenCandidate{key: item.Key, secret: secret}
			}
			continue
		}

		cand := tokenCandidate{key: item.Key, secret: secret}
		if rawExp := strings.TrimSpace(entry.ExpiresOn); rawExp != "" {
			if expSec, err := strconv.ParseInt(rawExp, 10, 64); err == nil {
				if expSec <= nowUnix {
					continue
				}
				cand.expInSec = int(expSec - nowUnix)
				cand.hasExp = true
			}
		}
		if grp.refreshTok.secret == "" ||
			(cand.hasExp && !grp.refreshTok.hasExp) ||
			(cand.hasExp && grp.refreshTok.hasExp && cand.expInSec > grp.refreshTok.expInSec) ||
			(cand.hasExp == grp.refreshTok.hasExp && cand.expInSec == grp.refreshTok.expInSec && cand.key < grp.refreshTok.key) {
			grp.refreshTok = cand
		}
	}

	var (
		bestKey   accountPairKey
		bestGroup *accountGroup
	)
	for k, grp := range groups {
		if grp.idTok.secret == "" || grp.refreshTok.secret == "" {
			continue
		}
		if hasActiveMetadata && !grp.matchesActive {
			continue
		}
		if bestGroup == nil ||
			grp.score > bestGroup.score ||
			(grp.score == bestGroup.score && (k.homeAccountID < bestKey.homeAccountID ||
				(k.homeAccountID == bestKey.homeAccountID && k.environment < bestKey.environment))) {
			bestKey = k
			bestGroup = grp
		}
	}
	if bestGroup == nil {
		return nil, false
	}

	stored, err := buildCostcoStoredTokens(&costcogo.TokenResponse{
		IDToken:               bestGroup.idTok.secret,
		RefreshToken:          bestGroup.refreshTok.secret,
		RefreshTokenExpiresIn: bestGroup.refreshTok.expInSec,
	}, now)
	if err != nil {
		return nil, false
	}
	return &costcoCapturedSession{
		Tokens:    stored,
		Email:     extractCostcoEmailFromJWT(stored.IDToken),
		Warehouse: warehouse,
	}, true
}

func decodeCostcoJWTClaims(rawJWT string, dst any) error {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		return errors.New("invalid JWT segment count")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, dst)
}

func extractCostcoJWTExpiry(rawJWT string) int64 {
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := decodeCostcoJWTClaims(rawJWT, &claims); err != nil {
		return 0
	}
	return claims.Exp
}

func extractMSALActiveAccount(entries []browserauth.DOMStorageEntry) (homeAccountID, localAccountID string) {
	filtersKey := "msal." + costcogo.ClientID + ".active-account-filters"
	accountKey := "msal." + costcogo.ClientID + ".active-account"
	for _, e := range entries {
		switch {
		case strings.EqualFold(e.Key, filtersKey):
			var filters struct {
				HomeAccountID  string `json:"homeAccountId"`
				LocalAccountID string `json:"localAccountId"`
			}
			if json.Unmarshal([]byte(e.Value), &filters) == nil {
				if v := strings.TrimSpace(filters.HomeAccountID); v != "" {
					homeAccountID = v
				}
				if v := strings.TrimSpace(filters.LocalAccountID); v != "" {
					localAccountID = v
				}
			}
		case strings.EqualFold(e.Key, accountKey):
			if v := strings.TrimSpace(e.Value); v != "" && localAccountID == "" {
				localAccountID = strings.Trim(v, `"`)
			}
		}
	}
	return homeAccountID, localAccountID
}

func matchesActiveMSALAccount(entryHomeID, activeHomeID, activeLocalID string) bool {
	entryHomeID = strings.TrimSpace(entryHomeID)
	if entryHomeID == "" {
		return false
	}
	if activeHomeID != "" {
		return strings.EqualFold(entryHomeID, activeHomeID)
	}
	if activeLocalID == "" {
		return false
	}
	lowerHome := strings.ToLower(entryHomeID)
	lowerLocal := strings.ToLower(activeLocalID)
	if lowerHome == lowerLocal {
		return true
	}
	if strings.HasPrefix(lowerHome, lowerLocal) {
		next := lowerHome[len(lowerLocal)]
		return next == '.' || next == '-'
	}
	return false
}

func extractPreferredWarehouse(entries []browserauth.DOMStorageEntry) string {
	for _, e := range entries {
		if !strings.EqualFold(e.Key, "preferredWarehouse") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(e.Value), &obj); err != nil {
			continue
		}
		for _, field := range []string{"warehouseNumber", "stlocID", "identifier", "id"} {
			raw, ok := obj[field]
			if !ok {
				continue
			}
			var s string
			switch v := raw.(type) {
			case string:
				s = strings.TrimSpace(v)
			case float64:
				if v > 0 && v == float64(int64(v)) {
					s = strconv.FormatInt(int64(v), 10)
				}
			}
			if isValidCostcoWarehouseID(s) {
				return s
			}
		}
	}
	return ""
}

func isValidCostcoWarehouseID(s string) bool {
	if len(s) == 0 || len(s) > 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractCostcoEmailFromJWT(rawJWT string) string {
	var claims struct {
		Email  string   `json:"email"`
		Emails []string `json:"emails"`
	}
	if err := decodeCostcoJWTClaims(rawJWT, &claims); err != nil {
		return ""
	}
	if email := strings.TrimSpace(claims.Email); email != "" && !strings.ContainsAny(email, "\r\n") {
		return email
	}
	for _, item := range claims.Emails {
		if email := strings.TrimSpace(item); email != "" && !strings.ContainsAny(email, "\r\n") {
			return email
		}
	}
	return ""
}

func hashCostcoTokens(tokens *costcogo.StoredTokens) string {
	if tokens == nil {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(tokens.IDToken))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(tokens.RefreshToken))
	return hex.EncodeToString(h.Sum(nil))
}
