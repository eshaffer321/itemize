package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	amazon "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

const (
	TargetAmazon         = "amazon"
	defaultAmazonAccount = "default"
	amazonOrdersURL      = "https://www.amazon.com/gp/css/order-history?disableCsd=no-js"
)

// AmazonAuthCheckError wraps a validation failure returned by Amazon's live
// HealthCheck after cookies were harvested from the browser.
type AmazonAuthCheckError struct {
	Err error
}

func (e *AmazonAuthCheckError) Error() string { return e.Err.Error() }
func (e *AmazonAuthCheckError) Unwrap() error { return e.Err }

// AmazonConnector guides Amazon sign-in in a persistent isolated Chromium
// profile (~/.itemize/amazon/<account>), derives BrowserFingerprint from CDP
// Browser.getVersion (no Runtime.enable), validates via amazon-go HealthCheck,
// and atomically saves cookies to ~/.amazon-go/cookies-<account>.json.
type AmazonConnector struct {
	cfg             *config.Config
	logger          *slog.Logger
	launchBrowser   func(ctx context.Context, opts browserauth.LaunchOptions) (browserSession, error)
	validateCookies func(cookies []*amazon.Cookie, fp amazon.BrowserFingerprint) ([]*amazon.Cookie, error)
	pollInterval    time.Duration
	goos            string
	now             func() time.Time
}

// NewAmazonConnector constructs an AmazonConnector.
func NewAmazonConnector(cfg *config.Config, logger *slog.Logger) *AmazonConnector {
	return &AmazonConnector{
		cfg:             cfg,
		logger:          logger,
		launchBrowser:   defaultLaunchBrowser,
		validateCookies: ValidateAndRefreshAmazonCookies,
		pollInterval:    defaultPollInterval,
		goos:            runtime.GOOS,
		now:             time.Now,
	}
}

func (c *AmazonConnector) currentTime() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

// AcquireAmazonCookieLease acquires the shared cross-process advisory lease for
// cookiePath so sync cookie persistence and connect/disconnect never race.
func AcquireAmazonCookieLease(cookiePath, operation string) (*procguard.Guard, error) {
	return acquireResourceLease(TargetAmazon, cookiePath, operation)
}

func (c *AmazonConnector) Descriptor() appconnect.TargetDescriptor {
	return appconnect.TargetDescriptor{
		Name:             TargetAmazon,
		DisplayName:      "Amazon",
		SupportsAccounts: true,
		SupportsPaste:    false,
	}
}

func (c *AmazonConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if req.ForDisconnect {
		path, _, _, err := c.resolveDisconnectPath(req.Account)
		if err != nil {
			return "", err
		}
		return "file:" + filepath.Clean(path), nil
	}
	normKey, _, _, _, err := c.resolveAmazonTarget(req)
	return normKey, err
}

// ResolveAmazonCookieFile is the single canonical Amazon cookie-path resolver
// shared across connect, disconnect, status, and CLI provider loading.
// Precedence: explicit cookieFile > cfg.Providers.Amazon.CookieFile (only when
// account == "") > ~/.amazon-go/cookies-<account>.json > ~/.amazon-go/cookies.json.
func ResolveAmazonCookieFile(cfg *config.Config, cookieFile, account string) (path string, isCustom bool, err error) {
	acct := strings.TrimSpace(account)
	if acct != "" && !targets.IsValidAccountName(acct) {
		return "", false, fmt.Errorf("invalid Amazon account name %q: use only letters, numbers, dashes, and underscores", acct)
	}
	cf := strings.TrimSpace(cookieFile)
	if cf == "" && acct == "" && cfg != nil {
		cf = strings.TrimSpace(cfg.Providers.Amazon.CookieFile)
	}
	if cf != "" {
		dest, dErr := AmazonCookieDestination(cf, "")
		if dErr != nil {
			return "", false, dErr
		}
		return dest, true, nil
	}
	dest, dErr := AmazonCookieDestination("", acct)
	if dErr != nil {
		return "", false, dErr
	}
	return dest, false, nil
}

