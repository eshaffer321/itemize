package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
)

const (
	TargetWalmart             = "walmart"
	walmartOrdersURL          = "https://www.walmart.com/orders"
	walmartHistoryPath        = "/orchestra/cph/graphql/PurchaseHistoryV2"
	walmartOrderPath          = "/orchestra/orders/graphql/getOrder"
	maxWalmartValRetries      = 3
	walmartValTimeout         = 30 * time.Second
	MaxWalmartCookieFileBytes = 4 << 20 // 4 MiB
)

var (
	ErrWalmartCookieNotFound   = errors.New("walmart cookies not found")
	ErrWalmartCookieSymlink    = errors.New("walmart cookie path is a symlink")
	ErrWalmartCookieNonRegular = errors.New("walmart cookie path is not a regular file")
	ErrWalmartCookieEmpty      = errors.New("walmart cookie file is empty")
	ErrWalmartCookieTooLarge   = errors.New("walmart cookie file exceeds maximum size")
)

var (
	walmartRequiredCookies  = []string{"CID", "SPID", "auth"}
	walmartEssentialCookies = map[string]bool{
		"CID":      true,
		"SPID":     true,
		"auth":     true,
		"customer": true,
		"hasCID":   true,
		"type":     true,
	}
	walmartGetOrderHashPattern = regexp.MustCompile(`/orchestra/orders/graphql/getOrder/([a-f0-9]{64})([/?]|$)`)

	// walmartRequestProfileHeaderAllowlist mirrors walmart-client-go/v2's header
	// allowlist (excluding "cookie" so credentials are never duplicated into
	// request_profile.headers).
	walmartRequestProfileHeaderAllowlist = map[string]struct{}{
		"cache-control":         {},
		"device-memory":         {},
		"device_profile_ref_id": {},
		"downlink":              {},
		"dpr":                   {},
		"pragma":                {},
		"priority":              {},
		"sec-ch-device-memory":  {},
		"sec-ch-dpr":            {},
		"sec-ch-ua":             {},
		"sec-ch-ua-mobile":      {},
		"sec-ch-ua-platform":    {},
		"tenant-id":             {},
		"user-agent":            {},
		"x-o-ccm":               {},
		"x-o-platform-version":  {},
	}
)

// walmartCookieEntry matches walmart-client-go/v2's on-disk cookie entry schema.
type walmartCookieEntry struct {
	Value      string    `json:"value"`
	LastUpdate time.Time `json:"last_update"`
	Source     string    `json:"source"`
	Essential  bool      `json:"essential"`
}

