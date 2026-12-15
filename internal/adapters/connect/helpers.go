package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
)

const maxCookieSnapshotBytes = 4 << 20 // 4 MiB

var (
	errFileTooLarge   = errors.New("file exceeds maximum size")
	errFileSymlink    = errors.New("path is a symlink")
	errFileNonRegular = errors.New("path is not a regular file")
)

type snapshotInspectSpec struct {
	label       string
	fixCmd      string
	maxBytes    int64
	errNotFound error
	errSymlink  error
	errNonReg   error
	errEmpty    error
	errTooLarge error
}

// inspectSnapshotFile validates metadata for a credential/cookie snapshot
// without following a leaf symlink (Lstat), enforcing regular, non-empty,
// bounded-size invariants uniformly across Status, discovery, doctor, and sync.
func inspectSnapshotFile(path string, spec snapshotInspectSpec) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w (%s); run '%s'", spec.errNotFound, path, spec.fixCmd)
		}
		return nil, fmt.Errorf("inspect %s file: %w", spec.label, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w (%q): remove or move the symlink aside before running '%s'", spec.errSymlink, path, spec.fixCmd)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w (%q)", spec.errNonReg, path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%w (%q); run '%s'", spec.errEmpty, path, spec.fixCmd)
	}
	if info.Size() > spec.maxBytes {
		return nil, fmt.Errorf("%w (%q exceeds %d bytes)", spec.errTooLarge, path, spec.maxBytes)
	}
	return info, nil
}

// readSnapshotFile opens path without following a leaf symlink, validates the
// opened handle as a regular non-empty bounded-size file, and reads its bytes
// from that same file handle without a path-based reopen.
func readSnapshotFile(path string, spec snapshotInspectSpec) ([]byte, error) {
	f, info, err := openRegularNoFollow(path)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("%w (%s); run '%s'", spec.errNotFound, path, spec.fixCmd)
		case errors.Is(err, errFileSymlink):
			return nil, fmt.Errorf("%w (%q): remove or move the symlink aside before running '%s'", spec.errSymlink, path, spec.fixCmd)
		case errors.Is(err, errFileNonRegular):
			return nil, fmt.Errorf("%w (%q)", spec.errNonReg, path)
		default:
			return nil, fmt.Errorf("read %s file: %w", spec.label, err)
		}
	}
	defer func() { _ = f.Close() }()

	if info.Size() == 0 {
		return nil, fmt.Errorf("%w (%q); run '%s'", spec.errEmpty, path, spec.fixCmd)
	}
	if info.Size() > spec.maxBytes {
		return nil, fmt.Errorf("%w (%q exceeds %d bytes)", spec.errTooLarge, path, spec.maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, spec.maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s file: %w", spec.label, err)
	}
	if int64(len(data)) > spec.maxBytes {
		return nil, fmt.Errorf("%w (%q exceeds %d bytes)", spec.errTooLarge, path, spec.maxBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w (%q); run '%s'", spec.errEmpty, path, spec.fixCmd)
	}
	return data, nil
}

// readBoundedFile opens a regular file without following a leaf symlink and
// reads at most maxBytes from that handle, returning errFileTooLarge if the
// file exceeds maxBytes.
func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, info, err := openRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	if info.Size() > maxBytes {
		return nil, errFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errFileTooLarge
	}
	return data, nil
}

// openRegularVerifySameFile opens path while rejecting leaf symlinks and
// non-regular files and verifying the opened handle matches the Lstat identity.
// Used as the Windows implementation of openRegularNoFollow and directly tested
// on all platforms.
//
//nolint:unused // Called by open_windows.go on Windows builds and tested directly on all platforms.
func openRegularVerifySameFile(path string) (*os.File, os.FileInfo, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errFileSymlink
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, errFileNonRegular
	}

	// #nosec G304 -- opens a local credential snapshot verified via Lstat and SameFile.
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !finfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errFileNonRegular
	}
	if !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, nil, errFileSymlink
	}
	return f, finfo, nil
}