func (c *AmazonConnector) resolveAmazonTarget(req appconnect.Request) (normKey, displayAccount, destination string, isCustomFile bool, err error) {
	account := strings.TrimSpace(req.Account)
	dest, isCustom, err := ResolveAmazonCookieFile(c.cfg, req.CookieFile, account)
	if err != nil {
		return "", "", "", false, err
	}
	if isCustom {
		return "file:" + filepath.Clean(dest), account, dest, true, nil
	}
	if account != "" {
		return "file:" + filepath.Clean(dest), account, dest, false, nil
	}
	if strings.TrimSpace(req.ProfileDir) != "" {
		return "file:" + filepath.Clean(dest), "", dest, true, nil
	}
	// Guided connect with no explicit account or configured cookie_file uses
	// the named "default" snapshot (~/.amazon-go/cookies-default.json).
	defaultDest, dErr := AmazonCookieDestination("", defaultAmazonAccount)
	if dErr != nil {
		return "", "", "", false, dErr
	}
	return "file:" + filepath.Clean(defaultDest), defaultAmazonAccount, defaultDest, false, nil
}

// resolveDisconnectPath resolves the exact cookie file path that Disconnect will
// remove, keeping explicit named accounts (including -account default) strictly
// bound to cookies-<account>.json while letting unnamed disconnect target
// cfg.Providers.Amazon.CookieFile > cookies-default.json > legacy cookies.json.
func (c *AmazonConnector) resolveDisconnectPath(account string) (path, resolvedAccount string, isCustom bool, err error) {
	acct := strings.TrimSpace(account)
	resolved, custom, err := ResolveAmazonCookieFile(c.cfg, "", acct)
	if err != nil {
		return "", "", false, err
	}
	if custom {
		return resolved, "", true, nil
	}
	if acct != "" {
		return resolved, acct, false, nil
	}
	namedDefault, err := AmazonCookieDestination("", defaultAmazonAccount)
	if err != nil {
		return "", "", false, err
	}
	if _, statErr := os.Lstat(namedDefault); statErr == nil {
		return namedDefault, defaultAmazonAccount, false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", false, fmt.Errorf("inspect Amazon cookie file: %w", statErr)
	}
	if _, statErr := os.Lstat(resolved); statErr == nil {
		return resolved, "", false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", false, fmt.Errorf("inspect Amazon cookie file: %w", statErr)
	}
	return namedDefault, defaultAmazonAccount, false, nil
}

func (c *AmazonConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	all, err := ListAllAmazonAccounts(c.cfg)
	if err != nil {
		return appconnect.TargetStatus{}, err
	}
	seen := make(map[string]struct{}, len(all))
	accounts := make([]string, 0, len(all))
	for _, acct := range all {
		if acct == "" {
			acct = defaultAmazonAccount
		}
		if _, dup := seen[acct]; dup {
			continue
		}
		seen[acct] = struct{}{}
		accounts = append(accounts, acct)
	}
	sort.Strings(accounts)
	return appconnect.TargetStatus{
		Connected: len(accounts) > 0,
		Accounts:  accounts,
		Source:    "file",
	}, nil
}

