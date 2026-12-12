package browserauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

const (
	defaultWindowSize     = "1280,860"
	defaultReadyWait      = 20 * time.Second
	defaultCloseGrace     = 2 * time.Second
	defaultStderrRingSize = 16 * 1024
)

// LaunchOptions configures an isolated Chromium browser session.
type LaunchOptions struct {
	BinaryPath string        // optional explicit path; auto-detected if empty
	StartURL   string        // initial URL opened in the browser window
	ProfileDir string        // required if !Ephemeral; MUST be empty if Ephemeral == true
	Ephemeral  bool          // true => Launch creates 0700 temp profile and owns deletion on Close()
	Headless   bool          // true => pass --headless=new (for legacy amazon -import-browser-profile -headless)
	WindowSize string        // default "1280,860"
	ReadyWait  time.Duration // default 20s waiting for initial Browser.getVersion handshake on pipe
	Logger     *slog.Logger  // optional structured logger
}

// Session represents a running Chromium process attached via --remote-debugging-pipe.
type Session struct {
	cdp            *CDPClient
	version        BrowserVersion
	profileDir     string
	ownsProfileDir bool
	profileGuard   *procguard.Guard
	pid            int
	stderrBuf      *ringBuffer
	done           chan struct{}
	waitErrMu      sync.Mutex
	waitErr        error
	closeGrace     time.Duration
	groupAlive     func() bool
	killGroup      func(sigTerm bool)
	closeOnce      sync.Once
}

// CDP returns the pipe-backed CDP client for this browser session.
func (s *Session) CDP() *CDPClient { return s.cdp }

// Version returns the browser metadata captured during the initial pipe handshake.
func (s *Session) Version() BrowserVersion { return s.version }

// ProfileDir returns the isolated --user-data-dir path used by this session.
func (s *Session) ProfileDir() string { return s.profileDir }

// PID returns the spawned browser leader PID, or 0 if not process-backed.
func (s *Session) PID() int { return s.pid }

// Done is closed when the browser process exits.
func (s *Session) Done() <-chan struct{} { return s.done }

// StderrTail returns the most recent stderr output captured from the browser process.
func (s *Session) StderrTail() string {
	if s.stderrBuf == nil {
		return ""
	}
	return strings.TrimSpace(s.stderrBuf.String())
}

// WaitErr returns the exit error of the browser process after Done is closed.
func (s *Session) WaitErr() error {
	s.waitErrMu.Lock()
	defer s.waitErrMu.Unlock()
	return s.waitErr
}

func (s *Session) setWaitErr(err error) {
	s.waitErrMu.Lock()
	s.waitErr = err
	s.waitErrMu.Unlock()
}

// Close gracefully terminates the browser (CDP Browser.close -> grace wait ->
// OS process-group SIGTERM/SIGKILL), closes debugging pipes, and removes the
// profile directory strictly if Launch created it (ownsProfileDir == true).
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		grace := s.closeGrace
		if grace <= 0 {
			grace = defaultCloseGrace
		}

		if s.cdp != nil && !s.isExited() {
			ctx, cancel := closeBrowserContext(grace)
			_ = s.cdp.CloseBrowser(ctx)
			cancel()
			s.waitForGroupExit(grace)
		}

		if !s.isGroupGone() && s.killGroup != nil {
			s.killGroup(true)
			if !s.waitForGroupExit(min(500*time.Millisecond, grace)) {
				s.killGroup(false)
				s.waitForGroupExit(2 * time.Second)
			}
		}

		if s.cdp != nil {
			if err := s.cdp.Close(); err != nil {
				closeErr = err
			}
		}

		groupGone := s.isGroupGone()
		if !groupGone && closeErr == nil {
			closeErr = fmt.Errorf("browser process group %d did not exit cleanly", s.pid)
		}

		if s.ownsProfileDir && s.profileDir != "" && groupGone {
			if err := os.RemoveAll(s.profileDir); err != nil && closeErr == nil {
				closeErr = err
			}
		}

		if s.profileGuard != nil && groupGone {
			s.profileGuard.Release()
		}
	})
	return closeErr
}

func (s *Session) isGroupGone() bool {
	if !s.isExited() {
		return false
	}
	if s.groupAlive != nil && s.groupAlive() {
		return false
	}
	return true
}

