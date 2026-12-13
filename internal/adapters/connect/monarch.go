// Package connect implements concrete guided browser and paste connectors
// (Monarch, Amazon, and Walmart) on top of browserauth and credentials.Store.
package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

const (
	TargetMonarch = "monarch"
	monarchAppURL = "https://app.monarch.com"

	// MaxPasteBytes caps pasted credential input (raw Cookie header or DevTools cURL)
	// across CLI reading and Monarch paste parsing.
	MaxPasteBytes = 1 << 20 // 1 MiB

	defaultPollInterval  = time.Second
	maxMonarchValRetries = 3
)

// browserSession is the narrow consumer-side boundary around browserauth.Session.
type browserSession interface {
	GetTargets(ctx context.Context) ([]browserauth.TargetInfo, error)
	GetCookies(ctx context.Context) ([]browserauth.Cookie, error)
	Version() browserauth.BrowserVersion
	Done() <-chan struct{}
	Close() error
}

type liveBrowserSession struct {
	sess *browserauth.Session
}

func (l *liveBrowserSession) GetTargets(ctx context.Context) ([]browserauth.TargetInfo, error) {
	return l.sess.CDP().GetTargets(ctx)
}

func (l *liveBrowserSession) GetCookies(ctx context.Context) ([]browserauth.Cookie, error) {
	return l.sess.CDP().GetCookies(ctx)
}

func (l *liveBrowserSession) Version() browserauth.BrowserVersion { return l.sess.Version() }
func (l *liveBrowserSession) Done() <-chan struct{}               { return l.sess.Done() }
func (l *liveBrowserSession) Close() error                        { return l.sess.Close() }

func defaultLaunchBrowser(ctx context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
	sess, err := browserauth.Launch(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &liveBrowserSession{sess: sess}, nil
}

// MonarchConnector guides Monarch sign-in in an ephemeral isolated Chromium
// window (or validates a pasted Cookie / DevTools cURL) and stores the session
// cookie in credentials.Store.
type MonarchConnector struct {
	cfg            *config.Config
	store          credentials.Store
	logger         *slog.Logger
	launchBrowser  func(ctx context.Context, opts browserauth.LaunchOptions) (browserSession, error)
	validateCookie func(ctx context.Context, cookie string) (int, error)
	pollInterval   time.Duration
	now            func() time.Time
}

// NewMonarchConnector builds a MonarchConnector backed by cfg and store.
func NewMonarchConnector(cfg *config.Config, store credentials.Store, logger *slog.Logger) *MonarchConnector {
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	return &MonarchConnector{
		cfg:           cfg,
		store:         store,
		logger:        logger,
		launchBrowser: defaultLaunchBrowser,
		validateCookie: func(ctx context.Context, cookie string) (int, error) {
			client, err := clients.NewMonarchClientFromCookie(cookie, logger)
			if err != nil {
				return 0, err
			}
			cats, err := client.Transactions.Categories().List(ctx)
			if err != nil {
				return 0, err
			}
			return len(cats), nil
		},
		pollInterval: defaultPollInterval,
		now:          time.Now,
	}
}

func (c *MonarchConnector) Descriptor() appconnect.TargetDescriptor {
	return appconnect.TargetDescriptor{
		Name:             TargetMonarch,
		DisplayName:      "Monarch",
		SupportsAccounts: false,
		SupportsPaste:    true,
	}
}

func (c *MonarchConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if strings.TrimSpace(req.Account) != "" {
		return "", appconnect.ErrAccountUnsupported
	}
	return "", nil
}

func (c *MonarchConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	res, err := clients.ResolveMonarchCookieWithStore(c.cfg, c.store)
	if err != nil {
		return appconnect.TargetStatus{}, err
	}
	return appconnect.TargetStatus{
		Connected: res.Cookie != "",
		Source:    res.Source,
		ExpiresAt: res.ExpiresAt,
	}, nil
}

func (c *MonarchConnector) Connect(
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

func (c *MonarchConnector) acquireCrossProcessLease(operation string) (*procguard.Guard, error) {
	targetPath, err := monarchLeaseResourcePath(c.store)
	if err != nil {
		return nil, err
	}
	return acquireResourceLease(TargetMonarch, targetPath, operation)
}

func monarchLeaseResourcePath(store credentials.Store) (string, error) {
	if store != nil {
		if path := strings.TrimSpace(store.ConfiguredFilePath()); path != "" {
			return path, nil
		}
	}
	defPath, err := credentials.DefaultCredentialsPath()
	if err != nil {
		return "", fmt.Errorf("resolve Monarch credentials path for lock: %w", err)
	}
	return defPath, nil
}

// canonicalLeasePath normalizes a resource file path by resolving symlinks on
// the deepest existing parent directory while preserving the original leaf
// basename. Resolving only ancestors keeps paths under symlinked roots (e.g.
// macOS /var -> /private/var or a symlinked $HOME) mapped to one lock before
// and after leaf directories are created, without following a rejected symlink
// leaf into an unrelated target directory.
func canonicalLeasePath(raw string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(abs)
	leaf := filepath.Base(abs)
	if parent == abs {
		return abs, nil
	}
	if realParent, symErr := filepath.EvalSymlinks(parent); symErr == nil {
		return filepath.Join(realParent, leaf), nil
	}
	cur := parent
	tail := []string{leaf}
	for {
		next := filepath.Dir(cur)
		if next == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = next
		if realAncestor, symErr := filepath.EvalSymlinks(cur); symErr == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, realAncestor)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
	}
}

// writeAtomicNoSymlink refuses symlink destinations via Lstat before delegating
// to credentials.WriteFileAtomic (0600 permissions, fsync + parent-dir sync).
func writeAtomicNoSymlink(destination string, data []byte, label string) error {
	if info, lstatErr := os.Lstat(destination); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink %s cookie destination %q", label, destination)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return fmt.Errorf("inspect %s cookie destination %q: %w", label, destination, lstatErr)
	}
	if err := credentials.WriteFileAtomic(destination, data); err != nil {
		return fmt.Errorf("failed to replace %s cookie file: %w", label, err)
	}
	return nil
}