func (c *AmazonConnector) Connect(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	_, account, destination, isCustomFile, err := c.resolveAmazonTarget(req)
	if err != nil {
		return nil, err
	}

	var profileDir string
	if strings.TrimSpace(req.ProfileDir) != "" {
		profileDir, err = browserauth.ExpandUserPath(req.ProfileDir)
		if err != nil {
			return nil, fmt.Errorf("resolve Amazon profile dir: %w", err)
		}
		if info, statErr := os.Stat(profileDir); statErr != nil || !info.IsDir() {
			if statErr == nil {
				statErr = errors.New("not a directory")
			}
			return nil, fmt.Errorf("invalid profile dir %q: %w", profileDir, statErr)
		}
	} else {
		profileAcct := account
		if profileAcct == "" {
			profileAcct = defaultAmazonAccount
		}
		profileDir, err = PrepareAmazonProfile(profileAcct)
		if err != nil {
			return nil, err
		}
	}

	destLease, err := acquireResourceLease(TargetAmazon, destination, "connect amazon")
	if err != nil {
		return nil, err
	}
	defer destLease.Release()

	shadowWarning := ""
	if account == defaultAmazonAccount && !isCustomFile {
		shadowWarning = amazonLegacyDefaultWarning(destination)
	}

	emit(appconnect.StateStarting, "Launching browser for Amazon sign-in...")
	sess, err := c.launchBrowser(ctx, browserauth.LaunchOptions{
		BinaryPath: req.BrowserPath,
		StartURL:   amazonOrdersURL,
		ProfileDir: profileDir,
		Ephemeral:  false,
		Headless:   req.Headless,
		Logger:     c.logger,
	})
	if err != nil {
		if errors.Is(err, browserauth.ErrBrowserUnsupported) {
			return nil, fmt.Errorf("%w (Amazon guided browser connect is supported on macOS and Linux)", err)
		}
		return nil, err
	}
	defer func() { _ = sess.Close() }()

	emit(appconnect.StateWaitingForLogin, "Sign in to Amazon in the browser window. Itemize will continue automatically once Your Orders loads...")

	interval := c.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		harvested []*amazon.Cookie
		pageTitle string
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

		title, onOrders := findAmazonOrdersPage(pageTargets)
		if !onOrders {
			if req.Headless && hasAmazonSignInPage(pageTargets) {
				return nil, errors.New("browser profile is not logged into Amazon (redirected to sign-in). Rerun without -headless to sign in interactively")
			}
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
		filtered := filterAmazonCookies(rawCookies)
		if req.SkipValidation {
			if len(filtered) == 0 {
				continue
			}
		} else if !hasEssentialAmazonCookies(filtered, c.currentTime()) {
			continue
		}

		harvested = filtered
		pageTitle = title
		break
	}

	fp := DeriveAmazonFingerprint(sess.Version(), c.goos)
	// Close the browser as soon as cookies and version metadata are harvested so
	// the persistent profile lock is released before HTTP validation runs.
	_ = sess.Close()

	saveNow := c.currentTime()
	cookiesToSave := harvested
	if !req.SkipValidation {
		emit(appconnect.StateValidating, "Validating Amazon session...")
		refreshed, valErr := c.validateCookies(harvested, fp)
		if valErr != nil {
			return nil, &AmazonAuthCheckError{Err: valErr}
		}
		saveNow = c.currentTime()
		cookiesToSave = prepareAmazonCookies(refreshed, saveNow)
		if !hasEssentialAmazonCookies(cookiesToSave, saveNow) {
			return nil, &AmazonAuthCheckError{Err: errors.New("refreshed Amazon cookies are missing required unexpired auth cookies")}
		}
	} else {
		cookiesToSave = prepareAmazonCookies(harvested, saveNow)
	}

	if err := commit(func(_ context.Context) error {
		return replaceAmazonCookieSnapshotAt(destination, cookiesToSave, fp, saveNow)
	}); err != nil {
		return nil, fmt.Errorf("failed to save Amazon cookies: %w", err)
	}

	return &appconnect.ConnectionSummary{
		Target:          TargetAmazon,
		Account:         account,
		StorageBackend:  "file",
		StorageLocation: destination,
		ShadowWarning:   shadowWarning,
		Details: map[string]any{
			"cookies":     len(cookiesToSave),
			"title":       pageTitle,
			"profile_dir": profileDir,
		},
	}, nil
}