func (s *Session) waitForGroupExit(timeout time.Duration) bool {
	if s.isGroupGone() {
		return true
	}
	deadline := time.Now().Add(timeout)
	if !s.isExited() {
		if !s.waitForExit(timeout) {
			return false
		}
	}
	if s.groupAlive == nil || !s.groupAlive() {
		return true
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		<-ticker.C
		if !s.groupAlive() {
			return true
		}
	}
	return !s.groupAlive()
}

func (s *Session) isExited() bool {
	if s.done == nil {
		return true
	}
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Session) waitForExit(timeout time.Duration) bool {
	if s.done == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return true
	case <-timer.C:
		return false
	}
}

func validateAndPrepareProfile(opts LaunchOptions) (profileDir string, owns bool, profileGuard *procguard.Guard, err error) {
	trimmedDir := strings.TrimSpace(opts.ProfileDir)
	if opts.Ephemeral {
		if trimmedDir != "" {
			return "", false, nil, errors.New("ProfileDir must be empty when Ephemeral is true")
		}
		dir, mkErr := os.MkdirTemp("", "itemize-browser-*")
		if mkErr != nil {
			return "", false, nil, fmt.Errorf("create ephemeral browser profile: %w", mkErr)
		}
		// #nosec G302 -- browser profile contains sensitive session cookies; 0700 is intentional.
		if chErr := os.Chmod(dir, 0o700); chErr != nil {
			_ = os.RemoveAll(dir)
			return "", false, nil, fmt.Errorf("secure ephemeral browser profile: %w", chErr)
		}
		return dir, true, nil, nil
	}

	if trimmedDir == "" {
		return "", false, nil, errors.New("ProfileDir is required when Ephemeral is false")
	}
	cleanDir := filepath.Clean(trimmedDir)
	if mkErr := credentials.MkdirAllDurable(cleanDir, 0o700); mkErr != nil {
		return "", false, nil, fmt.Errorf("create browser profile directory %q: %w", cleanDir, mkErr)
	}
	// Hold an exclusive cross-process lease at a literal lock path inside the
	// persistent profile before inspecting or cleaning Chromium's Singleton*
	// markers so concurrent itemize launches can never unlink another active
	// browser's live lock (including paths containing '?' or '#').
	guard, lockErr := procguard.TryAcquireLiteral(filepath.Join(cleanDir, ".itemize-profile.lock"), "browser profile")
	if lockErr != nil {
		return "", false, nil, fmt.Errorf("lock browser profile %q: %w", cleanDir, lockErr)
	}
	if cleanErr := CleanStaleChromiumSingletons(cleanDir); cleanErr != nil {
		guard.Release()
		return "", false, nil, cleanErr
	}
	return cleanDir, false, guard, nil
}

func buildChromeArgs(profileDir string, opts LaunchOptions) ([]string, error) {
	windowSize := strings.TrimSpace(opts.WindowSize)
	if windowSize == "" {
		windowSize = defaultWindowSize
	}
	args := []string{
		"--user-data-dir=" + profileDir,
		"--remote-debugging-pipe",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--window-size=" + windowSize,
	}
	if opts.Headless {
		args = append(args, "--headless=new")
	}
	if startURL := strings.TrimSpace(opts.StartURL); startURL != "" {
		if strings.HasPrefix(startURL, "-") {
			return nil, fmt.Errorf("invalid start URL %q", startURL)
		}
		args = append(args, startURL)
	}
	return args, nil
}

// ringBuffer is a thread-safe bounded io.Writer that retains the most recent
// maxBytes written to it, preventing stderr pipe stalls on long browser runs.
type ringBuffer struct {
	mu       sync.Mutex
	maxBytes int
	buf      []byte
	written  int64
}

func newRingBuffer(maxBytes int) *ringBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultStderrRingSize
	}
	return &ringBuffer{maxBytes: maxBytes}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(p)
	r.written += int64(n)
	if n >= r.maxBytes {
		r.buf = append(r.buf[:0], p[n-r.maxBytes:]...)
		return n, nil
	}
	r.buf = append(r.buf, p...)
	if overflow := len(r.buf) - r.maxBytes; overflow > 0 {
		copy(r.buf, r.buf[overflow:])
		r.buf = r.buf[:r.maxBytes]
	}
	return n, nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

func closeBrowserContext(grace time.Duration) (context.Context, context.CancelFunc) {
	timeout := min(time.Second, grace)
	if timeout <= 0 {
		timeout = time.Second
	}
	return context.WithTimeout(context.Background(), timeout)
}