// removeCookieFileUnderLease safely removes a regular cookie snapshot file under
// its cross-process advisory lease without creating missing parent directories
// and while refusing symlinks, non-regular paths, or unverified custom files.
func removeCookieFileUnderLease(
	namespace, path, label, operation string,
	verify func(path string, size int64) error,
) error {
	// Skip creating missing directories when disconnecting if the parent
	// directory does not yet exist; Connect creates it before acquiring the lease.
	if _, dirErr := os.Stat(filepath.Dir(path)); errors.Is(dirErr, os.ErrNotExist) {
		return appconnect.ErrNotConnected
	}

	lease, lockErr := acquireResourceLease(namespace, path, operation)
	if lockErr != nil {
		return lockErr
	}
	defer lease.Release()

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return appconnect.ErrNotConnected
		}
		return fmt.Errorf("inspect %s cookie file: %w", label, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to remove symlink %s cookie file %q", label, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove non-regular %s cookie path %q", label, path)
	}
	if verify != nil {
		if err := verify(path, info.Size()); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove %s cookie file: %w", label, err)
	}
	return nil
}

// acquireResourceLease acquires a cross-process advisory lock inside a dedicated
// .itemize-locks subdirectory derived from resourcePath's canonical parent dir,
// keyed by a SHA-256 hash of namespace + case-normalized canonical resourcePath.
// Lease files stay separate from credential/cookie files and never depend on
// HOME, ITEMIZE_CREDENTIALS_FILE, or probing the OS keyring.
func acquireResourceLease(namespace, resourcePath, operation string) (*procguard.Guard, error) {
	canonical, err := canonicalLeasePath(resourcePath)
	if err != nil {
		return nil, fmt.Errorf("canonicalize %s lock target: %w", namespace, err)
	}
	lockDir := filepath.Join(filepath.Dir(canonical), ".itemize-locks")
	if err := credentials.MkdirAllDurable(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create connect lock directory: %w", err)
	}
	scopePath := canonical
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		scopePath = strings.ToLower(scopePath)
	}
	sum := sha256.Sum256([]byte(namespace + ":" + scopePath))
	lockPath := filepath.Join(lockDir, "connect-"+hex.EncodeToString(sum[:16])+".lock")
	return procguard.TryAcquireLiteral(lockPath, operation)
}