func (c *AmazonConnector) Disconnect(_ context.Context, account string) (*appconnect.DisconnectSummary, error) {
	path, resolvedAccount, isCustom, err := c.resolveDisconnectPath(account)
	if err != nil {
		return nil, err
	}

	// Skip creating missing directories when disconnecting an account whose
	// parent directory does not yet exist; an active Connect creates the parent
	// directory before acquiring the same lease.
	if _, dirErr := os.Stat(filepath.Dir(path)); errors.Is(dirErr, os.ErrNotExist) {
		return nil, appconnect.ErrNotConnected
	}

	// Acquire a cross-process lease derived from the canonical cookie destination
	// so disconnect cannot race a concurrent connect even when processes have
	// different HOME or ITEMIZE_CREDENTIALS_FILE settings.
	lease, lockErr := acquireResourceLease(TargetAmazon, path, "disconnect amazon")
	if lockErr != nil {
		return nil, lockErr
	}
	defer lease.Release()

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, appconnect.ErrNotConnected
		}
		return nil, fmt.Errorf("inspect Amazon cookie file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to remove symlink Amazon cookie file %q", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to remove non-regular Amazon cookie path %q", path)
	}
	if isCustom {
		if snapErr := verifyAmazonCookieSnapshot(path, info.Size()); snapErr != nil {
			return nil, fmt.Errorf("refusing to remove %q: %w; remove it manually or update providers.amazon.cookie_file", path, snapErr)
		}
	}
	if err := os.Remove(path); err != nil {
		return nil, fmt.Errorf("remove Amazon cookie file: %w", err)
	}
	return &appconnect.DisconnectSummary{
		Target:          TargetAmazon,
		Account:         resolvedAccount,
		StorageLocation: path,
	}, nil
}

const maxAmazonSnapshotInspectBytes = 4 << 20 // 4 MiB

// verifyAmazonCookieSnapshot ensures a custom providers.amazon.cookie_file
// genuinely contains an Amazon cookie snapshot before disconnect deletes it.
func verifyAmazonCookieSnapshot(path string, fileSize int64) error {
	if fileSize > maxAmazonSnapshotInspectBytes {
		return errors.New("file is too large to be an Amazon cookie snapshot")
	}
	// #nosec G304 -- path is the Lstat-verified regular file resolved for Amazon disconnect.
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read file to verify Amazon cookie snapshot: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxAmazonSnapshotInspectBytes+1))
	if err != nil {
		return fmt.Errorf("read file to verify Amazon cookie snapshot: %w", err)
	}
	if len(data) > maxAmazonSnapshotInspectBytes {
		return errors.New("file is too large to be an Amazon cookie snapshot")
	}

	var snap amazon.CookieFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return errors.New("file is not an Amazon cookie snapshot")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("file is not an Amazon cookie snapshot")
	}
	if snap.Cookies == nil {
		return errors.New("file is not an Amazon cookie snapshot (missing cookies list)")
	}
	if len(snap.Cookies) == 0 {
		if snap.UpdatedAt.IsZero() {
			return errors.New("file is not an Amazon cookie snapshot (empty cookies without updated_at)")
		}
		return nil
	}
	hasAmazonDomain := false
	for _, ck := range snap.Cookies {
		if ck == nil || strings.TrimSpace(ck.Name) == "" {
			return errors.New("file is not an Amazon cookie snapshot (invalid cookie entry)")
		}
		if DomainMatchesAmazon(ck.Domain) {
			hasAmazonDomain = true
		}
	}
	if !hasAmazonDomain {
		return errors.New("file is not an Amazon cookie snapshot (no Amazon cookie domains)")
	}
	return nil
}