// walmartRequestProfile matches walmart-client-go/v2's on-disk request profile schema.
type walmartRequestProfile struct {
	GetOrderHash string            `json:"get_order_hash,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
}

// walmartCookieSnapshot matches walmart-client-go/v2's ~/.walmart-api/cookies.json schema.
type walmartCookieSnapshot struct {
	Cookies        map[string]*walmartCookieEntry `json:"cookies"`
	LastUpdate     time.Time                      `json:"last_update"`
	RequestProfile *walmartRequestProfile         `json:"request_profile,omitempty"`
}

// WalmartConnector guides Walmart sign-in in an ephemeral isolated Chromium
// window (or validates a pasted DevTools cURL / Cookie header), verifies the
// session live via walmart-client-go GetPurchaseHistory, and atomically writes
// ~/.walmart-api/cookies.json with 0600 permissions.
type WalmartConnector struct {
	logger           *slog.Logger
	launchBrowser    func(ctx context.Context, opts browserauth.LaunchOptions) (browserSession, error)
	validateSnapshot func(ctx context.Context, snap *walmartCookieSnapshot) (int, error)
	pollInterval     time.Duration
	valTimeout       time.Duration
	goos             string
	now              func() time.Time
}

// NewWalmartConnector constructs a WalmartConnector.
func NewWalmartConnector(logger *slog.Logger) *WalmartConnector {
	c := &WalmartConnector{
		logger:        logger,
		launchBrowser: defaultLaunchBrowser,
		pollInterval:  defaultPollInterval,
		valTimeout:    walmartValTimeout,
		goos:          runtime.GOOS,
		now:           time.Now,
	}
	c.validateSnapshot = c.defaultValidateSnapshot
	return c
}

// AcquireWalmartCookieLease acquires the shared cross-process advisory lease
// for cookiePath so sync/doctor snapshot reads and connect/disconnect never race.
func AcquireWalmartCookieLease(cookiePath, operation string) (*procguard.Guard, error) {
	return acquireResourceLease(TargetWalmart, cookiePath, operation)
}

// DefaultWalmartCookiePath returns the canonical Walmart cookie snapshot path
// (~/.walmart-api/cookies.json) shared across connect, disconnect, doctor, and sync.
func DefaultWalmartCookiePath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".walmart-api", "cookies.json"), nil
}

func (c *WalmartConnector) currentTime() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *WalmartConnector) Descriptor() appconnect.TargetDescriptor {
	return appconnect.TargetDescriptor{
		Name:             TargetWalmart,
		DisplayName:      "Walmart",
		SupportsAccounts: false,
		SupportsPaste:    true,
	}
}

func (c *WalmartConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if strings.TrimSpace(req.Account) != "" {
		return "", appconnect.ErrAccountUnsupported
	}
	return "", nil
}

// InspectWalmartCookieFile validates metadata for a Walmart cookie snapshot
// without following a leaf symlink (Lstat), enforcing identical regular,
// non-empty, <= 4 MiB invariants across Status, discovery, doctor, and sync.
func InspectWalmartCookieFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w (%s); run 'itemize connect walmart'", ErrWalmartCookieNotFound, path)
		}
		return nil, fmt.Errorf("inspect Walmart cookie file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w (%q): remove or move the symlink aside before running 'itemize connect walmart'", ErrWalmartCookieSymlink, path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w (%q)", ErrWalmartCookieNonRegular, path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%w (%q); run 'itemize connect walmart'", ErrWalmartCookieEmpty, path)
	}
	if info.Size() > MaxWalmartCookieFileBytes {
		return nil, fmt.Errorf("%w (%q exceeds %d bytes)", ErrWalmartCookieTooLarge, path, MaxWalmartCookieFileBytes)
	}
	return info, nil
}

// ReadWalmartCookieSnapshot validates path via InspectWalmartCookieFile and
// reads the bounded snapshot bytes (up to MaxWalmartCookieFileBytes).
func ReadWalmartCookieSnapshot(path string) ([]byte, error) {
	if _, err := InspectWalmartCookieFile(path); err != nil {
		return nil, err
	}
	// #nosec G304 -- path is the Lstat-verified regular Walmart cookie snapshot.
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Walmart cookie file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, MaxWalmartCookieFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Walmart cookie file: %w", err)
	}
	if len(data) > MaxWalmartCookieFileBytes {
		return nil, fmt.Errorf("%w (%q exceeds %d bytes)", ErrWalmartCookieTooLarge, path, MaxWalmartCookieFileBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w (%q); run 'itemize connect walmart'", ErrWalmartCookieEmpty, path)
	}
	return data, nil
}

// NewWalmartTempClient materializes rawSnapshot inside a private 0700 temp
// directory and returns an isolated walmart-client-go client plus a cleanup
// callback that removes the temp directory. Because walmart-client-go v2.2.1
// unconditionally saves to CookieFile on purchase history and order detail
// fetches, isolating each validation/sync/doctor client prevents mutating
// ~/.walmart-api/cookies.json.
func NewWalmartTempClient(rawSnapshot []byte, logger *slog.Logger, maxRetries int) (*walmartclient.WalmartClient, func(), error) {
	tmpDir, err := os.MkdirTemp("", "itemize-walmart-session-*")
	if err != nil {
		return nil, func() {}, fmt.Errorf("create temporary Walmart session directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	if runtime.GOOS != "windows" {
		// #nosec G302 -- temp dir holds transient Walmart cookies during validation/sync; 0700 is intentional.
		if err := os.Chmod(tmpDir, 0o700); err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("secure temporary Walmart session directory: %w", err)
		}
	}

	tempPath := filepath.Join(tmpDir, "cookies.json")
	if err := os.WriteFile(tempPath, rawSnapshot, 0o600); err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("write temporary Walmart session snapshot: %w", err)
	}

	client, err := walmartclient.NewWalmartClient(walmartclient.ClientConfig{
		RateLimit:       2 * time.Second,
		LedgerRateLimit: 30 * time.Second,
		MaxRetries:      maxRetries,
		AutoSave:        false,
		CookieDir:       tmpDir,
		CookieFile:      tempPath,
		Logger:          logger,
	})
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("failed to create Walmart client: %w", err)
	}
	return client, cleanup, nil
}

func (c *WalmartConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	path, err := DefaultWalmartCookiePath()
	if err != nil {
		return appconnect.TargetStatus{}, err
	}
	if _, err := InspectWalmartCookieFile(path); err != nil {
		if errors.Is(err, ErrWalmartCookieNotFound) || errors.Is(err, ErrWalmartCookieEmpty) {
			return appconnect.TargetStatus{Connected: false, Source: "file"}, nil
		}
		return appconnect.TargetStatus{}, err
	}
	return appconnect.TargetStatus{
		Connected: true,
		Source:    "file",
	}, nil
}

func (c *WalmartConnector) Connect(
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

func (c *WalmartConnector) connectPaste(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if strings.TrimSpace(req.BrowserPath) != "" {
		return nil, errors.New("cannot combine -paste with -browser")
	}

	snap, err := ParseWalmartPasteInput(req.PasteInput, c.currentTime())
	if err != nil {
		return nil, err
	}

	destination, err := DefaultWalmartCookiePath()
	if err != nil {
		return nil, err
	}

	lease, err := acquireResourceLease(TargetWalmart, destination, "connect walmart")
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	emit(appconnect.StateValidating, "Validating pasted Walmart session...")
	orderCount, err := c.validateSnapshot(ctx, snap)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("walmart rejected the pasted session: %w", err)
	}

	return c.persistWalmartSnapshot(destination, snap, orderCount, commit)
}

func (c *WalmartConnector) connectBrowser(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	destination, err := DefaultWalmartCookiePath()
	if err != nil {
		return nil, err
	}

	lease, err := acquireResourceLease(TargetWalmart, destination, "connect walmart")
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	emit(appconnect.StateStarting, "Launching browser for Walmart sign-in...")
	sess, err := c.launchBrowser(ctx, browserauth.LaunchOptions{
		BinaryPath: req.BrowserPath,
		StartURL:   walmartOrdersURL,
		Ephemeral:  true,
		Logger:     c.logger,
	})
	if err != nil {
		if errors.Is(err, browserauth.ErrBrowserUnsupported) {
			return nil, fmt.Errorf("%w; use 'itemize connect walmart -paste' instead", err)
		}
		return nil, err
	}
	defer func() { _ = sess.Close() }()

	emit(appconnect.StateWaitingForLogin, "Sign in to Walmart in the browser window. Itemize will continue automatically once authenticated...")

	interval := c.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		lastFailedHash string
		failedAttempts int
		lastValErr     error
	)

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-sess.Done():
			return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
		case <-ticker.C:
		}

		pageTargets, tErr := sess.GetTargets(ctx)
		if tErr != nil {
			if isSessionClosed(sess, tErr) {
				return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
			}
			if errors.Is(tErr, browserauth.ErrTransportClosed) {
				return nil, tErr
			}
			continue
		}
		if !hasAuthenticatedWalmartPage(pageTargets) {
			continue
		}

		rawCookies, cErr := sess.GetCookies(ctx)
		if cErr != nil {
			if isSessionClosed(sess, cErr) {
				return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
			}
			if errors.Is(cErr, browserauth.ErrTransportClosed) {
				return nil, cErr
			}
			continue
		}

		now := c.currentTime()
		selected := selectWalmartCookies(rawCookies, now)
		if !hasRequiredWalmartCookies(selected) {
			continue
		}

		profile := deriveWalmartRequestProfile(sess.Version(), c.goos)
		snap := buildWalmartCookieSnapshot(selected, "browser", profile, now)

		emit(appconnect.StateValidating, "Validating Walmart session...")
		orderCount, valErr := c.validateSnapshot(ctx, snap)
		if valErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			cookieHash := hashWalmartCookies(selected)
			if cookieHash == lastFailedHash {
				failedAttempts++
			} else {
				lastFailedHash = cookieHash
				failedAttempts = 1
			}
			lastValErr = valErr
			if failedAttempts >= maxWalmartValRetries {
				return nil, fmt.Errorf("walmart session validation failed: %w", lastValErr)
			}
			emit(appconnect.StateWaitingForLogin, "Waiting for Walmart session to settle...")
			continue
		}

		// Close the ephemeral browser before entering StateCommitting so Wait
		// reports the settled credential write without blocking on teardown.
		_ = sess.Close()
		return c.persistWalmartSnapshot(destination, snap, orderCount, commit)
	}
}

func (c *WalmartConnector) persistWalmartSnapshot(
	destination string,
	snap *walmartCookieSnapshot,
	orderCount int,
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if err := commit(func(_ context.Context) error {
		return replaceWalmartCookieSnapshot(destination, snap)
	}); err != nil {
		return nil, fmt.Errorf("failed to save Walmart cookies: %w", err)
	}

	details := map[string]any{
		"cookies": len(snap.Cookies),
	}
	if orderCount >= 0 {
		details["orders_checked"] = orderCount
	}
	return &appconnect.ConnectionSummary{
		Target:          TargetWalmart,
		StorageBackend:  "file",
		StorageLocation: destination,
		Details:         details,
	}, nil
}

func (c *WalmartConnector) Disconnect(_ context.Context, account string) (*appconnect.DisconnectSummary, error) {
	if strings.TrimSpace(account) != "" {
		return nil, appconnect.ErrAccountUnsupported
	}
	path, err := DefaultWalmartCookiePath()
	if err != nil {
		return nil, err
	}
	if err := removeCookieFileUnderLease(TargetWalmart, path, "Walmart", "disconnect walmart", nil); err != nil {
		return nil, err
	}
	return &appconnect.DisconnectSummary{
		Target:          TargetWalmart,
		StorageLocation: path,
	}, nil
}

func (c *WalmartConnector) defaultValidateSnapshot(ctx context.Context, snap *walmartCookieSnapshot) (int, error) {
	if snap == nil || len(snap.Cookies) == 0 {
		return 0, errors.New("walmart cookie snapshot is empty")
	}

	raw, err := encodeWalmartCookieSnapshot(snap)
	if err != nil {
		return 0, err
	}

	client, cleanup, err := NewWalmartTempClient(raw, c.logger, -1)
	if err != nil {
		return 0, err
	}
	defer cleanup()

	timeout := c.valTimeout
	if timeout <= 0 {
		timeout = walmartValTimeout
	}
	valCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	now := c.currentTime()
	oneWeekAgo := now.AddDate(0, 0, -7).Unix()
	nowTS := now.Unix()
	resp, err := client.GetPurchaseHistory(valCtx, walmartclient.PurchaseHistoryRequest{
		Limit:        1,
		MinTimestamp: &oneWeekAgo,
		MaxTimestamp: &nowTS,
	})
	if err != nil {
		if ctx.Err() == nil && errors.Is(valCtx.Err(), context.DeadlineExceeded) {
			return 0, fmt.Errorf("walmart validation request timed out after %s", timeout)
		}
		return 0, err
	}
	if resp == nil || resp.Data.OrderHistoryV2.OrderGroups == nil {
		return 0, errors.New("walmart purchase history returned no orderHistoryV2 data (session rejected or GraphQL error)")
	}
	return len(resp.Data.OrderHistoryV2.OrderGroups), nil
}

func encodeWalmartCookieSnapshot(snap *walmartCookieSnapshot) ([]byte, error) {
	if snap == nil {
		return nil, errors.New("walmart cookie snapshot is nil")
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode Walmart cookie snapshot: %w", err)
	}
	return append(data, '\n'), nil
}

func replaceWalmartCookieSnapshot(destination string, snap *walmartCookieSnapshot) error {
	data, err := encodeWalmartCookieSnapshot(snap)
	if err != nil {
		return err
	}
	return writeAtomicNoSymlink(destination, data, "Walmart")
}

func hasAuthenticatedWalmartPage(pageTargets []browserauth.TargetInfo) bool {
	for _, t := range pageTargets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(t.URL))
		if err != nil {
			continue
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host != "www.walmart.com" && host != "walmart.com" {
			continue
		}
		path := strings.ToLower(strings.TrimSpace(u.Path))
		if isWalmartAuthOrBlockedPath(path) {
			continue
		}
		return true
	}
	return false
}

func isWalmartAuthOrBlockedPath(path string) bool {
	for _, prefix := range []string{
		"/account/login",
		"/account/signin",
		"/account/signup",
		"/account/verify",
		"/account/verifyitsyou",
		"/login",
		"/signin",
		"/signup",
		"/blocked",
		"/verify",
	} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func walmartCookieDomainRank(domain string) int {
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case "www.walmart.com":
		return 3
	case ".www.walmart.com":
		return 2
	case ".walmart.com":
		return 1
	default:
		return 0
	}
}

// selectWalmartCookies filters browser cookies to www.walmart.com /
// .www.walmart.com / .walmart.com (excluding host-only apex walmart.com per
// RFC 6265 §5.1.3) matching RFC 6265 §5.1.4 path rules for BOTH PurchaseHistoryV2
// and getOrder endpoints (preventing history-only /orchestra/cph cookies from
// shadowing root cookies in walmart-client-go's flat cookie map), drops expired
// cookies, and deduplicates deterministically by domain rank then path length.
func selectWalmartCookies(raw []browserauth.Cookie, now time.Time) map[string]string {
	byName := selectCookiesByRank(raw, now, walmartCookieDomainRank, walmartHistoryPath, walmartOrderPath)
	out := make(map[string]string, len(byName))
	for name, ck := range byName {
		out[name] = ck.Value
	}
	return out
}

func hasRequiredWalmartCookies(cookies map[string]string) bool {
	for _, name := range walmartRequiredCookies {
		if strings.TrimSpace(cookies[name]) == "" {
			return false
		}
	}
	return true
}

func missingRequiredWalmartCookies(cookies map[string]string) []string {
	var missing []string
	for _, name := range walmartRequiredCookies {
		if strings.TrimSpace(cookies[name]) == "" {
			missing = append(missing, name)
		}
	}
	return missing
}

func hashWalmartCookies(cookies map[string]string) string {
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(cookies[name]))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func deriveWalmartRequestProfile(ver browserauth.BrowserVersion, goos string) *walmartRequestProfile {
	ua := strings.ReplaceAll(strings.TrimSpace(ver.UserAgent), "HeadlessChrome/", "Chrome/")
	major := extractChromiumMajorVersion(ver.Product)
	if major == "" {
		major = extractChromiumMajorVersion(ua)
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	platform := `"macOS"`
	switch goos {
	case "linux":
		platform = `"Linux"`
	case "windows":
		platform = `"Windows"`
	}
	headers := map[string]string{
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": platform,
	}
	if ua != "" {
		headers["user-agent"] = ua
	}
	if major != "" {
		headers["sec-ch-ua"] = fmt.Sprintf(`"Chromium";v="%s", "Not A(Brand";v="24"`, major)
	}
	return &walmartRequestProfile{Headers: headers}
}

func buildWalmartCookieSnapshot(
	cookies map[string]string,
	source string,
	profile *walmartRequestProfile,
	now time.Time,
) *walmartCookieSnapshot {
	ts := now.UTC()
	entries := make(map[string]*walmartCookieEntry, len(cookies))
	for name, val := range cookies {
		entries[name] = &walmartCookieEntry{
			Value:      val,
			LastUpdate: ts,
			Source:     source,
			Essential:  walmartEssentialCookies[name],
		}
	}
	snap := &walmartCookieSnapshot{
		Cookies:    entries,
		LastUpdate: ts,
	}
	if profile != nil && (profile.GetOrderHash != "" || len(profile.Headers) > 0) {
		snap.RequestProfile = profile
	}
	return snap
}

// ParseWalmartPasteInput parses either a DevTools "Copy as cURL" command or a
// raw Cookie header into a walmart-client-go compatible cookie snapshot,
// requiring CID, SPID, and auth cookies and rejecting CR/LF control characters.
func ParseWalmartPasteInput(raw string, now time.Time) (*walmartCookieSnapshot, error) {
	if len(raw) > MaxPasteBytes {
		return nil, fmt.Errorf("pasted input exceeds %d bytes", MaxPasteBytes)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("pasted Walmart input is empty")
	}

	var (
		cookies map[string]string
		profile *walmartRequestProfile
		source  string
	)
	if looksLikeCurlCommand(trimmed) {
		parsedCookies, parsedProfile, err := parseWalmartCurl(trimmed)
		if err != nil {
			return nil, err
		}
		cookies = parsedCookies
		profile = parsedProfile
		source = "curl"
	} else {
		header := trimmed
		if len(header) >= 7 && strings.EqualFold(header[:7], "cookie:") {
			header = strings.TrimSpace(header[7:])
		}
		if strings.ContainsAny(header, "\r\n") {
			return nil, errors.New("invalid Walmart cookie: contains CR/LF control characters")
		}
		cookies = make(map[string]string)
		parseWalmartCookiePairs(header, cookies)
		source = "paste"
	}

	if len(cookies) == 0 {
		return nil, errors.New("invalid Walmart paste input: expected a DevTools 'Copy as cURL (bash)' command or Cookie header containing CID, SPID, and auth")
	}
	if missing := missingRequiredWalmartCookies(cookies); len(missing) > 0 {
		return nil, fmt.Errorf("pasted Walmart session is missing required cookie(s): %s", strings.Join(missing, ", "))
	}

	return buildWalmartCookieSnapshot(cookies, source, profile, now), nil
}

func parseWalmartCurl(raw string) (map[string]string, *walmartRequestProfile, error) {
	if looksLikeWindowsCmdCurl(raw) {
		return nil, nil, errors.New(`detected Windows cmd cURL syntax (^" / ^); in DevTools choose 'Copy as cURL (bash)' or paste the raw Cookie header instead`)
	}
	tokens, err := tokenizeShellCommand(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("parse cURL command: %w", err)
	}

	cookies := make(map[string]string)
	headers := make(map[string]string)
	var requestURL string

	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-b" || tok == "--cookie":
			if i+1 < len(tokens) {
				i++
				if err := addWalmartCurlCookieArg(tokens[i], cookies); err != nil {
					return nil, nil, err
				}
			}
		case strings.HasPrefix(tok, "--cookie="):
			if err := addWalmartCurlCookieArg(strings.TrimPrefix(tok, "--cookie="), cookies); err != nil {
				return nil, nil, err
			}
		case tok == "-H" || tok == "--header":
			if i+1 < len(tokens) {
				i++
				if err := addWalmartCurlHeaderArg(tokens[i], cookies, headers); err != nil {
					return nil, nil, err
				}
			}
		case strings.HasPrefix(tok, "--header="):
			if err := addWalmartCurlHeaderArg(strings.TrimPrefix(tok, "--header="), cookies, headers); err != nil {
				return nil, nil, err
			}
		case tok == "-A" || tok == "--user-agent":
			if i+1 < len(tokens) {
				i++
				val := strings.TrimSpace(tokens[i])
				if strings.ContainsAny(val, "\r\n") {
					return nil, nil, errors.New("invalid Walmart header: contains CR/LF control characters")
				}
				if val != "" {
					headers["user-agent"] = val
				}
			}
		case strings.HasPrefix(tok, "--user-agent="):
			val := strings.TrimSpace(strings.TrimPrefix(tok, "--user-agent="))
			if strings.ContainsAny(val, "\r\n") {
				return nil, nil, errors.New("invalid Walmart header: contains CR/LF control characters")
			}
			if val != "" {
				headers["user-agent"] = val
			}
		case tok == "--url":
			if i+1 < len(tokens) {
				i++
				if requestURL == "" {
					requestURL = strings.TrimSpace(tokens[i])
				}
			}
		case strings.HasPrefix(tok, "--url="):
			if requestURL == "" {
				requestURL = strings.TrimSpace(strings.TrimPrefix(tok, "--url="))
			}
		case isCurlValueFlag(tok):
			// Skip the value of unrelated curl flags (e.g. -X POST, -e referer, --data-raw ...).
			if i+1 < len(tokens) {
				i++
			}
		case !strings.HasPrefix(tok, "-") && requestURL == "":
			lower := strings.ToLower(tok)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				requestURL = tok
			}
		}
	}

	if len(cookies) == 0 {
		return nil, nil, errors.New("no Cookie header (-H 'cookie: ...' or -b '...') found in pasted cURL command")
	}

	profile := &walmartRequestProfile{}
	if u, parseErr := url.Parse(requestURL); parseErr == nil {
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host == "www.walmart.com" || host == "walmart.com" {
			if match := walmartGetOrderHashPattern.FindStringSubmatch(u.Path); len(match) >= 2 {
				profile.GetOrderHash = match[1]
			}
		}
	}
	if len(headers) > 0 {
		profile.Headers = headers
	}
	if profile.GetOrderHash == "" && len(profile.Headers) == 0 {
		profile = nil
	}
	return cookies, profile, nil
}

