//go:build !windows

package telemetry

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestInstallID_DoesNotBlockOnNamedPipe(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "telemetry_id.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
	t.Setenv(installIDEnvVar, fifoPath)

	done := make(chan string, 1)
	go func() {
		done <- loadOrCreateInstallID()
	}()

	select {
	case id := <-done:
		_, err := uuid.Parse(id)
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("loadOrCreateInstallID blocked on a named pipe")
	}
}
