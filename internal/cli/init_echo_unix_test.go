//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import (
	"context"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadSecretFD_AndPlatformReader(t *testing.T) {
	t.Run("reads newline-terminated secret and handles backspace and CR", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = r.Close()
			_ = w.Close()
		}()

		_, err = w.Write([]byte("sk-ab\bc\r\n"))
		require.NoError(t, err)

		got, err := readSecretFD(t.Context(), int(r.Fd()))
		require.NoError(t, err)
		assert.Equal(t, "sk-ac", got)
	})

	t.Run("zero-byte EOF on empty pipe returns io.EOF (Ctrl-D)", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer r.Close()
		require.NoError(t, w.Close())

		got, err := readSecretFD(t.Context(), int(r.Fd()))
		assert.ErrorIs(t, err, io.EOF)
		assert.Empty(t, got)
	})

	t.Run("EOF after partial bytes returns buffered secret", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer r.Close()

		_, err = w.Write([]byte("sk-partial"))
		require.NoError(t, err)
		require.NoError(t, w.Close())

		got, err := readSecretFD(t.Context(), int(r.Fd()))
		require.NoError(t, err)
		assert.Equal(t, "sk-partial", got)
	})

	t.Run("pre-canceled context fails immediately without reading", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = r.Close()
			_ = w.Close()
		}()
		_, err = w.Write([]byte("sk-never-read\n"))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		got, err := readSecretFD(ctx, int(r.Fd()))
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, got)
	})

	t.Run("mid-read context cancellation wakes poll promptly while pipe stays open", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = r.Close()
			_ = w.Close()
		}()

		ready := make(chan struct{})
		var readyOnce atomic.Bool
		origPoll := beforeSecretPoll
		beforeSecretPoll = func() {
			if readyOnce.CompareAndSwap(false, true) {
				close(ready)
			}
		}
		t.Cleanup(func() { beforeSecretPoll = origPoll })

		ctx, cancel := context.WithCancel(t.Context())
		type result struct {
			secret string
			err    error
		}
		done := make(chan result, 1)
		go func() {
			s, rErr := readSecretFD(ctx, int(r.Fd()))
			done <- result{secret: s, err: rErr}
		}()

		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Fatal("readSecretFD did not reach poll loop")
		}
		cancel()

		select {
		case res := <-done:
			assert.ErrorIs(t, res.err, context.Canceled)
			assert.Empty(t, res.secret)
		case <-time.After(2 * time.Second):
			t.Fatal("readSecretFD did not unblock promptly after context cancellation")
		}
	})

	t.Run("readTerminalSecretPlatform writes prompt before reading on non-TTY fd", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = r.Close()
			_ = w.Close()
		}()

		var promptCalled atomic.Bool
		type result struct {
			secret   string
			err      error
			writeErr error
		}
		done := make(chan result, 1)
		go func() {
			var wErr error
			got, rErr := readTerminalSecretPlatform(t.Context(), int(r.Fd()), func() {
				promptCalled.Store(true)
				_, wErr = w.Write([]byte("sk-platform\n"))
			})
			done <- result{secret: got, err: rErr, writeErr: wErr}
		}()

		select {
		case res := <-done:
			require.NoError(t, res.writeErr)
			require.NoError(t, res.err)
			assert.True(t, promptCalled.Load())
			assert.Equal(t, "sk-platform", res.secret)
		case <-time.After(2 * time.Second):
			t.Fatal("readTerminalSecretPlatform blocked before firing prompt")
		}
	})
}
