package browserauth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeNULJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, 0x00)
	_, err = w.Write(b)
	return err
}

func TestCDPClient_PipeFramingLargePayloadsMultiplexAndOverflow(t *testing.T) {
	// Pair 1: client writes -> peer reads.
	peerRead, clientWrite, err := os.Pipe()
	require.NoError(t, err)
	// Pair 2: peer writes -> client reads.
	clientRead, peerWrite, err := os.Pipe()
	require.NoError(t, err)

	client := NewCDPClient(clientRead, clientWrite)
	t.Cleanup(func() {
		_ = client.Close()
		_ = peerRead.Close()
		_ = peerWrite.Close()
	})

	var (
		mu      sync.Mutex
		methods []string
	)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		br := bufio.NewReaderSize(peerRead, 64*1024)
		for {
			frame, rErr := readNullFrame(br, maxCDPMessageBytes)
			if rErr != nil {
				return
			}
			var req cdpRequest
			if err := json.Unmarshal(frame, &req); err != nil {
				continue
			}
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()

			switch req.Method {
			case "Browser.getVersion":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"product":   "Chrome/152.0.0.0",
						"userAgent": "Mozilla/5.0 Chrome/152.0.0.0",
					},
				})
			case "Target.getTargets":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "T1", "type": "page", "url": "https://app.monarch.com/dashboard", "title": "Monarch"},
						},
					},
				})
			case "Storage.getCookies":
				// >64 KiB payload to verify multi-chunk NUL frame reassembly.
				bigVal := strings.Repeat("x", 96*1024)
				_ = writeNULJSON(peerWrite, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"cookies": []map[string]any{
							{"name": "session_id", "value": bigVal, "domain": ".api.monarch.com", "httpOnly": true, "secure": true},
						},
					},
				})
			case "Target.attachToTarget":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "SID-42"},
				})
			case "Custom.echoSession":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"echoSession": req.SessionID},
				})
			case "Custom.overflowAndReply":
				// Flood unsolicited CDP events before replying to the Call.
				for i := 0; i < 500; i++ {
					_ = writeNULJSON(peerWrite, map[string]any{
						"method": "Network.requestWillBeSent",
						"params": map[string]any{"seq": i},
					})
				}
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"ok": true},
				})
			case "Custom.fail":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":    req.ID,
					"error": map[string]any{"code": -32601, "message": "method not found"},
				})
			case "Browser.close":
				_ = writeNULJSON(peerWrite, map[string]any{"id": req.ID, "result": map[string]any{}})
				return
			}
		}
	}()

	ctx := t.Context()

	ver, err := client.BrowserVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Chrome/152.0.0.0", ver.Product)

	// Multiplexed concurrent Calls (including >64 KiB cookie payload & CallSession).
	var wg sync.WaitGroup
	var (
		gotTargets []TargetInfo
		gotCookies []Cookie
		gotSID     string
		gotEcho    struct {
			EchoSession string `json:"echoSession"`
		}
		err1, err2, err3 error
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		gotTargets, err1 = client.GetTargets(ctx)
	}()
	go func() {
		defer wg.Done()
		gotCookies, err2 = client.GetCookies(ctx)
	}()
	go func() {
		defer wg.Done()
		gotSID, err3 = client.AttachToTarget(ctx, "T1", true)
		if err3 == nil {
			err3 = client.CallSession(ctx, gotSID, "Custom.echoSession", nil, &gotEcho)
		}
	}()
	wg.Wait()
	require.NoError(t, err1)
	require.NoError(t, err2)
	require.NoError(t, err3)
	require.Len(t, gotTargets, 1)
	assert.Equal(t, "https://app.monarch.com/dashboard", gotTargets[0].URL)
	require.Len(t, gotCookies, 1)
	assert.Len(t, gotCookies[0].Value, 96*1024)
	assert.Equal(t, "SID-42", gotEcho.EchoSession)

	// Flood of unsolicited CDP events MUST NOT deadlock or disrupt pending Call.
	var overflowResp struct {
		OK bool `json:"ok"`
	}
	overflowCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, client.Call(overflowCtx, "Custom.overflowAndReply", nil, &overflowResp))
	assert.True(t, overflowResp.OK)

	// CDP error returns typed *CDPError.
	err = client.Call(ctx, "Custom.fail", nil, nil)
	var cdpErr *CDPError
	require.ErrorAs(t, err, &cdpErr)
	assert.Equal(t, -32601, cdpErr.Code)
	assert.Contains(t, cdpErr.Error(), "method not found")
	assert.Contains(t, (&CDPError{Code: -32000, Message: "boom", Data: "extra"}).Error(), "extra")

	// Large unsolicited event frame is silently discarded without blocking Call responses.
	require.NoError(t, writeNULJSON(peerWrite, map[string]any{
		"method": "Network.dataReceived",
		"params": map[string]string{"blob": strings.Repeat("Z", 65*1024)},
	}))
	verAfter, err := client.BrowserVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Chrome/152.0.0.0", verAfter.Product)

	require.NoError(t, client.CloseBrowser(ctx))
	<-peerDone
	require.NoError(t, client.Close())
	<-client.Done()
	assert.ErrorIs(t, client.Call(ctx, "Browser.getVersion", nil, nil), ErrBrowserClosed)

	// Verify Runtime.enable was never called.
	mu.Lock()
	defer mu.Unlock()
	for _, m := range methods {
		assert.NotEqual(t, "Runtime.enable", m)
	}
}

