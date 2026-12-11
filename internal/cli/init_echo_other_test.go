//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !linux

package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

func TestReadTerminalSecretPlatform_NonUnix(t *testing.T) {
	origGet := platformGetState
	origRestore := platformRestore
	origRead := platformReadPassword
	t.Cleanup(func() {
		platformGetState = origGet
		platformRestore = origRestore
		platformReadPassword = origRead
	})

	savedState := &term.State{}
	prompted := make(chan struct{})
	restored := false

	platformGetState = func(int) (*term.State, error) { return savedState, nil }
	platformRestore = func(_ int, s *term.State) error {
		assert.Same(t, savedState, s)
		restored = true
		return nil
	}
	platformReadPassword = func(int) ([]byte, error) {
		<-prompted
		return []byte("sk-win-secret"), nil
	}

	got, err := readTerminalSecretPlatform(t.Context(), 0, func() {
		close(prompted)
	})
	require.NoError(t, err)
	assert.Equal(t, "sk-win-secret", got)
	assert.True(t, restored)

	platformReadPassword = func(int) ([]byte, error) {
		return nil, errors.New("console error")
	}
	_, err = readTerminalSecretPlatform(t.Context(), 0, nil)
	assert.ErrorContains(t, err, "console error")

	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = readTerminalSecretPlatform(cctx, 0, nil)
	assert.ErrorIs(t, err, context.Canceled)
}