// encodeIndentedJSON marshals a credential/cookie snapshot as pretty-printed
// JSON terminated with a trailing newline.
func encodeIndentedJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// newPrivateCookieTempDir creates a private 0700 temporary directory (on POSIX,
// eliminating CWE-377 /tmp TOCTOU) for transient session cookie operations,
// optionally seeding cookies.json with mode 0600 when seed is non-nil.
func newPrivateCookieTempDir(prefix string, seed []byte) (tmpDir, cookiePath string, cleanup func(), err error) {
	tmpDir, err = os.MkdirTemp("", prefix)
	if err != nil {
		return "", "", func() {}, fmt.Errorf("create temporary cookie directory: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(tmpDir) }
	if runtime.GOOS != "windows" {
		// #nosec G302 -- temp dir holds transient session cookies during validation/sync; 0700 is intentional.
		if err = os.Chmod(tmpDir, 0o700); err != nil {
			cleanup()
			return "", "", func() {}, fmt.Errorf("secure temporary cookie directory: %w", err)
		}
	}

	cookiePath = filepath.Join(tmpDir, "cookies.json")
	if seed != nil {
		if err = os.WriteFile(cookiePath, seed, 0o600); err != nil {
			cleanup()
			return "", "", func() {}, fmt.Errorf("write temporary cookie snapshot: %w", err)
		}
	}
	return tmpDir, cookiePath, cleanup, nil
}

// classifyBrowserPollErr maps browser/CDP poll errors uniformly: returns
// (fatalErr, true) when the browser closed or the pipe transport died, or
// (nil, false) for transient poll errors that callers should retry.
func classifyBrowserPollErr(sess browserSession, err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	if isSessionClosed(sess, err) {
		return fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled), true
	}
	if errors.Is(err, browserauth.ErrTransportClosed) {
		return err, true
	}
	return nil, false
}

// pollBrowserTargets polls sess.GetTargets at interval until onTargets returns
// done=true or an error, handling context cancellation, browser closure, and
// CDP transport error classification uniformly across connectors.
func pollBrowserTargets[T any](
	ctx context.Context,
	sess browserSession,
	interval time.Duration,
	onTargets func(targets []browserauth.TargetInfo) (result T, done bool, err error),
) (T, error) {
	var zero T
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-sess.Done():
			return zero, fmt.Errorf("%w: %w", browserauth.ErrBrowserClosed, context.Canceled)
		case <-ticker.C:
		}

		targets, err := sess.GetTargets(ctx)
		if err != nil {
			if fatalErr, fatal := classifyBrowserPollErr(sess, err); fatal {
				return zero, fatalErr
			}
			continue
		}

		res, done, err := onTargets(targets)
		if err != nil {
			return zero, err
		}
		if done {
			return res, nil
		}
	}
}

// pollBrowserSession polls sess at interval until onCookies returns done=true
// or an error, handling context cancellation, browser closure, and CDP
// transport error classification uniformly across cookie-based connectors.
func pollBrowserSession[T any](
	ctx context.Context,
	sess browserSession,
	interval time.Duration,
	checkTargets func(targets []browserauth.TargetInfo) (ready bool, err error),
	onCookies func(targets []browserauth.TargetInfo, cookies []browserauth.Cookie) (result T, done bool, err error),
) (T, error) {
	return pollBrowserTargets(ctx, sess, interval, func(targets []browserauth.TargetInfo) (T, bool, error) {
		var zero T
		ready, err := checkTargets(targets)
		if err != nil {
			return zero, false, err
		}
		if !ready {
			return zero, false, nil
		}

		cookies, err := sess.GetCookies(ctx)
		if err != nil {
			if fatalErr, fatal := classifyBrowserPollErr(sess, err); fatal {
				return zero, false, fatalErr
			}
			return zero, false, nil
		}

		return onCookies(targets, cookies)
	})
}

type validationRetryTracker struct {
	target         string
	displayName    string
	maxRetries     int
	emit           func(state, msg string)
	lastFailedKey  string
	failedAttempts int
}

func (r *validationRetryTracker) handleFailure(ctx context.Context, retryKey string, valErr error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if retryKey == r.lastFailedKey {
		r.failedAttempts++
	} else {
		r.lastFailedKey = retryKey
		r.failedAttempts = 1
	}
	if r.failedAttempts >= r.maxRetries {
		return fmt.Errorf("%s session validation failed: %w", r.target, valErr)
	}
	r.emit(appconnect.StateWaitingForLogin, fmt.Sprintf("Waiting for %s session to settle...", r.displayName))
	return nil
}

type browserValidationPoll[C any, V any] struct {
	Session      browserSession
	Interval     time.Duration
	Target       string
	DisplayName  string
	MaxRetries   int
	Emit         func(state, msg string)
	CheckTargets func(targets []browserauth.TargetInfo) (bool, error)
	Extract      func(cookies []browserauth.Cookie) (candidate C, retryKey string, ok bool)
	Validate     func(ctx context.Context, candidate C) (V, error)
}

type validatedBrowserCandidate[C any, V any] struct {
	candidate C
	validated V
}

// pollBrowserAndValidate runs pollBrowserSession for ephemeral-profile
// connectors that validate candidate sessions while the browser stays open,
// retrying transient validation errors up to MaxRetries per distinct retryKey
// (resetting the counter whenever the harvested cookie set changes).
func pollBrowserAndValidate[C any, V any](
	ctx context.Context,
	cfg browserValidationPoll[C, V],
) (C, V, error) {
	var (
		zeroC   C
		zeroV   V
		retries = validationRetryTracker{
			target:      cfg.Target,
			displayName: cfg.DisplayName,
			maxRetries:  cfg.MaxRetries,
			emit:        cfg.Emit,
		}
	)
	res, err := pollBrowserSession(
		ctx,
		cfg.Session,
		cfg.Interval,
		cfg.CheckTargets,
		func(_ []browserauth.TargetInfo, cookies []browserauth.Cookie) (validatedBrowserCandidate[C, V], bool, error) {
			var zero validatedBrowserCandidate[C, V]
			cand, retryKey, ok := cfg.Extract(cookies)
			if !ok {
				return zero, false, nil
			}
			cfg.Emit(appconnect.StateValidating, fmt.Sprintf("Validating %s session...", cfg.DisplayName))
			val, valErr := cfg.Validate(ctx, cand)
			if valErr != nil {
				if err := retries.handleFailure(ctx, retryKey, valErr); err != nil {
					return zero, false, err
				}
				return zero, false, nil
			}
			return validatedBrowserCandidate[C, V]{candidate: cand, validated: val}, true, nil
		},
	)
	if err != nil {
		return zeroC, zeroV, err
	}
	return res.candidate, res.validated, nil
}