func TestCDPClient_CallRespectsContextCancellation(t *testing.T) {
	peerRead, clientWrite, err := os.Pipe()
	require.NoError(t, err)
	clientRead, peerWrite, err := os.Pipe()
	require.NoError(t, err)

	client := NewCDPClient(clientRead, clientWrite)
	t.Cleanup(func() {
		_ = client.Close()
		_ = peerRead.Close()
		_ = peerWrite.Close()
	})

	callCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err = client.Call(callCtx, "Browser.getVersion", nil, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCDPClient_FrameCapEnforced(t *testing.T) {
	peerRead, clientWrite, err := os.Pipe()
	require.NoError(t, err)
	clientRead, peerWrite, err := os.Pipe()
	require.NoError(t, err)

	// Use a small 1 KiB limit to verify the exact maxBytes cap without allocating 64 MiB in CI.
	client := newCDPClientWithLimit(clientRead, clientWrite, 1024)
	t.Cleanup(func() {
		_ = client.Close()
		_ = peerRead.Close()
		_ = peerWrite.Close()
	})

	go func() {
		br := bufio.NewReader(peerRead)
		frame, rErr := readNullFrame(br, maxCDPMessageBytes)
		if rErr != nil {
			return
		}
		var req cdpRequest
		_ = json.Unmarshal(frame, &req)
		oversized := append(bytes.Repeat([]byte("a"), 2048), 0x00)
		_, _ = peerWrite.Write(oversized)
	}()

	err = client.Call(t.Context(), "Browser.getVersion", nil, nil)
	require.ErrorIs(t, err, ErrFrameTooLarge)
	require.ErrorIs(t, err, ErrTransportClosed)
}

func TestCDPClient_GetCookiesFallbackWithoutRuntimeEnable(t *testing.T) {
	peerRead, clientWrite, err := os.Pipe()
	require.NoError(t, err)
	clientRead, peerWrite, err := os.Pipe()
	require.NoError(t, err)

	client := NewCDPClient(clientRead, clientWrite)
	t.Cleanup(func() {
		_ = client.Close()
		_ = peerRead.Close()
		_ = peerWrite.Close()
	})

	var methods []string
	var mu sync.Mutex
	go func() {
		br := bufio.NewReader(peerRead)
		for {
			frame, rErr := readNullFrame(br, maxCDPMessageBytes)
			if rErr != nil {
				return
			}
			var req cdpRequest
			_ = json.Unmarshal(frame, &req)
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()
			switch req.Method {
			case "Storage.getCookies":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":    req.ID,
					"error": map[string]any{"code": -32601, "message": "Storage.getCookies not supported"},
				})
			case "Target.getTargets":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{{"targetId": "P1", "type": "page", "url": "https://www.amazon.com"}},
					},
				})
			case "Target.attachToTarget":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "S-1"},
				})
			case "Network.getAllCookies":
				_ = writeNULJSON(peerWrite, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"cookies": []map[string]any{{"name": "session-id", "value": "amz-123", "domain": ".amazon.com"}},
					},
				})
			case "Target.detachFromTarget":
				_ = writeNULJSON(peerWrite, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}()

	cookies, err := client.GetCookies(t.Context())
	require.NoError(t, err)
	require.Len(t, cookies, 1)
	assert.Equal(t, "session-id", cookies[0].Name)

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, methods, "Network.getAllCookies")
	assert.Contains(t, methods, "Target.detachFromTarget")
	assert.NotContains(t, methods, "Runtime.enable")
}

