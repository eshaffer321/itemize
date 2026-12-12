//go:build !windows

package browserauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Launch starts an isolated Chromium browser process communicating exclusively
// over inherited FD 3/4 kernel pipes (--remote-debugging-pipe) with zero TCP
// sockets and waits for the initial Browser.getVersion handshake.
func Launch(ctx context.Context, opts LaunchOptions) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	binary, err := FindChromium(opts.BinaryPath)
	if err != nil {
		return nil, err
	}

	profileDir, ownsProfileDir, profileGuard, err := validateAndPrepareProfile(opts)
	if err != nil {
		return nil, err
	}
	cleanupProfile := func() {
		if ownsProfileDir && profileDir != "" {
			_ = os.RemoveAll(profileDir)
		}
		if profileGuard != nil {
			profileGuard.Release()
		}
	}

	args, err := buildChromeArgs(profileDir, opts)
	if err != nil {
		cleanupProfile()
		return nil, err
	}

	chromeInRead, parentToChromeWrite, err := os.Pipe()
	if err != nil {
		cleanupProfile()
		return nil, fmt.Errorf("create browser input pipe: %w", err)
	}
	parentFromChromeRead, chromeOutWrite, err := os.Pipe()
	if err != nil {
		_ = chromeInRead.Close()
		_ = parentToChromeWrite.Close()
		cleanupProfile()
		return nil, fmt.Errorf("create browser output pipe: %w", err)
	}

	stderrBuf := newRingBuffer(defaultStderrRingSize)
	// #nosec G204 -- binary is validated via FindChromium and args are explicit Chromium flags without a shell.
	cmd := exec.Command(binary, args...)
	// ExtraFiles index 0 -> FD 3 (Chrome reads CDP requests), index 1 -> FD 4 (Chrome writes CDP responses).
	cmd.ExtraFiles = []*os.File{chromeInRead, chromeOutWrite}
	cmd.Stderr = stderrBuf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		_ = chromeInRead.Close()
		_ = parentToChromeWrite.Close()
		_ = parentFromChromeRead.Close()
		_ = chromeOutWrite.Close()
		cleanupProfile()
		return nil, fmt.Errorf("start Chromium %q: %w", binary, err)
	}

	// Immediately close child-owned pipe ends in the parent so browser exit
	// triggers an immediate EOF on parentFromChromeRead.
	_ = chromeInRead.Close()
	_ = chromeOutWrite.Close()

	pid := cmd.Process.Pid
	done := make(chan struct{})
	cdp := NewCDPClient(parentFromChromeRead, parentToChromeWrite)
	sess := &Session{
		cdp:            cdp,
		profileDir:     profileDir,
		ownsProfileDir: ownsProfileDir,
		profileGuard:   profileGuard,
		pid:            pid,
		stderrBuf:      stderrBuf,
		done:           done,
		closeGrace:     defaultCloseGrace,
		groupAlive: func() bool {
			return processGroupExists(pid)
		},
		killGroup: func(sigTerm bool) {
			if sigTerm {
				terminateProcessGroup(pid, syscall.SIGTERM)
			} else {
				terminateProcessGroup(pid, syscall.SIGKILL)
			}
		},
	}

	go func() {
		sess.setWaitErr(cmd.Wait())
		close(done)
	}()

	readyWait := opts.ReadyWait
	if readyWait <= 0 {
		readyWait = defaultReadyWait
	}
	readyCtx, readyCancel := context.WithTimeout(ctx, readyWait)
	defer readyCancel()

	// Cancel handshake immediately if the browser exits early instead of hanging for ReadyWait.
	stopExitWatch := make(chan struct{})
	go func() {
		select {
		case <-done:
			readyCancel()
		case <-stopExitWatch:
		}
	}()

	ver, err := cdp.BrowserVersion(readyCtx)
	close(stopExitWatch)
	if err != nil {
		if ctx.Err() == nil && !sess.isExited() && readyCtx.Err() == nil {
			// Pipe returned EOF/EPIPE before cmd.Wait() finished reaping and
			// draining stderr; wait briefly to observe an immediate startup exit.
			sess.waitForExit(250 * time.Millisecond)
		}
		exitedBeforeClose := sess.isExited()
		_ = sess.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Read WaitErr and StderrTail AFTER sess.Close() so cmd.Wait() has
		// finished draining os/exec's stderr copier goroutine.
		waitErr := sess.WaitErr()
		stderrTail := sess.StderrTail()
		if exitedBeforeClose || errors.Is(err, ErrBrowserClosed) || errors.Is(err, syscall.EPIPE) {
			if stderrTail != "" {
				return nil, fmt.Errorf("%w (exit=%v): %s", ErrBrowserClosed, waitErr, stderrTail)
			}
			return nil, fmt.Errorf("%w (exit=%v)", ErrBrowserClosed, waitErr)
		}
		if stderrTail != "" {
			return nil, fmt.Errorf("browser debugging pipe handshake failed: %w (stderr: %s)", err, stderrTail)
		}
		return nil, fmt.Errorf("browser debugging pipe handshake failed: %w", err)
	}

	sess.version = ver
	if opts.Logger != nil {
		opts.Logger.Debug("launched isolated Chromium via debugging pipe",
			"product", ver.Product,
			"pid", pid,
			"ephemeral", opts.Ephemeral,
			"headless", opts.Headless,
		)
	}
	return sess, nil
}

func closeBrowserContext(grace time.Duration) (context.Context, context.CancelFunc) {
	timeout := min(time.Second, grace)
	if timeout <= 0 {
		timeout = time.Second
	}
	return context.WithTimeout(context.Background(), timeout)
}