func (c *MonarchConnector) connectPaste(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	if strings.TrimSpace(req.BrowserPath) != "" {
		return nil, errors.New("cannot combine -paste with -browser")
	}
	cookieHeader, err := ParseMonarchPasteInput(req.PasteInput)
	if err != nil {
		return nil, err
	}

	lease, err := c.acquireCrossProcessLease("connect monarch")
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	emit(appconnect.StateValidating, "Validating pasted Monarch session...")
	catCount, err := c.validateCookie(ctx, cookieHeader)
	if err != nil {
		return nil, fmt.Errorf("monarch rejected the pasted session cookie: %w", err)
	}

	return c.persistMonarchCookie(ctx, cookieHeader, time.Time{}, catCount, 0, commit)
}

func (c *MonarchConnector) connectBrowser(
	ctx context.Context,
	req appconnect.Request,
	emit func(state, msg string),
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	lease, err := c.acquireCrossProcessLease("connect monarch")
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	emit(appconnect.StateStarting, "Launching browser for Monarch sign-in...")
	sess, err := c.launchBrowser(ctx, browserauth.LaunchOptions{
		BinaryPath: req.BrowserPath,
		StartURL:   monarchAppURL,
		Ephemeral:  true,
		Logger:     c.logger,
	})
	if err != nil {
		if errors.Is(err, browserauth.ErrBrowserUnsupported) {
			return nil, fmt.Errorf("%w; use 'itemize connect monarch -paste' instead", err)
		}
		return nil, err
	}
	defer func() { _ = sess.Close() }()

	emit(appconnect.StateWaitingForLogin, "Sign in to Monarch in the browser window. Itemize will continue automatically once authenticated...")

	interval := c.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		lastFailedCookie string
		failedAttempts   int
		lastValErr       error
	)

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-sess.Done():
			return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
		case <-ticker.C:
		}

		targets, err := sess.GetTargets(ctx)
		if err != nil {
			if isSessionClosed(sess, err) {
				return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
			}
			if errors.Is(err, browserauth.ErrTransportClosed) {
				return nil, err
			}
			continue
		}
		if !hasAuthenticatedMonarchPage(targets) {
			continue
		}

		cookies, err := sess.GetCookies(ctx)
		if err != nil {
			if isSessionClosed(sess, err) {
				return nil, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
			}
			if errors.Is(err, browserauth.ErrTransportClosed) {
				return nil, err
			}
			continue
		}

		cookieHeader, expiresAt, count, ok := buildMonarchCookieHeader(cookies, c.now().UTC())
		if !ok {
			continue
		}

		emit(appconnect.StateValidating, "Validating Monarch session...")
		catCount, valErr := c.validateCookie(ctx, cookieHeader)
		if valErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if cookieHeader == lastFailedCookie {
				failedAttempts++
			} else {
				lastFailedCookie = cookieHeader
				failedAttempts = 1
			}
			lastValErr = valErr
			if failedAttempts >= maxMonarchValRetries {
				return nil, fmt.Errorf("monarch session validation failed: %w", lastValErr)
			}
			emit(appconnect.StateWaitingForLogin, "Waiting for Monarch session to settle...")
			continue
		}

		// Close the ephemeral browser before entering StateCommitting so Wait
		// reports the settled credential write without blocking on teardown.
		_ = sess.Close()
		summary, err := c.persistMonarchCookie(ctx, cookieHeader, expiresAt, catCount, count, commit)
		if err != nil {
			return nil, err
		}
		return summary, nil
	}
}

