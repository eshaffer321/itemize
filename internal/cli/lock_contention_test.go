package cli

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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

const (
	cliLockHelperEnvDB   = "ITEMIZE_CLI_LOCK_HELPER_DB"
	cliLockHelperEnvProv = "ITEMIZE_CLI_LOCK_HELPER_PROVIDER"
)

// TestCLILockHelperProcess is invoked as a subprocess by
// TestCLI_CrossProcessLockContention to hold a live SyncService lock in a
// separate OS process.
func TestCLILockHelperProcess(t *testing.T) {
	dbPath := os.Getenv(cliLockHelperEnvDB)
	if dbPath == "" {
		return
	}
	provider := os.Getenv(cliLockHelperEnvProv)
	if provider == "" {
		provider = "walmart"
	}

	done := make(chan struct{})
	svc := service.NewSyncService(&config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), map[string]service.ProviderFactory{
		provider: func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			defer close(done)
			_, _ = fmt.Fprintln(os.Stdout, "LOCKED")
			_, _ = io.Copy(io.Discard, os.Stdin)
			return nil, errors.New("helper exiting")
		},
	})

	if _, err := svc.StartSync(context.Background(), service.SyncRequest{
		Provider: provider,
		DryRun:   false,
	}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "helper StartSync failed: %v\n", err)
		os.Exit(2)
	}
	<-done
	// Wait until runSyncJob finishes its deferred Release before exiting cleanly.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for len(svc.ListActiveSyncJobs()) > 0 {
		select {
		case <-ticker.C:
		case <-timeout.C:
			os.Exit(0)
		}
	}
	os.Exit(0)
}