func TestFindChromium_DiscoveryOrderAndExplicitValidation(t *testing.T) {
	noExec := func(string) bool { return false }
	noLook := func(string) (string, error) { return "", errors.New("not found") }

	t.Run("macOS prefers Google Chrome before Brave and Arc", func(t *testing.T) {
		wantChrome := filepath.Join("/Applications", "Google Chrome.app/Contents/MacOS/Google Chrome")
		wantBrave := filepath.Join("/Applications", "Brave Browser.app/Contents/MacOS/Brave Browser")
		got, err := findChromiumWith("darwin", "", "/Users/test", func(p string) bool {
			return p == wantBrave || p == wantChrome
		}, noLook)
		require.NoError(t, err)
		assert.Equal(t, wantChrome, got)
	})

	t.Run("macOS falls back to ~/Applications", func(t *testing.T) {
		wantArc := filepath.Join("/Users/test", "Applications", "Arc.app/Contents/MacOS/Arc")
		got, err := findChromiumWith("darwin", "", "/Users/test", func(p string) bool {
			return p == wantArc
		}, noLook)
		require.NoError(t, err)
		assert.Equal(t, wantArc, got)
	})

	t.Run("linux checks PATH in priority order including Vivaldi", func(t *testing.T) {
		got, err := findChromiumWith("linux", "", "/home/test", noExec, func(name string) (string, error) {
			switch name {
			case "chromium":
				return "/usr/bin/chromium", nil
			case "vivaldi":
				return "/usr/bin/vivaldi", nil
			default:
				return "", errors.New("not found")
			}
		})
		require.NoError(t, err)
		assert.Equal(t, "/usr/bin/chromium", got, "chromium must take precedence over vivaldi when both are installed")

		gotVivaldi, err := findChromiumWith("linux", "", "/home/test", noExec, func(name string) (string, error) {
			if name == "vivaldi" {
				return "/usr/bin/vivaldi", nil
			}
			return "", errors.New("not found")
		})
		require.NoError(t, err)
		assert.Equal(t, "/usr/bin/vivaldi", gotVivaldi)
	})

	t.Run("windows returns ErrBrowserUnsupported", func(t *testing.T) {
		_, err := findChromiumWith("windows", "", "", noExec, noLook)
		assert.ErrorIs(t, err, ErrBrowserUnsupported)
	})

	t.Run("explicit bare binary resolves strictly via PATH and never CWD", func(t *testing.T) {
		isExecCalled := false
		got, err := findChromiumWith("linux", "google-chrome", "/home/test", func(string) bool {
			isExecCalled = true
			return true
		}, func(name string) (string, error) {
			if name == "google-chrome" {
				return "/usr/bin/google-chrome", nil
			}
			return "", errors.New("not found")
		})
		require.NoError(t, err)
		assert.Equal(t, "/usr/bin/google-chrome", got)
		assert.False(t, isExecCalled, "bare binary names must not probe CWD")

		_, err = findChromiumWith("linux", "google-chrome", "/home/test", func(string) bool {
			return true
		}, noLook)
		assert.ErrorIs(t, err, ErrBrowserNotFound)
	})

	t.Run("explicit missing path returns ErrBrowserNotFound", func(t *testing.T) {
		_, err := findChromiumWith("darwin", "/no/such/chrome", "", noExec, noLook)
		assert.ErrorIs(t, err, ErrBrowserNotFound)
	})

	t.Run("none installed returns ErrBrowserNotFound", func(t *testing.T) {
		_, err := findChromiumWith("linux", "", "", noExec, noLook)
		assert.ErrorIs(t, err, ErrBrowserNotFound)
	})
}

func TestBuildChromeArgs_SecurityAndAntiBotInvariants(t *testing.T) {
	args, err := buildChromeArgs("/tmp/profile", LaunchOptions{
		StartURL: "https://app.monarch.com",
		Headless: true,
	})
	require.NoError(t, err)

	joined := strings.Join(args, " ")
	assert.Contains(t, joined, "--user-data-dir=/tmp/profile")
	assert.Contains(t, joined, "--remote-debugging-pipe")
	assert.Contains(t, joined, "--disable-blink-features=AutomationControlled")
	assert.Contains(t, joined, "--headless=new")
	assert.Contains(t, joined, "https://app.monarch.com")
	assert.NotContains(t, joined, "--remote-debugging-port")
	assert.NotContains(t, joined, "--enable-automation")
	assert.NotContains(t, joined, "--remote-allow-origins")

	_, err = buildChromeArgs("/tmp/profile", LaunchOptions{StartURL: "--bad-flag"})
	require.Error(t, err)
}