func (c *MonarchConnector) persistMonarchCookie(
	_ context.Context,
	cookieHeader string,
	expiresAt time.Time,
	catCount int,
	cookieCount int,
	commit appconnect.CommitFunc,
) (*appconnect.ConnectionSummary, error) {
	// Determine env/config shadowing up front from configuration via the shared
	// clients formatter without depending on post-commit store reads.
	shadowRes, _ := clients.ResolveMonarchCookieWithStore(c.cfg, nil)
	shadowWarning := clients.MonarchShadowWarningForResolution(shadowRes)

	rec := credentials.Record{
		Provider:      credentials.ProviderMonarch,
		Kind:          credentials.KindSessionCookie,
		SessionCookie: cookieHeader,
		ExpiresAt:     expiresAt,
	}
	var (
		storeInfo      credentials.StoreInfo
		cleanupWarning string
	)
	if err := commit(func(writeCtx context.Context) error {
		if err := c.store.Set(writeCtx, rec); err != nil {
			if credentials.IsFallbackCleanupError(err) {
				// Keyring commit succeeded; only removing the superseded fallback copy failed.
				storeInfo = credentials.StoreInfo{Backend: credentials.BackendKeyring}
				cleanupWarning = err.Error()
				return nil
			}
			return err
		}
		if _, info, infoErr := c.store.GetWithInfo(writeCtx, credentials.ProviderMonarch); infoErr == nil {
			storeInfo = info
		} else {
			storeInfo = c.store.Info(writeCtx)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if cleanupWarning != "" {
		if shadowWarning != "" {
			shadowWarning += "; " + cleanupWarning
		} else {
			shadowWarning = cleanupWarning
		}
	}

	details := map[string]any{
		"categories": catCount,
	}
	if cookieCount > 0 {
		details["cookies"] = cookieCount
	}
	return &appconnect.ConnectionSummary{
		Target:          TargetMonarch,
		StorageBackend:  storeInfo.Backend,
		StorageLocation: storeInfo.Path,
		ExpiresAt:       expiresAt,
		ShadowWarning:   shadowWarning,
		Details:         details,
	}, nil
}

func (c *MonarchConnector) Disconnect(ctx context.Context, account string) (*appconnect.DisconnectSummary, error) {
	if strings.TrimSpace(account) != "" {
		return nil, appconnect.ErrAccountUnsupported
	}
	lease, err := c.acquireCrossProcessLease("disconnect monarch")
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	_, info, err := c.store.GetWithInfo(ctx, credentials.ProviderMonarch)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return nil, appconnect.ErrNotConnected
		}
		return nil, err
	}
	if err := c.store.Delete(ctx, credentials.ProviderMonarch); err != nil {
		return nil, err
	}
	summary := &appconnect.DisconnectSummary{Target: TargetMonarch}
	if info.Backend == credentials.BackendFile && strings.TrimSpace(info.Path) != "" {
		summary.StorageLocation = info.Path
	}
	return summary, nil
}

func hasAuthenticatedMonarchPage(targets []browserauth.TargetInfo) bool {
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(t.URL))
		if err != nil {
			continue
		}
		if !strings.EqualFold(u.Hostname(), "app.monarch.com") {
			continue
		}
		path := strings.ToLower(strings.TrimSpace(u.Path))
		if isMonarchAuthPath(path) {
			continue
		}
		return true
	}
	return false
}