func TestCLI_CrossProcessLockContention(t *testing.T) {
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
	t.Setenv("MONARCH_COOKIE", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_APIKEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "")

	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	exe, err := os.Executable()
	require.NoError(t, err)

	cmd := exec.Command(exe, "-test.run=^TestCLILockHelperProcess$")
	cmd.Env = append(os.Environ(),
		cliLockHelperEnvDB+"="+dbPath,
		cliLockHelperEnvProv+"=walmart",
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdoutPipe, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var helperStderr syncBuffer
	cmd.Stderr = &helperStderr

	require.NoError(t, cmd.Start())
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdoutPipe).ReadString('\n')
		if readErr != nil {
			errCh <- readErr
			return
		}
		readyCh <- strings.TrimSpace(line)
	}()

	select {
	case line := <-readyCh:
		require.Equal(t, "LOCKED", line, "helper stderr=%s", helperStderr.String())
	case readErr := <-errCh:
		t.Fatalf("helper failed before locking: %v (stderr=%s)", readErr, helperStderr.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for helper lock (stderr=%s)", helperStderr.String())
	}

	childPID := fmt.Sprintf("pid %d", cmd.Process.Pid)

	makeRouter := func() *Router {
		return NewRouter(RouterDeps{
			LoadConfig: func() *config.Config {
				return &config.Config{
					Storage: config.StorageConfig{DatabasePath: dbPath},
				}
			},
			NewLogger: func(_ *config.Config, _ bool) (*slog.Logger, func()) {
				return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
			},
			InitTelemetry: func() func() { return func() {} },
			CaptureError:  func(error, string, string) {},
		})
	}

	t.Run("live single-provider sync fails fast in text and JSON modes", func(t *testing.T) {
		r := makeRouter()
		var out, errOut bytes.Buffer
		code := r.Run(context.Background(), []string{"walmart"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, errOut.String(), "another itemize process is already running")
		assert.Contains(t, errOut.String(), "serve:walmart")
		assert.Contains(t, errOut.String(), childPID)
		assert.NotContains(t, errOut.String(), "itemize doctor")

		out.Reset()
		errOut.Reset()
		code = r.Run(context.Background(), []string{"walmart", "-json"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeError, code)
		var payload ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload), "stdout=%s", out.String())
		assert.False(t, payload.OK)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "lock_conflict", payload.Error.Kind)
		assert.Equal(t, "lock", payload.Error.Stage)
		assert.Contains(t, payload.Error.Message, "serve:walmart")
		assert.Contains(t, payload.Error.Message, childPID)
	})

	t.Run("live multi-provider sync fails fast in text and JSON modes", func(t *testing.T) {
		r := makeRouter()
		var out, errOut bytes.Buffer
		code := r.Run(context.Background(), []string{"sync"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, errOut.String(), "another itemize process is already running")
		assert.Contains(t, errOut.String(), "serve:walmart")
		assert.Contains(t, errOut.String(), childPID)
		assert.NotContains(t, errOut.String(), "itemize doctor")

		out.Reset()
		errOut.Reset()
		code = r.Run(context.Background(), []string{"sync", "-json"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeError, code)
		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload), "stdout=%s", out.String())
		assert.False(t, payload.OK)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "lock_conflict", payload.Error.Kind)
		assert.Equal(t, "lock", payload.Error.Stage)
		assert.Contains(t, payload.Error.Message, "serve:walmart")
	})

	t.Run("live undo fails fast while another process holds the lock", func(t *testing.T) {
		r := makeRouter()
		var out, errOut bytes.Buffer
		code := r.Run(context.Background(), []string{"undo", "ORD-123", "-yes"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, errOut.String(), "undo: another itemize process is already running")
		assert.Contains(t, errOut.String(), "serve:walmart")
		assert.Contains(t, errOut.String(), childPID)
	})

	t.Run("read-only and dry-run commands are not blocked by live lock", func(t *testing.T) {
		r := makeRouter()

		// status succeeds
		var out, errOut bytes.Buffer
		code := r.Run(context.Background(), []string{"status"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeOK, code, "stderr=%s", errOut.String())

		// history succeeds
		out.Reset()
		errOut.Reset()
		code = r.Run(context.Background(), []string{"history"}, strings.NewReader(""), &out, &errOut)
		assert.Equal(t, ExitCodeOK, code, "stderr=%s", errOut.String())

		// doctor -offline is not blocked by the lock
		out.Reset()
		errOut.Reset()
		_ = r.Run(context.Background(), []string{"doctor", "-offline", "-providers", "walmart"}, strings.NewReader(""), &out, &errOut)
		assert.NotContains(t, out.String()+errOut.String(), "another itemize process is already running")

		// Dry-run provider sync, multi-sync, and undo proceed past locking to Monarch client init.
		for _, args := range [][]string{
			{"walmart", "-dry-run"},
			{"sync", "-dry-run"},
			{"undo", "ORD-123", "-dry-run"},
		} {
			out.Reset()
			errOut.Reset()
			code = r.Run(context.Background(), args, strings.NewReader(""), &out, &errOut)
			assert.Equal(t, ExitCodeAuth, code, "args=%v stderr=%s", args, errOut.String())
			assert.NotContains(t, errOut.String(), "another itemize process is already running", "args=%v", args)
			assert.Contains(t, strings.ToLower(errOut.String()), "monarch", "args=%v stderr=%s", args, errOut.String())
		}
	})

	// Release helper process cleanly and verify live CLI sync is no longer blocked.
	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait())
	cmd.Process = nil

	r := makeRouter()
	var out, errOut bytes.Buffer
	code := r.Run(context.Background(), []string{"walmart"}, strings.NewReader(""), &out, &errOut)
	assert.Equal(t, ExitCodeAuth, code, "after helper exit, live sync should pass locking and reach Monarch auth; stderr=%s", errOut.String())
	assert.NotContains(t, errOut.String(), "another itemize process is already running")
}

func TestFprintSyncError_LockConflictWithAuthKeywordSuppressesAuthFixAndDoctorTip(t *testing.T) {
	var errOut bytes.Buffer
	lockErr := &procguard.LockedError{
		LockPath: "/tmp/monarch_sync.db.lock",
		Holder: procguard.Holder{
			PID:       4242,
			Operation: "amazon:session",
		},
	}

	FprintSyncError(&errOut, "", "walmart", "", "", lockErr)

	got := errOut.String()
	assert.Contains(t, got, "Error: another itemize process is already running (amazon:session, pid 4242)")
	assert.NotContains(t, got, "Fix:")
	assert.NotContains(t, got, "Tip:")
	assert.NotContains(t, got, "itemize doctor")
}