func TestCDPClient_WriteCancellationOnStalledPipeClosesTransport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("OS pipe write-deadline cancellation test skipped on windows")
	}
	peerRead, clientWrite, err := os.Pipe()
	require.NoError(t, err)
	clientRead, peerWrite, err := os.Pipe()
	require.NoError(t, err)

	client := NewCDPClient(clientRead, clientWrite)
	t.Cleanup(func() {
		_ = client.Close()
		_ = peerRead.Close()
		_ = peerWrite.Close()
	})

	// Payload larger than OS pipe buffer capacity (256 KiB) with nobody reading peerRead.
	largeParams := map[string]string{"blob": strings.Repeat("A", 512*1024)}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()
	err = client.Call(ctx, "Test.largeWrite", largeParams, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 2*time.Second)

	// After a cancelled/partial write, the transport must be closed so subsequent
	// calls (including Session.Close -> Browser.close) fail immediately instead of
	// deadlocking or splicing onto a partial frame.
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer closeCancel()
	err = client.CloseBrowser(closeCtx)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBrowserClosed)
}

func TestSession_CloseVerifiesProcessGroupShutdownBeforeDeletingOwnedProfile(t *testing.T) {
	t.Run("kills lingering group after leader exit and removes owned profile once group exits", func(t *testing.T) {
		dir := t.TempDir()
		done := make(chan struct{})
		close(done) // leader already exited, child still in group

		groupStillAlive := true
		termSent := false
		sess := &Session{
			profileDir:     dir,
			ownsProfileDir: true,
			pid:            4242,
			done:           done,
			closeGrace:     40 * time.Millisecond,
			groupAlive: func() bool {
				return groupStillAlive
			},
			killGroup: func(sigTerm bool) {
				if sigTerm {
					termSent = true
					groupStillAlive = false
				}
			},
		}

		require.NoError(t, sess.Close())
		assert.True(t, termSent, "expected SIGTERM to lingering process group")
		_, statErr := os.Stat(dir)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("preserves owned profile and returns error when group refuses to exit", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "in-use")
		require.NoError(t, os.WriteFile(marker, []byte("x"), 0o600))
		done := make(chan struct{})
		close(done)

		killSent := false
		sess := &Session{
			profileDir:     dir,
			ownsProfileDir: true,
			pid:            4243,
			done:           done,
			closeGrace:     20 * time.Millisecond,
			groupAlive:     func() bool { return true },
			killGroup: func(sigTerm bool) {
				if !sigTerm {
					killSent = true
				}
			},
		}

		// Override the final wait by keeping test fast: waitForGroupExit takes 2s on SIGKILL path.
		err := sess.Close()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not exit cleanly")
		assert.True(t, killSent, "expected SIGKILL escalation")
		assert.FileExists(t, marker, "owned profile must not be deleted while process group is still alive")
	})

	t.Run("reports unconfirmed group exit on persistent profile without deleting caller profile", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "keep")
		require.NoError(t, os.WriteFile(marker, []byte("x"), 0o600))
		done := make(chan struct{})
		close(done)

		sess := &Session{
			profileDir:     dir,
			ownsProfileDir: false,
			pid:            4244,
			done:           done,
			closeGrace:     20 * time.Millisecond,
			groupAlive:     func() bool { return true },
			killGroup:      func(bool) {},
		}
		err := sess.Close()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not exit cleanly")
		assert.FileExists(t, marker)
	})
}

func TestCleanStaleChromiumSingletons_PortableNoOp(t *testing.T) {
	require.NoError(t, CleanStaleChromiumSingletons(t.TempDir()))
}

const helperMockChromeEnv = "ITEMIZE_TEST_MOCK_CHROME_MODE"