func isMonarchAuthPath(path string) bool {
	if path == "" || path == "/" {
		// Wait until Monarch finishes redirecting to an authenticated app route
		// (e.g. /dashboard, /transactions, /accounts) or has settled past /login.
		return false
	}
	for _, prefix := range []string{"/login", "/signin", "/signup", "/auth", "/oauth", "/reset-password"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func monarchCookieDomainRank(domain string) int {
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case "api.monarch.com":
		return 3
	case ".api.monarch.com":
		return 2
	case ".monarch.com":
		return 1
	default:
		return 0
	}
}

// cookiePathMatches implements RFC 6265 §5.1.4 path matching so cookies scoped
// to unrelated paths (e.g. /auth) cannot shadow root-scoped / cookies sent to /graphql.
func cookiePathMatches(reqPath, cookiePath string) bool {
	cp := strings.TrimSpace(cookiePath)
	if cp == "" || cp == "/" {
		return true
	}
	if !strings.HasPrefix(cp, "/") {
		return false
	}
	if reqPath == cp {
		return true
	}
	if strings.HasPrefix(reqPath, cp) {
		return strings.HasSuffix(cp, "/") || (len(reqPath) > len(cp) && reqPath[len(cp)] == '/')
	}
	return false
}

// selectCookiesByRank filters browser cookies by domain rank and RFC 6265 §5.1.4
// path matching across every required path in reqPaths, drops expired or
// malformed entries, and picks the most specific entry per cookie name (higher
// domain rank, then longer path).
func selectCookiesByRank(
	cookies []browserauth.Cookie,
	now time.Time,
	rankFn func(domain string) int,
	reqPaths ...string,
) map[string]browserauth.Cookie {
	type picked struct {
		cookie browserauth.Cookie
		rank   int
	}
	byName := make(map[string]picked)
	for _, ck := range cookies {
		rank := rankFn(ck.Domain)
		if rank == 0 {
			continue
		}
		pathOK := true
		for _, rp := range reqPaths {
			if !cookiePathMatches(rp, ck.Path) {
				pathOK = false
				break
			}
		}
		if !pathOK {
			continue
		}
		name := strings.TrimSpace(ck.Name)
		val := strings.TrimSpace(ck.Value)
		if name == "" || val == "" {
			continue
		}
		if strings.ContainsAny(name, "\r\n;=") || strings.ContainsAny(val, "\r\n") {
			continue
		}
		if ck.Expires > 0 {
			exp := time.Unix(int64(ck.Expires), 0).UTC()
			if !exp.After(now) {
				continue
			}
		}
		ck.Name = name
		ck.Value = val
		prev, exists := byName[name]
		if !exists || rank > prev.rank || (rank == prev.rank && len(ck.Path) > len(prev.cookie.Path)) {
			byName[name] = picked{cookie: ck, rank: rank}
		}
	}
	out := make(map[string]browserauth.Cookie, len(byName))
	for name, p := range byName {
		out[name] = p.cookie
	}
	return out
}

// buildMonarchCookieHeader filters browser cookies to api.monarch.com /
// .api.monarch.com / .monarch.com matching RFC 6265 §5.1.4 path rules for
// "/graphql", drops expired cookies, and applies deterministic specificity
// precedence (api.monarch.com > .api.monarch.com > .monarch.com, longer path first).
func buildMonarchCookieHeader(cookies []browserauth.Cookie, now time.Time) (header string, sessionExpiry time.Time, count int, ok bool) {
	byName := selectCookiesByRank(cookies, now, monarchCookieDomainRank, "/graphql")

	sid, hasSID := byName["session_id"]
	if !hasSID || sid.Value == "" {
		sid, hasSID = byName["sessionid"]
	}
	if !hasSID || sid.Value == "" {
		return "", time.Time{}, 0, false
	}
	if sid.Expires > 0 {
		sessionExpiry = time.Unix(int64(sid.Expires), 0).UTC()
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+byName[name].Value)
	}
	return strings.Join(parts, "; "), sessionExpiry, len(parts), true
}

