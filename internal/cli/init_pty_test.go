//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"math"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadTerminalSecretPlatform_PTYDisablesEchoBeforePromptAndRestores(t *testing.T) {
	master, slave := openTestPTY(t)
	slaveFD := int(slave.Fd())

	require.True(t, isReaderTerminal(slave))

	initial, err := unix.IoctlGetTermios(slaveFD, ioctlReadTermios)
	require.NoError(t, err)
	require.NotZero(t, initial.Lflag&unix.ECHO, "expected ECHO initially enabled on fresh PTY")

	var echoWasOffAtPrompt atomic.Bool
	var promptCalled atomic.Bool

	secret, err := readTerminalSecretPlatform(t.Context(), slaveFD, func() {
		promptCalled.Store(true)
		cur, tErr := unix.IoctlGetTermios(slaveFD, ioctlReadTermios)
		if tErr == nil && cur.Lflag&unix.ECHO == 0 {
			echoWasOffAtPrompt.Store(true)
		}
		_, wErr := master.Write([]byte("sk-pty-secret\n"))
		require.NoError(t, wErr)
	})
	require.NoError(t, err)
	assert.True(t, promptCalled.Load())
	assert.True(t, echoWasOffAtPrompt.Load(), "ECHO must be disabled before prompt writes")
	assert.Equal(t, "sk-pty-secret", secret)

	after, err := unix.IoctlGetTermios(slaveFD, ioctlReadTermios)
	require.NoError(t, err)
	assert.NotZero(t, after.Lflag&unix.ECHO, "ECHO must be restored after secret read returns")

	// Drain any bytes currently buffered on master without blocking and assert the secret never echoed back.
	masterFD := int(master.Fd())
	if masterFD >= 0 && masterFD <= math.MaxInt32 {
		pfds := []unix.PollFd{{Fd: int32(masterFD), Events: unix.POLLIN}}
		var echoed bytes.Buffer
		var buf [256]byte
		for {
			readyN, pollErr := unix.Poll(pfds, 0)
			if pollErr != nil || readyN <= 0 || pfds[0].Revents&unix.POLLIN == 0 {
				break
			}
			n, rErr := unix.Read(masterFD, buf[:])
			if n > 0 {
				echoed.Write(buf[:n])
			}
			if rErr != nil || n == 0 {
				break
			}
		}
		assert.NotContains(t, echoed.String(), "sk-pty-secret")
	}

	// Verify canceled context with open PTY unblocks promptly and restores ECHO.
	cctx, cancel := context.WithCancel(t.Context())
	var pollOnce atomic.Bool
	ready := make(chan struct{})
	origPoll := beforeSecretPoll
	beforeSecretPoll = func() {
		if pollOnce.CompareAndSwap(false, true) {
			close(ready)
		}
	}
	t.Cleanup(func() { beforeSecretPoll = origPoll })

	type res struct {
		s   string
		err error
	}
	done := make(chan res, 1)
	go func() {
		s, pErr := readTerminalSecretPlatform(cctx, slaveFD, nil)
		done <- res{s: s, err: pErr}
	}()
	<-ready
	cancel()
	got := <-done
	assert.ErrorIs(t, got.err, context.Canceled)
	assert.Empty(t, got.s)
	restoredAfterCancel, err := unix.IoctlGetTermios(slaveFD, ioctlReadTermios)
	require.NoError(t, err)
	assert.NotZero(t, restoredAfterCancel.Lflag&unix.ECHO)
}