// TestHelperMockChromiumProcess acts as a fake Chromium binary speaking CDP
// over FD 3/4 when ITEMIZE_TEST_MOCK_CHROME_MODE is set.
func TestHelperMockChromiumProcess(t *testing.T) {
	mode := os.Getenv(helperMockChromeEnv)
	if mode == "" {
		return
	}

	switch mode {
	case "early-exit":
		_, _ = fmt.Fprintln(os.Stderr, "simulated chrome startup crash")
		os.Exit(2)
	case "hang-handshake":
		_, _ = fmt.Fprintln(os.Stderr, "stalled before pipe ready")
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "stderr-flood", "normal", "ignore-close":
		// Verify FD 3 (in) and FD 4 (out) are wired and no forbidden flags are passed.
		for _, arg := range os.Args {
			if strings.HasPrefix(arg, "--remote-debugging-port") ||
				arg == "--enable-automation" ||
				strings.HasPrefix(arg, "--remote-allow-origins") {
				_, _ = fmt.Fprintf(os.Stderr, "forbidden flag passed: %s\n", arg)
				os.Exit(3)
			}
		}
		if mode == "stderr-flood" {
			// Write >256 KiB to stderr (exceeding 64 KiB pipe buffers) to verify non-blocking drain.
			chunk := strings.Repeat("E", 4096) + "\n"
			for i := 0; i < 70; i++ {
				_, _ = os.Stderr.WriteString(chunk)
			}
			_, _ = os.Stderr.WriteString("STDERR_TAIL_SENTINEL\n")
		}

		in := os.NewFile(3, "cdp-in")
		out := os.NewFile(4, "cdp-out")
		br := bufio.NewReader(in)
		for {
			frame, err := readNullFrame(br, maxCDPMessageBytes)
			if err != nil {
				os.Exit(0)
			}
			var req cdpRequest
			if err := json.Unmarshal(frame, &req); err != nil {
				continue
			}
			switch req.Method {
			case "Browser.getVersion":
				_ = writeNULJSON(out, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"product":   "Chrome/152.0.6778.0",
						"userAgent": "Mozilla/5.0 Chrome/152.0.6778.0 Safari/537.36",
					},
				})
			case "Target.getTargets":
				_ = writeNULJSON(out, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "T-launch", "type": "page", "url": "https://app.monarch.com/dashboard"},
						},
					},
				})
			case "Browser.close":
				_ = writeNULJSON(out, map[string]any{"id": req.ID, "result": map[string]any{}})
				if mode == "ignore-close" {
					// Stay alive until process-group SIGTERM/SIGKILL arrives.
					time.Sleep(10 * time.Second)
				}
				os.Exit(0)
			}
		}
	}
}

func makeMockChromeWrapper(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	script := filepath.Join(t.TempDir(), "mock-chrome.sh")
	body := fmt.Sprintf("#!/bin/sh\nexport %s=%s\nexec %q -test.run=^TestHelperMockChromiumProcess$ -- \"$@\"\n",
		helperMockChromeEnv, mode, exe)
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))
	return script
}