// ParseMonarchPasteInput extracts a Monarch Cookie header value from either a
// raw Cookie string or a DevTools "Copy as cURL" command (supporting single-
// quoted, double-quoted, and bash $'...' ANSI-C strings). Rejects CR/LF inside
// the final cookie value.
func ParseMonarchPasteInput(raw string) (string, error) {
	if len(raw) > MaxPasteBytes {
		return "", fmt.Errorf("pasted input exceeds %d bytes", MaxPasteBytes)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("pasted Monarch cookie input is empty")
	}

	var cookie string
	if looksLikeCurlCommand(trimmed) {
		extracted, err := extractCookieFromCurl(trimmed)
		if err != nil {
			return "", err
		}
		cookie = extracted
	} else {
		cookie = trimmed
		if len(cookie) >= 7 && strings.EqualFold(cookie[:7], "cookie:") {
			cookie = strings.TrimSpace(cookie[7:])
		}
	}

	if strings.ContainsAny(cookie, "\r\n") {
		return "", errors.New("invalid Monarch cookie: contains CR/LF control characters")
	}
	cookie = strings.TrimSpace(cookie)
	if cookie == "" || !strings.Contains(cookie, "=") {
		return "", errors.New("invalid Monarch cookie: expected 'session_id=...; csrftoken=...' or a DevTools 'Copy as cURL (bash)' command")
	}
	return cookie, nil
}

func looksLikeCurlCommand(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	first := strings.ToLower(fields[0])
	return first == "curl" || first == "curl.exe" ||
		strings.HasSuffix(first, "/curl") ||
		strings.HasSuffix(first, "/curl.exe") ||
		strings.HasSuffix(first, `\curl.exe`)
}

// looksLikeWindowsCmdCurl detects Chrome/Edge DevTools "Copy as cURL (cmd)"
// caret-escaped syntax (^" or trailing ^ line continuations) strictly outside
// Bash single-, double-, and $'...' quoted arguments so literal carets inside
// quoted JSON payloads (such as --data-raw '{"pattern":"^"}') are not rejected.
func looksLikeWindowsCmdCurl(s string) bool {
	inSingle := false
	inANSIC := false
	inDouble := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			}
		case inANSIC:
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '\'' {
				inANSIC = false
			}
		case inDouble:
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
		default:
			switch ch {
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case '\'':
				inSingle = true
			case '$':
				if i+1 < len(s) && s[i+1] == '\'' {
					inANSIC = true
					i++
				}
			case '"':
				inDouble = true
			case '^':
				if i+1 < len(s) && s[i+1] == '"' {
					return true
				}
				// Trailing unquoted caret line continuation (e.g. "curl ... ^\n").
				j := i + 1
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				if j < len(s) && (s[j] == '\n' || s[j] == '\r') {
					return true
				}
			}
		}
	}
	return false
}

func extractCookieFromCurl(raw string) (string, error) {
	if looksLikeWindowsCmdCurl(raw) {
		return "", errors.New(`detected Windows cmd cURL syntax (^" / ^); in DevTools choose 'Copy as cURL (bash)' or paste the raw Cookie header instead`)
	}
	tokens, err := tokenizeShellCommand(raw)
	if err != nil {
		return "", fmt.Errorf("parse cURL command: %w", err)
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-b" || tok == "--cookie":
			if i+1 < len(tokens) {
				return tokens[i+1], nil
			}
		case strings.HasPrefix(tok, "--cookie="):
			return strings.TrimPrefix(tok, "--cookie="), nil
		case tok == "-H" || tok == "--header":
			if i+1 < len(tokens) {
				if val, ok := parseCookieHeaderArg(tokens[i+1]); ok {
					return val, nil
				}
				i++
			}
		case strings.HasPrefix(tok, "--header="):
			if val, ok := parseCookieHeaderArg(strings.TrimPrefix(tok, "--header=")); ok {
				return val, nil
			}
		}
	}
	return "", errors.New("no Cookie header (-H 'cookie: ...' or -b '...') found in pasted cURL command")
}

func parseCookieHeaderArg(arg string) (string, bool) {
	colon := strings.IndexByte(arg, ':')
	if colon < 0 {
		return "", false
	}
	if !strings.EqualFold(strings.TrimSpace(arg[:colon]), "cookie") {
		return "", false
	}
	return strings.TrimSpace(arg[colon+1:]), true
}