// PrepareAmazonProfile creates and secures (~/.itemize/amazon/<account>, 0700)
// for a persistent isolated Chromium profile.
func PrepareAmazonProfile(account string) (string, error) {
	if account == "" {
		return "", errors.New("amazon setup requires -account <name>")
	}
	if !targets.IsValidAccountName(account) {
		return "", fmt.Errorf("invalid Amazon account name %q: use only letters, numbers, dashes, and underscores", account)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	profileDir := filepath.Join(homeDir, ".itemize", "amazon", account)
	if err := credentials.MkdirAllDurable(profileDir, 0o700); err != nil {
		return "", fmt.Errorf("failed to create Amazon browser profile %q: %w", profileDir, err)
	}
	// Always tighten the itemize-managed profile leaf to 0700 (even if it
	// already existed with broader permissions), without altering parent dirs.
	if runtime.GOOS != "windows" {
		// #nosec G302 -- itemize-managed browser profile holds session state; 0700 is intentional.
		if err := os.Chmod(profileDir, 0o700); err != nil {
			return "", fmt.Errorf("failed to secure Amazon browser profile %q: %w", profileDir, err)
		}
	}
	return profileDir, nil
}

// AmazonCookieDestination resolves the target cookie file path for an Amazon account,
// expanding leading ~/ prefixes consistently for all callers.
func AmazonCookieDestination(cookieFile, account string) (string, error) {
	if trimmed := strings.TrimSpace(cookieFile); trimmed != "" {
		expanded, err := browserauth.ExpandUserPath(trimmed)
		if err != nil {
			return "", fmt.Errorf("failed to expand Amazon cookie file path %q: %w", trimmed, err)
		}
		return expanded, nil
	}
	if strings.TrimSpace(account) != "" {
		path, err := amazon.CookiePathForAccount(account)
		if err != nil {
			return "", fmt.Errorf("failed to resolve Amazon account cookie file: %w", err)
		}
		return path, nil
	}
	path, err := amazon.DefaultCookiePath()
	if err != nil {
		return "", fmt.Errorf("failed to resolve default Amazon cookie file: %w", err)
	}
	return path, nil
}

// DomainMatchesAmazon reports whether a cookie domain belongs to Amazon US.
func DomainMatchesAmazon(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	return d == "amazon.com" || d == ".amazon.com" ||
		d == "www.amazon.com" || d == ".www.amazon.com"
}

// DeriveAmazonFingerprint builds an amazon-go BrowserFingerprint from CDP
// Browser.getVersion metadata without calling Runtime.enable. It normalizes
// "HeadlessChrome/" -> "Chrome/" and derives OS-aware Sec-CH-UA-Platform.
func DeriveAmazonFingerprint(ver browserauth.BrowserVersion, goos string) amazon.BrowserFingerprint {
	ua := strings.ReplaceAll(strings.TrimSpace(ver.UserAgent), "HeadlessChrome/", "Chrome/")
	major := extractChromiumMajorVersion(ver.Product)
	if major == "" {
		major = extractChromiumMajorVersion(ua)
	}
	secCHUA := ""
	if major != "" {
		secCHUA = fmt.Sprintf(`"Chromium";v="%s", "Not A(Brand";v="24"`, major)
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
	return amazon.BrowserFingerprint{
		UserAgent:       ua,
		SecCHUA:         secCHUA,
		SecCHUAMobile:   "?0",
		SecCHUAPlatform: platform,
	}
}

func extractChromiumMajorVersion(s string) string {
	for _, token := range []string{"HeadlessChrome/", "Chrome/", "Chromium/"} {
		idx := strings.Index(s, token)
		if idx < 0 {
			continue
		}
		rest := s[idx+len(token):]
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			return rest[:dot]
		}
	}
	return ""
}

// ValidateAndRefreshAmazonCookies verifies cookies via amazon-go HealthCheck
// inside a private 0700 temp directory (eliminating CWE-377 /tmp TOCTOU) and
// returns the refreshed cookie snapshot.
func ValidateAndRefreshAmazonCookies(cookies []*amazon.Cookie, fingerprint amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
	tmpDir, err := os.MkdirTemp("", "itemize-amazon-auth-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary Amazon auth directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// #nosec G302 -- temp dir holds transient Amazon cookies during validation; 0700 is intentional.
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to secure temporary Amazon auth directory: %w", err)
	}
	tempPath := filepath.Join(tmpDir, "cookies.json")

	opts := []amazon.Option{
		amazon.WithAutoSave(false),
		amazon.WithCookieFile(tempPath),
	}
	if fingerprint != (amazon.BrowserFingerprint{}) {
		opts = append(opts, amazon.WithBrowserFingerprint(fingerprint))
	}
	client, err := amazon.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Amazon validation client: %w", err)
	}
	client.CookieStore().Replace(cookies)
	client.CookieStore().SetBrowserFingerprint(fingerprint)
	if err := client.HealthCheck(); err != nil {
		return nil, err
	}
	if err := client.SaveCookies(); err != nil {
		return nil, fmt.Errorf("failed to save refreshed Amazon cookies: %w", err)
	}
	// #nosec G304 -- tempPath is inside a private 0700 MkdirTemp directory created above.
	data, err := os.ReadFile(tempPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read refreshed Amazon cookies: %w", err)
	}
	var refreshed amazon.CookieFile
	if err := json.Unmarshal(data, &refreshed); err != nil {
		return nil, fmt.Errorf("failed to parse refreshed Amazon cookies: %w", err)
	}
	return refreshed.Cookies, nil
}