func TestLaunch_PipeHandshakeStderrSaturationOwnsProfileAndTeardown(t *testing.T) {
	if runtime.GOOS == "windows" {
		_, err := Launch(t.Context(), LaunchOptions{Ephemeral: true})
		assert.ErrorIs(t, err, ErrBrowserUnsupported)
		return
	}

	t.Run("rejects Ephemeral with non-empty ProfileDir (ownsProfileDir guard)", func(t *testing.T) {
		callerDir := t.TempDir()
		marker := filepath.Join(callerDir, "keep-me")
		require.NoError(t, os.WriteFile(marker, []byte("precious"), 0o600))

		_, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "normal"),
			Ephemeral:  true,
			ProfileDir: callerDir,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ProfileDir must be empty")
		assert.FileExists(t, marker)
	})

	t.Run("ephemeral session creates 0700 dir, drains >256KiB stderr, and removes owned dir on Close", func(t *testing.T) {
		sess, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "stderr-flood"),
			StartURL:   "https://app.monarch.com",
			Ephemeral:  true,
			ReadyWait:  15 * time.Second,
			Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		require.NoError(t, err)
		assert.Equal(t, "Chrome/152.0.6778.0", sess.Version().Product)
		assert.Greater(t, sess.PID(), 0)
		// Wait briefly for the async stderr drain goroutine to copy the final sentinel while Chrome is still alive.
		assert.Eventually(t, func() bool {
			return strings.Contains(sess.StderrTail(), "STDERR_TAIL_SENTINEL")
		}, 2*time.Second, 10*time.Millisecond)
		assert.LessOrEqual(t, len(sess.StderrTail()), defaultStderrRingSize)

		targets, tErr := sess.CDP().GetTargets(t.Context())
		require.NoError(t, tErr)
		require.Len(t, targets, 1)
		assert.Equal(t, "https://app.monarch.com/dashboard", targets[0].URL)

		profileDir := sess.ProfileDir()
		info, statErr := os.Stat(profileDir)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

		require.NoError(t, sess.Close())
		// Close is idempotent.
		require.NoError(t, sess.Close())
		_, statErr = os.Stat(profileDir)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("rejects persistent launch with empty ProfileDir and handles ReadyWait timeout cleanly", func(t *testing.T) {
		_, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "normal"),
			Ephemeral:  false,
			ProfileDir: "",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ProfileDir is required")

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = Launch(canceledCtx, LaunchOptions{Ephemeral: true})
		require.ErrorIs(t, err, context.Canceled)

		_, err = Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "hang-handshake"),
			Ephemeral:  true,
			ReadyWait:  150 * time.Millisecond,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pipe handshake failed")
	})

	t.Run("persistent session preserves caller ProfileDir on Close and falls back to process-group kill", func(t *testing.T) {
		profileDir := filepath.Join(t.TempDir(), "persistent-amazon")
		require.NoError(t, os.MkdirAll(profileDir, 0o700))
		marker := filepath.Join(profileDir, "Preferences")
		require.NoError(t, os.WriteFile(marker, []byte("{}"), 0o600))

		sess, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "ignore-close"),
			StartURL:   "https://www.amazon.com/gp/css/order-history",
			ProfileDir: profileDir,
			Ephemeral:  false,
			ReadyWait:  15 * time.Second,
		})
		require.NoError(t, err)
		sess.closeGrace = 100 * time.Millisecond

		require.NoError(t, sess.Close())
		select {
		case <-sess.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("expected process to exit after process-group termination")
		}
		assert.FileExists(t, marker, "persistent ProfileDir must never be deleted on Close")
	})

	t.Run("concurrent persistent launch on same ProfileDir fails cleanly with procguard.ErrLocked", func(t *testing.T) {
		// Include '?' in directory name to verify literal path locking (not SQLite URI query parsing).
		profileDir := filepath.Join(t.TempDir(), "Chrome?work")
		sess, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "normal"),
			ProfileDir: profileDir,
			Ephemeral:  false,
			ReadyWait:  15 * time.Second,
		})
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(profileDir, ".itemize-profile.lock"))

		_, err2 := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "normal"),
			ProfileDir: profileDir,
			Ephemeral:  false,
			ReadyWait:  5 * time.Second,
		})
		require.ErrorIs(t, err2, procguard.ErrLocked)

		require.NoError(t, sess.Close())
		// After Close releases the profile lease, a subsequent launch succeeds.
		sess3, err3 := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "normal"),
			ProfileDir: profileDir,
			Ephemeral:  false,
			ReadyWait:  15 * time.Second,
		})
		require.NoError(t, err3)
		require.NoError(t, sess3.Close())
	})

	t.Run("early exit fails immediately during ReadyWait with stderr context", func(t *testing.T) {
		started := time.Now()
		_, err := Launch(t.Context(), LaunchOptions{
			BinaryPath: makeMockChromeWrapper(t, "early-exit"),
			Ephemeral:  true,
			ReadyWait:  30 * time.Second,
		})
		require.ErrorIs(t, err, ErrBrowserClosed)
		assert.Contains(t, err.Error(), "exit=exit status 2")
		assert.Contains(t, err.Error(), "simulated chrome startup crash")
		assert.Less(t, time.Since(started), 15*time.Second)
	})
}

func TestExpandUserPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	empty, err := ExpandUserPath("")
	require.NoError(t, err)
	assert.Empty(t, empty)

	expanded, err := ExpandUserPath("~/sub/chrome")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "sub", "chrome"), expanded)

	absInput := filepath.Join(home, "direct", "bin")
	absOut, err := ExpandUserPath(absInput)
	require.NoError(t, err)
	assert.Equal(t, absInput, absOut)
}