// tokenizeShellCommand splits a POSIX/bash cURL command into arguments,
// handling backslash line continuations, single quotes, double quotes, and
// bash ANSI-C $'...' strings.
func tokenizeShellCommand(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false

	flush := func() {
		if inToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inToken = false
		}
	}

	i := 0
	for i < len(s) {
		ch := s[i]
		switch ch {
		case ' ', '\t', '\r', '\n':
			flush()
			i++
		case '\\':
			if i+1 < len(s) && s[i+1] == '\n' {
				i += 2
				continue
			}
			if i+2 < len(s) && s[i+1] == '\r' && s[i+2] == '\n' {
				i += 3
				continue
			}
			inToken = true
			if i+1 < len(s) {
				cur.WriteByte(s[i+1])
				i += 2
			} else {
				i++
			}
		case '\'':
			inToken = true
			i++
			end := strings.IndexByte(s[i:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated single-quoted string")
			}
			cur.WriteString(s[i : i+end])
			i += end + 1
		case '$':
			if i+1 < len(s) && s[i+1] == '\'' {
				inToken = true
				decoded, next, err := decodeANSICString(s, i+2)
				if err != nil {
					return nil, err
				}
				cur.WriteString(decoded)
				i = next
				continue
			}
			inToken = true
			cur.WriteByte(ch)
			i++
		case '"':
			inToken = true
			i++
			closed := false
			for i < len(s) {
				c := s[i]
				if c == '"' {
					i++
					closed = true
					break
				}
				if c == '\\' && i+1 < len(s) {
					next := s[i+1]
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						cur.WriteByte(next)
						i += 2
						continue
					}
					if next == '\n' {
						i += 2
						continue
					}
				}
				cur.WriteByte(c)
				i++
			}
			if !closed {
				return nil, errors.New("unterminated double-quoted string")
			}
		default:
			inToken = true
			cur.WriteByte(ch)
			i++
		}
	}
	flush()
	return tokens, nil
}

func decodeANSICString(s string, start int) (string, int, error) {
	var out strings.Builder
	i := start
	for i < len(s) {
		ch := s[i]
		if ch == '\'' {
			return out.String(), i + 1, nil
		}
		if ch != '\\' {
			out.WriteByte(ch)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", 0, errors.New("unterminated $'...' escape sequence")
		}
		switch s[i] {
		case '\'', '"', '\\', '?':
			out.WriteByte(s[i])
			i++
		case 'n':
			out.WriteByte('\n')
			i++
		case 'r':
			out.WriteByte('\r')
			i++
		case 't':
			out.WriteByte('\t')
			i++
		case 'x':
			i++
			hexDigits := takeHex(s[i:], 2)
			if hexDigits == "" {
				out.WriteString(`\x`)
				continue
			}
			val, err := strconv.ParseUint(hexDigits, 16, 8)
			if err == nil {
				out.WriteByte(byte(val))
			}
			i += len(hexDigits)
		case 'u', 'U':
			maxLen := 4
			if s[i] == 'U' {
				maxLen = 8
			}
			i++
			hexDigits := takeHex(s[i:], maxLen)
			if hexDigits == "" {
				continue
			}
			val, err := strconv.ParseUint(hexDigits, 16, 32)
			if err == nil && utf8.ValidRune(rune(val)) {
				out.WriteRune(rune(val))
			}
			i += len(hexDigits)
		default:
			out.WriteByte('\\')
			out.WriteByte(s[i])
			i++
		}
	}
	return "", 0, errors.New("unterminated $'...' string")
}

func takeHex(s string, maxLen int) string {
	n := 0
	for n < len(s) && n < maxLen {
		c := s[n]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			n++
			continue
		}
		break
	}
	return s[:n]
}

func isSessionClosed(sess browserSession, err error) bool {
	if errors.Is(err, browserauth.ErrBrowserClosed) {
		return true
	}
	select {
	case <-sess.Done():
		return true
	default:
		return false
	}
}