// ReplaceAmazonCookieSnapshot durably and atomically writes an Amazon cookie
// snapshot to destination using credentials.WriteFileAtomic (0600 permissions,
// fsync + parent-dir sync) with symlink refusal and without altering permissions
// on pre-existing parent directories.
func ReplaceAmazonCookieSnapshot(destination string, cookies []*amazon.Cookie, fingerprint amazon.BrowserFingerprint) error {
	now := time.Now().UTC()
	return replaceAmazonCookieSnapshotAt(destination, prepareAmazonCookies(cookies, now), fingerprint, now)
}

func prepareAmazonCookies(cookies []*amazon.Cookie, now time.Time) []*amazon.Cookie {
	nowUnix := now.Unix()
	dedup := make(map[string]*amazon.Cookie, len(cookies))
	for _, ck := range cookies {
		if ck == nil || (ck.Expires > 0 && ck.Expires <= nowUnix) {
			continue
		}
		key := ck.Domain + "|" + ck.Path + "|" + ck.Name
		dedup[key] = ck
	}
	valid := make([]*amazon.Cookie, 0, len(dedup))
	for _, ck := range dedup {
		valid = append(valid, ck)
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].Name != valid[j].Name {
			return valid[i].Name < valid[j].Name
		}
		if valid[i].Domain != valid[j].Domain {
			return valid[i].Domain < valid[j].Domain
		}
		return valid[i].Path < valid[j].Path
	})
	return valid
}

func replaceAmazonCookieSnapshotAt(destination string, prepared []*amazon.Cookie, fingerprint amazon.BrowserFingerprint, now time.Time) error {
	if info, lstatErr := os.Lstat(destination); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink Amazon cookie destination %q", destination)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return fmt.Errorf("inspect Amazon cookie destination %q: %w", destination, lstatErr)
	}

	var fpCopy *amazon.BrowserFingerprint
	if fingerprint != (amazon.BrowserFingerprint{}) {
		fp := fingerprint
		fpCopy = &fp
	}
	payload := amazon.CookieFile{
		Cookies:            prepared,
		BrowserFingerprint: fpCopy,
		UpdatedAt:          now.UTC(),
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Amazon cookie snapshot: %w", err)
	}
	if err := credentials.WriteFileAtomic(destination, data); err != nil {
		return fmt.Errorf("failed to replace Amazon cookie file: %w", err)
	}
	return nil
}

func filterAmazonCookies(raw []browserauth.Cookie) []*amazon.Cookie {
	out := make([]*amazon.Cookie, 0, len(raw))
	for _, ck := range raw {
		if ck.Name == "" || ck.Value == "" || !DomainMatchesAmazon(ck.Domain) {
			continue
		}
		out = append(out, &amazon.Cookie{
			Name:     ck.Name,
			Value:    ck.Value,
			Domain:   ck.Domain,
			Path:     ck.Path,
			Expires:  int64(ck.Expires),
			Secure:   ck.Secure,
			HttpOnly: ck.HTTPOnly,
		})
	}
	return out
}

const minEssentialAmazonCookies = 4

