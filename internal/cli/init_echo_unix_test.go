//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import (
	"context"
	"io"
	"os"
	"sync"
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

		time.Sleep(15 * time.Millisecond)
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

		var promptMu sync.Mutex
		promptCalled := false
		_, err = w.Write([]byte("sk-platform\n"))
		require.NoError(t, err)

		got, err := readTerminalSecretPlatform(t.Context(), int(r.Fd()), func() {
			promptMu.Lock()
			promptCalled = true
			promptMu.Unlock()
		})
		require.NoError(t, err)
		assert.Equal(t, "sk-platform", got)
		promptMu.Lock()
		assert.True(t, promptCalled)
		promptMu.Unlock()
	})
}