func TestCDPClient_GetDOMStorageItems(t *testing.T) {
	t.Run("attaches flattened, reads entries without Runtime or Network, and always detaches", func(t *testing.T) {
		peerRead, clientWrite, err := os.Pipe()
		require.NoError(t, err)
		clientRead, peerWrite, err := os.Pipe()
		require.NoError(t, err)

		client := NewCDPClient(clientRead, clientWrite)
		t.Cleanup(func() {
			_ = client.Close()
			_ = peerRead.Close()
			_ = peerWrite.Close()
		})

		type recordedCall struct {
			Method    string
			SessionID string
			Params    json.RawMessage
		}
		var (
			mu       sync.Mutex
			recorded []recordedCall
			failRead bool
		)

		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			br := bufio.NewReaderSize(peerRead, 64*1024)
			for {
				frame, rErr := readNullFrame(br, maxCDPMessageBytes)
				if rErr != nil {
					return
				}
				var req struct {
					ID        int64           `json:"id"`
					Method    string          `json:"method"`
					SessionID string          `json:"sessionId"`
					Params    json.RawMessage `json:"params"`
				}
				if json.Unmarshal(frame, &req) != nil {
					continue
				}
				mu.Lock()
				recorded = append(recorded, recordedCall{
					Method:    req.Method,
					SessionID: req.SessionID,
					Params:    req.Params,
				})
				shouldFail := failRead
				mu.Unlock()

				switch req.Method {
				case "Target.attachToTarget":
					_ = writeNULJSON(peerWrite, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"sessionId": "SID-DOM-1"},
					})
				case "DOMStorage.enable", "Target.detachFromTarget":
					_ = writeNULJSON(peerWrite, map[string]any{
						"id":     req.ID,
						"result": map[string]any{},
					})
				case "DOMStorage.getDOMStorageItems":
					if shouldFail {
						_ = writeNULJSON(peerWrite, map[string]any{
							"id":    req.ID,
							"error": map[string]any{"code": -32000, "message": "storage unavailable"},
						})
						continue
					}
					_ = writeNULJSON(peerWrite, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"entries": [][]string{
								{"k1", "v1"},
								{"malformed"},
								{"k2", "v2"},
							},
						},
					})
				}
			}
		}()

		entries, err := client.GetDOMStorageItems(t.Context(), "TARGET-1", "https://www.costco.com", true)
		require.NoError(t, err)
		assert.Equal(t, []DOMStorageEntry{
			{Key: "k1", Value: "v1"},
			{Key: "k2", Value: "v2"},
		}, entries)

		mu.Lock()
		firstRun := append([]recordedCall(nil), recorded...)
		recorded = nil
		failRead = true
		mu.Unlock()

		require.Len(t, firstRun, 4)
		assert.Equal(t, "Target.attachToTarget", firstRun[0].Method)
		assert.Contains(t, string(firstRun[0].Params), `"targetId":"TARGET-1"`)
		assert.Contains(t, string(firstRun[0].Params), `"flatten":true`)
		assert.Equal(t, "DOMStorage.enable", firstRun[1].Method)
		assert.Equal(t, "SID-DOM-1", firstRun[1].SessionID)
		assert.Equal(t, "DOMStorage.getDOMStorageItems", firstRun[2].Method)
		assert.Equal(t, "SID-DOM-1", firstRun[2].SessionID)
		assert.Contains(t, string(firstRun[2].Params), `"securityOrigin":"https://www.costco.com"`)
		assert.Contains(t, string(firstRun[2].Params), `"isLocalStorage":true`)
		assert.Equal(t, "Target.detachFromTarget", firstRun[3].Method)
		assert.Empty(t, firstRun[3].SessionID)
		assert.Contains(t, string(firstRun[3].Params), `"sessionId":"SID-DOM-1"`)

		// Even when DOMStorage.getDOMStorageItems fails, Target.detachFromTarget runs.
		_, err = client.GetDOMStorageItems(t.Context(), "TARGET-1", "https://www.costco.com", false)
		var cdpErr *CDPError
		require.ErrorAs(t, err, &cdpErr)
		assert.Equal(t, -32000, cdpErr.Code)

		mu.Lock()
		secondRun := append([]recordedCall(nil), recorded...)
		mu.Unlock()
		require.Len(t, secondRun, 4)
		assert.Contains(t, string(secondRun[0].Params), `"targetId":"TARGET-1"`)
		assert.Contains(t, string(secondRun[0].Params), `"flatten":true`)
		assert.Contains(t, string(secondRun[2].Params), `"isLocalStorage":false`)
		assert.Equal(t, "Target.detachFromTarget", secondRun[3].Method)
		assert.Contains(t, string(secondRun[3].Params), `"sessionId":"SID-DOM-1"`)

		_ = client.Close()
		_ = peerWrite.Close()
		<-peerDone
	})

	t.Run("validates required targetID and securityOrigin", func(t *testing.T) {
		client := &CDPClient{}
		_, err := client.GetDOMStorageItems(t.Context(), "", "https://www.costco.com", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "targetID")

		_, err = client.GetDOMStorageItems(t.Context(), "T1", "", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "securityOrigin")
	})

	t.Run("detaches if caller cancels during attach and surfaces live detach errors", func(t *testing.T) {
		peerRead, clientWrite, err := os.Pipe()
		require.NoError(t, err)
		clientRead, peerWrite, err := os.Pipe()
		require.NoError(t, err)

		client := NewCDPClient(clientRead, clientWrite)
		t.Cleanup(func() {
			_ = client.Close()
			_ = peerRead.Close()
			_ = peerWrite.Close()
		})

		attachArrived := make(chan struct{})
		releaseAttach := make(chan struct{})
		var (
			mu            sync.Mutex
			methods       []string
			detachErr     map[string]any
			closeOnDetach bool
			blockAttach   = true
		)
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			br := bufio.NewReaderSize(peerRead, 64*1024)
			for {
				frame, rErr := readNullFrame(br, maxCDPMessageBytes)
				if rErr != nil {
					return
				}
				var req struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				if json.Unmarshal(frame, &req) != nil {
					continue
				}
				mu.Lock()
				methods = append(methods, req.Method)
				curBlock := blockAttach
				curDetachErr := detachErr
				curCloseDetach := closeOnDetach
				mu.Unlock()

				switch req.Method {
				case "Target.attachToTarget":
					if curBlock {
						close(attachArrived)
						<-releaseAttach
					}
					_ = writeNULJSON(peerWrite, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"sessionId": "SID-CANCEL"},
					})
				case "DOMStorage.enable":
					_ = writeNULJSON(peerWrite, map[string]any{"id": req.ID, "result": map[string]any{}})
				case "DOMStorage.getDOMStorageItems":
					_ = writeNULJSON(peerWrite, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"entries": [][]string{{"k", "v"}}},
					})
				case "Target.detachFromTarget":
					if curCloseDetach {
						_ = peerWrite.Close()
						return
					}
					if curDetachErr != nil {
						_ = writeNULJSON(peerWrite, map[string]any{
							"id":    req.ID,
							"error": curDetachErr,
						})
						continue
					}
					_ = writeNULJSON(peerWrite, map[string]any{"id": req.ID, "result": map[string]any{}})
				}
			}
		}()

		// 1. Cancel caller while Target.attachToTarget is in flight -> must still detach and skip DOMStorage.enable.
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseAttach) }) }
		t.Cleanup(release)

		cancelCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, callErr := client.GetDOMStorageItems(cancelCtx, "T-CANCEL", "https://www.costco.com", true)
			errCh <- callErr
		}()
		select {
		case <-attachArrived:
		case earlyErr := <-errCh:
			t.Fatalf("GetDOMStorageItems returned before Target.attachToTarget arrived: %v", earlyErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Target.attachToTarget")
		}
		cancel()
		release()
		require.ErrorIs(t, <-errCh, context.Canceled)

		mu.Lock()
		gotCancelMethods := append([]string(nil), methods...)
		methods = nil
		blockAttach = false
		detachErr = map[string]any{"code": -32603, "message": "internal detach failure"}
		mu.Unlock()
		assert.Equal(t, []string{"Target.attachToTarget", "Target.detachFromTarget"}, gotCancelMethods)

		// 2. Non-ignorable detach failure after a clean read surfaces as an error instead of returning entries.
		gotEntries, gotDetachErr := client.GetDOMStorageItems(t.Context(), "T-DETACH-FAIL", "https://www.costco.com", true)
		require.Error(t, gotDetachErr)
		assert.Nil(t, gotEntries)
		assert.Contains(t, gotDetachErr.Error(), "detach target after DOMStorage read")

		// 3. Ignorable Chromium detach errors (-32000, -32001, and -32602 "No session with given id") preserve entries.
		for _, tc := range []map[string]any{
			{"code": -32000, "message": "Target closed"},
			{"code": -32001, "message": "Session with given id not found"},
			{"code": -32602, "message": "No session with given id"},
		} {
			mu.Lock()
			detachErr = tc
			mu.Unlock()
			gotEntries, gotDetachErr = client.GetDOMStorageItems(t.Context(), "T-DETACH-GONE", "https://www.costco.com", true)
			require.NoError(t, gotDetachErr)
			assert.Equal(t, []DOMStorageEntry{{Key: "k", Value: "v"}}, gotEntries)
		}

		// 4. Other -32602 errors remain non-ignorable and must not return entries.
		mu.Lock()
		detachErr = map[string]any{"code": -32602, "message": "Invalid parameters"}
		mu.Unlock()
		gotEntries, gotDetachErr = client.GetDOMStorageItems(t.Context(), "T-DETACH-INVALID", "https://www.costco.com", true)
		require.Error(t, gotDetachErr)
		assert.Nil(t, gotEntries)

		// 5. Transport closure (ErrTransportClosed) during detach after a clean read preserves entries.
		mu.Lock()
		detachErr = nil
		closeOnDetach = true
		mu.Unlock()
		gotEntries, gotDetachErr = client.GetDOMStorageItems(t.Context(), "T-DETACH-EOF", "https://www.costco.com", true)
		require.NoError(t, gotDetachErr)
		assert.Equal(t, []DOMStorageEntry{{Key: "k", Value: "v"}}, gotEntries)
		assert.True(t, isIgnorableDetachErr(ErrBrowserClosed))
		assert.True(t, isIgnorableDetachErr(ErrTransportClosed))

		_ = client.Close()
		_ = peerWrite.Close()
		<-peerDone
	})
}