func hasEssentialAmazonCookies(cookies []*amazon.Cookie, now time.Time) bool {
	essentialSet := make(map[string]struct{}, len(amazon.EssentialCookies()))
	for _, name := range amazon.EssentialCookies() {
		essentialSet[name] = struct{}{}
	}
	foundEssential := make(map[string]struct{}, len(essentialSet))
	var hasSessionID, hasAuth bool
	nowUnix := now.Unix()
	for _, ck := range cookies {
		if ck == nil || strings.TrimSpace(ck.Value) == "" {
			continue
		}
		if ck.Expires > 0 && ck.Expires <= nowUnix {
			continue
		}
		if _, ok := essentialSet[ck.Name]; ok {
			foundEssential[ck.Name] = struct{}{}
		}
		switch ck.Name {
		case "session-id":
			hasSessionID = true
		case "at-main", "x-main":
			hasAuth = true
		}
	}
	return hasSessionID && hasAuth && len(foundEssential) >= minEssentialAmazonCookies
}

func hasAmazonSignInPage(pageTargets []browserauth.TargetInfo) bool {
	for _, t := range pageTargets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(t.URL))
		if err != nil || !isAmazonHost(u.Hostname()) {
			continue
		}
		path := strings.ToLower(u.Path)
		if strings.HasPrefix(path, "/ap/signin") ||
			strings.HasPrefix(path, "/ap/mfa") ||
			strings.HasPrefix(path, "/ap/cvf") ||
			strings.Contains(strings.ToLower(t.Title), "amazon sign-in") {
			return true
		}
	}
	return false
}

func findAmazonOrdersPage(pageTargets []browserauth.TargetInfo) (title string, ok bool) {
	for _, t := range pageTargets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(t.URL))
		if err != nil || !isAmazonHost(u.Hostname()) {
			continue
		}
		path := strings.ToLower(u.Path)
		if strings.HasPrefix(path, "/ap/signin") ||
			strings.HasPrefix(path, "/ap/mfa") ||
			strings.HasPrefix(path, "/ap/cvf") {
			continue
		}
		if strings.Contains(path, "/order-history") || strings.Contains(path, "/your-orders") {
			return t.Title, true
		}
	}
	return "", false
}

func isAmazonHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "www.amazon.com" || h == "amazon.com"
}

func amazonLegacyDefaultWarning(defaultDest string) string {
	legacyPath, err := amazon.DefaultCookiePath()
	if err != nil || filepath.Clean(legacyPath) == filepath.Clean(defaultDest) {
		return ""
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		return ""
	}
	if _, statErr := os.Stat(defaultDest); statErr == nil {
		return ""
	}
	return fmt.Sprintf("legacy %s also exists alongside cookies-default.json; run 'itemize doctor' to verify and remove stale cookies.json if unused", legacyPath)
}

// ListAmazonAccounts returns the sorted names of saved amazon-go cookie accounts
// found under ~/.amazon-go (files named cookies-<account>.json).
func ListAmazonAccounts() ([]string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	cookieDir := filepath.Join(homeDir, ".amazon-go")
	entries, err := os.ReadDir(cookieDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read Amazon cookie directory: %w", err)
	}

	var accounts []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "cookies-") && strings.HasSuffix(name, ".json") {
			account := strings.TrimSuffix(strings.TrimPrefix(name, "cookies-"), ".json")
			if account != "" && targets.IsValidAccountName(account) {
				accounts = append(accounts, account)
			}
		}
	}
	sort.Strings(accounts)
	return accounts, nil
}

// ListAllAmazonAccounts returns all discovered Amazon accounts on disk:
// "" if the default ~/.amazon-go/cookies.json (or configured CookieFile) exists
// and is non-empty, followed by sorted named accounts from cookies-<account>.json.
func ListAllAmazonAccounts(cfg *config.Config) ([]string, error) {
	named, err := ListAmazonAccounts()
	if err != nil {
		return nil, err
	}

	var accounts []string
	defaultPath, _, err := ResolveAmazonCookieFile(cfg, "", "")
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(defaultPath); statErr == nil && !info.IsDir() && info.Size() > 0 {
		accounts = append(accounts, "")
	}
	accounts = append(accounts, named...)
	return accounts, nil
}