func isCurlValueFlag(tok string) bool {
	switch tok {
	case "-X", "--request",
		"-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--data-ascii",
		"-e", "--referer",
		"-u", "--user",
		"-o", "--output",
		"-x", "--proxy",
		"-F", "--form",
		"-m", "--max-time",
		"--connect-timeout",
		"--resolve",
		"--cacert", "--cert", "--key":
		return true
	default:
		return false
	}
}

func addWalmartCurlCookieArg(arg string, target map[string]string) error {
	if strings.ContainsAny(arg, "\r\n") {
		return errors.New("invalid Walmart cookie: contains CR/LF control characters")
	}
	if !strings.Contains(arg, "=") {
		return nil
	}
	parseWalmartCookiePairs(arg, target)
	return nil
}

func addWalmartCurlHeaderArg(arg string, cookies, headers map[string]string) error {
	if strings.ContainsAny(arg, "\r\n") {
		return errors.New("invalid Walmart header: contains CR/LF control characters")
	}
	rawName, rawVal, ok := strings.Cut(arg, ":")
	if !ok {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(rawName))
	val := strings.TrimSpace(rawVal)
	if name == "cookie" {
		parseWalmartCookiePairs(val, cookies)
		return nil
	}
	if _, allowed := walmartRequestProfileHeaderAllowlist[name]; allowed && val != "" {
		headers[name] = val
	}
	return nil
}

func parseWalmartCookiePairs(cookieString string, target map[string]string) {
	for _, pair := range strings.Split(cookieString, ";") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || value == "" {
			continue
		}
		if strings.ContainsAny(name, "\r\n;=") || strings.ContainsAny(value, "\r\n") {
			continue
		}
		target[name] = value
	}
}