type parsedCurlCookie struct {
	Value      string
	FromHeader bool
}

type parsedCurlHeader struct {
	Name  string
	Value string
}

type parsedCurlCommand struct {
	URL     string
	Cookies []parsedCurlCookie
	Headers []parsedCurlHeader
}

// parseCurlCommand validates and tokenizes a pasted DevTools "Copy as cURL
// (bash)" command, extracting cookies (-b/--cookie and -H 'cookie: ...'),
// non-cookie headers (-H/--header and -A/--user-agent), and request URL while
// rejecting Windows cmd caret syntax and CR/LF header injection.
func parseCurlCommand(raw string) (*parsedCurlCommand, error) {
	if looksLikeWindowsCmdCurl(raw) {
		return nil, errors.New(`detected Windows cmd cURL syntax (^" / ^); in DevTools choose 'Copy as cURL (bash)' or paste the raw Cookie header instead`)
	}
	tokens, err := tokenizeShellCommand(raw)
	if err != nil {
		return nil, fmt.Errorf("parse cURL command: %w", err)
	}

	out := &parsedCurlCommand{}
	addCookieArg := func(arg string) error {
		if strings.ContainsAny(arg, "\r\n") {
			return errors.New("invalid cookie argument in pasted cURL command: contains CR/LF control characters")
		}
		out.Cookies = append(out.Cookies, parsedCurlCookie{Value: arg, FromHeader: false})
		return nil
	}
	addHeaderArg := func(arg string) error {
		if strings.ContainsAny(arg, "\r\n") {
			return errors.New("invalid header in pasted cURL command: contains CR/LF control characters")
		}
		rawName, rawVal, ok := strings.Cut(arg, ":")
		if !ok {
			return nil
		}
		name := strings.ToLower(strings.TrimSpace(rawName))
		val := strings.TrimSpace(rawVal)
		if name == "cookie" {
			out.Cookies = append(out.Cookies, parsedCurlCookie{Value: val, FromHeader: true})
			return nil
		}
		if name != "" && val != "" {
			out.Headers = append(out.Headers, parsedCurlHeader{Name: name, Value: val})
		}
		return nil
	}
	addUserAgent := func(rawVal string) error {
		val := strings.TrimSpace(rawVal)
		if strings.ContainsAny(val, "\r\n") {
			return errors.New("invalid header in pasted cURL command: contains CR/LF control characters")
		}
		if val != "" {
			out.Headers = append(out.Headers, parsedCurlHeader{Name: "user-agent", Value: val})
		}
		return nil
	}

	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-b" || tok == "--cookie":
			if i+1 < len(tokens) {
				i++
				if err := addCookieArg(tokens[i]); err != nil {
					return nil, err
				}
			}
		case strings.HasPrefix(tok, "--cookie="):
			if err := addCookieArg(strings.TrimPrefix(tok, "--cookie=")); err != nil {
				return nil, err
			}
		case tok == "-H" || tok == "--header":
			if i+1 < len(tokens) {
				i++
				if err := addHeaderArg(tokens[i]); err != nil {
					return nil, err
				}
			}
		case strings.HasPrefix(tok, "--header="):
			if err := addHeaderArg(strings.TrimPrefix(tok, "--header=")); err != nil {
				return nil, err
			}
		case tok == "-A" || tok == "--user-agent":
			if i+1 < len(tokens) {
				i++
				if err := addUserAgent(tokens[i]); err != nil {
					return nil, err
				}
			}
		case strings.HasPrefix(tok, "--user-agent="):
			if err := addUserAgent(strings.TrimPrefix(tok, "--user-agent=")); err != nil {
				return nil, err
			}
		case tok == "--url":
			if i+1 < len(tokens) {
				i++
				if out.URL == "" {
					out.URL = strings.TrimSpace(tokens[i])
				}
			}
		case strings.HasPrefix(tok, "--url="):
			if out.URL == "" {
				out.URL = strings.TrimSpace(strings.TrimPrefix(tok, "--url="))
			}
		case isCurlValueFlag(tok):
			if i+1 < len(tokens) {
				i++
			}
		case !strings.HasPrefix(tok, "-") && out.URL == "":
			lower := strings.ToLower(tok)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				out.URL = tok
			}
		}
	}

	return out, nil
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
