package procguard

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncStringBuilder struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncStringBuilder) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncStringBuilder) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

const (
	helperEnvMode   = "ITEMIZE_PROCGUARD_HELPER_MODE"
	helperEnvDBPath = "ITEMIZE_PROCGUARD_HELPER_DB"
	helperEnvOp     = "ITEMIZE_PROCGUARD_HELPER_OP"
)

func TestProcguardHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnvMode)
	if mode == "" {
		return
	}
	dbPath := os.Getenv(helperEnvDBPath)
	op := os.Getenv(helperEnvOp)

	switch mode {
	case "hold":
		guard, err := TryAcquire(dbPath, op)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "helper acquire failed: %v\n", err)
			os.Exit(2)
		}
		_, _ = fmt.Fprintln(os.Stdout, "LOCKED")
		// Wait until parent closes stdin to release cleanly, or kills the process.
		_, _ = io.Copy(io.Discard, os.Stdin)
		guard.Release()
		os.Exit(0)
	case "try":
		guard, err := TryAcquire(dbPath, op)
		if err != nil {
			if errors.Is(err, ErrLocked) {
				_, _ = fmt.Fprintln(os.Stdout, err.Error())
				os.Exit(10)
			}
			_, _ = fmt.Fprintf(os.Stderr, "helper unexpected error: %v\n", err)
			os.Exit(11)
		}
		guard.Release()
		_, _ = fmt.Fprintln(os.Stdout, "ACQUIRED")
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(3)
	}
}

func TestLockPathForDatabase(t *testing.T) {
	t.Run("skips empty and exact case-sensitive in-memory SQLite paths", func(t *testing.T) {
		for _, path := range []string{
			"",
			"   ",
			":memory:",
			":memory:?cache=shared",
			"file::memory:?cache=shared",
			"file:testdb?mode=memory&cache=shared",
			"file:?_time_format=sqlite",
			"  ?_time_format=sqlite",
		} {
			got, ok, err := LockPathForDatabase(path)
			require.NoError(t, err, "path=%q", path)
			assert.False(t, ok, "path=%q", path)
			assert.Empty(t, got, "path=%q", path)
		}

		// Uppercase :MEMORY: and non-file: ?mode=memory open persistent files on disk
		// in SQLite / modernc.org/sqlite and must remain locked.
		dir := t.TempDir()
		resolvedDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)

		gotUpper, ok, err := LockPathForDatabase(":MEMORY:")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.True(t, strings.HasSuffix(gotUpper, ":MEMORY:.lock"), "got=%q", gotUpper)

		plainWithModeQuery := filepath.Join(dir, "disk.db") + "?mode=memory"
		gotDisk, ok, err := LockPathForDatabase(plainWithModeQuery)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, filepath.Join(resolvedDir, "disk.db.lock"), gotDisk)
	})

	t.Run("normalizes relative paths, query params, and file URIs to same lock path", func(t *testing.T) {
		dir := t.TempDir()
		resolvedDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		plain := filepath.Join(dir, "monarch_sync.db")
		want := filepath.Join(resolvedDir, "monarch_sync.db.lock")

		for _, input := range []string{
			plain,
			plain + "?_time_format=sqlite",
			"file:" + plain + "?_time_format=sqlite",
			"file:" + plain + "#one",
			"file:" + plain + "#two",
			"file://" + filepath.ToSlash(plain) + "?cache=shared#frag",
		} {
			got, ok, err := LockPathForDatabase(input)
			require.NoError(t, err, "input=%q", input)
			assert.True(t, ok, "input=%q", input)
			assert.Equal(t, want, got, "input=%q", input)
		}

		// URI fragments on in-memory file: URIs must not disable memory detection.
		gotMem, ok, err := LockPathForDatabase("file:testdb?mode=memory#frag")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, gotMem)

		// Plain filesystem paths preserve literal '#' characters.
		literalHash := filepath.Join(dir, "budget#1.db")
		gotHash, ok, err := LockPathForDatabase(literalHash)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, filepath.Join(resolvedDir, "budget#1.db.lock"), gotHash)
	})

	t.Run("unescapes file URI paths and handles malformed URIs", func(t *testing.T) {
		dir := t.TempDir()
		resolvedDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		spaced := filepath.Join(dir, "my db.sqlite")
		got, ok, err := LockPathForDatabase("file:" + strings.ReplaceAll(spaced, " ", "%20") + "?_time_format=sqlite")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, filepath.Join(resolvedDir, "my db.sqlite.lock"), got)

		gotWinTriple, ok, err := lockPathForDatabase("file:///C:/tmp/itemize.db", "windows")
		require.NoError(t, err)
		assert.True(t, ok)
		gotWinSingle, ok, err := lockPathForDatabase("file:/C:/tmp/itemize.db", "windows")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, gotWinTriple, gotWinSingle)
		assert.True(t, strings.HasSuffix(filepath.ToSlash(gotWinTriple), "C:/tmp/itemize.db.lock"), "got=%q", gotWinTriple)

		// On non-Windows hosts, /C:/... stays an absolute Unix path.
		if runtime.GOOS != "windows" {
			gotUnixDriveLike, ok, err := lockPathForDatabase("file:/C:/tmp/itemize.db", "linux")
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, "/C:/tmp/itemize.db.lock", filepath.ToSlash(gotUnixDriveLike))
		}

		_, _, err = LockPathForDatabase("file://%zz/bad.db")
		require.Error(t, err)

		gotRaw, ok, err := LockPathForDatabase("file:" + filepath.Join(dir, "raw%zz.db"))
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, filepath.Join(resolvedDir, "raw%zz.db.lock"), gotRaw)
	})

	t.Run("resolves database file symlinks, dangling symlinks, and symlinked parent directories", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		require.NoError(t, os.MkdirAll(realDir, 0o700))

		// 1. Existing database file symlink.
		realDB := filepath.Join(realDir, "monarch_sync.db")
		require.NoError(t, os.WriteFile(realDB, nil, 0o600))
		aliasDB := filepath.Join(root, "alias.db")
		require.NoError(t, os.Symlink(realDB, aliasDB))

		guard, err := TryAcquire(realDB, "walmart")
		require.NoError(t, err)
		_, err = TryAcquire(aliasDB, "costco")
		require.ErrorIs(t, err, ErrLocked)
		guard.Release()

		// 2. Dangling symlinks (absolute and relative) before target DB file exists.
		futureDB := filepath.Join(realDir, "future.db")
		danglingAbs := filepath.Join(root, "dangling-abs.db")
		require.NoError(t, os.Symlink(futureDB, danglingAbs))
		danglingRel := filepath.Join(root, "dangling-rel.db")
		require.NoError(t, os.Symlink(filepath.Join("real", "future.db"), danglingRel))

		guardFuture, err := TryAcquire(futureDB, "sync")
		require.NoError(t, err)
		_, err = TryAcquire(danglingAbs, "undo")
		require.ErrorIs(t, err, ErrLocked)
		_, err = TryAcquire(danglingRel, "undo")
		require.ErrorIs(t, err, ErrLocked)
		guardFuture.Release()

		// 3. New DB inside a symlinked parent directory, including ".." traversal through a symlink.
		nestedDir := filepath.Join(realDir, "nested")
		require.NoError(t, os.MkdirAll(nestedDir, 0o700))
		linkDir := filepath.Join(root, "linkdir")
		require.NoError(t, os.Symlink(realDir, linkDir))
		nestedLink := filepath.Join(root, "nestedlink")
		require.NoError(t, os.Symlink(nestedDir, nestedLink))

		viaReal := filepath.Join(realDir, "fresh.db")
		viaLink := filepath.Join(linkDir, "fresh.db")
		viaDotDot := nestedLink + string(filepath.Separator) + ".." + string(filepath.Separator) + "fresh.db"

		guardDir, err := TryAcquire(viaReal, "walmart")
		require.NoError(t, err)
		_, err = TryAcquire(viaLink, "sync")
		require.ErrorIs(t, err, ErrLocked)
		_, err = TryAcquire(viaDotDot, "undo")
		require.ErrorIs(t, err, ErrLocked)
		guardDir.Release()

		// 4. Symlinked lock sidecar must be refused without modifying the target file.
		victim := filepath.Join(root, "victim.txt")
		require.NoError(t, os.WriteFile(victim, []byte("keep-intact"), 0o600))
		guardedDB := filepath.Join(realDir, "protected.db")
		require.NoError(t, os.Symlink(victim, guardedDB+".lock"))

		_, err = TryAcquire(guardedDB, "walmart")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrLocked))
		gotVictim, readErr := os.ReadFile(victim)
		require.NoError(t, readErr)
		assert.Equal(t, "keep-intact", string(gotVictim))
	})
}

func TestLockedError_Formatting(t *testing.T) {
	full := &LockedError{
		LockPath: "/tmp/monarch_sync.db.lock",
		Holder:   Holder{PID: 4242, Operation: "walmart"},
	}
	assert.ErrorIs(t, full, ErrLocked)
	assert.Equal(t, "another itemize process is already running (walmart, pid 4242); wait for it to finish and try again", full.Error())

	pidOnly := &LockedError{Holder: Holder{PID: 4242}}
	assert.ErrorIs(t, pidOnly, ErrLocked)
	assert.Equal(t, "another itemize process is already running (pid 4242); wait for it to finish and try again", pidOnly.Error())

	empty := &LockedError{}
	assert.ErrorIs(t, empty, ErrLocked)
	assert.Equal(t, "another itemize process is already running; wait for it to finish and try again", empty.Error())
}

func TestTryAcquire_ContentionMetadataAndRelease(t *testing.T) {
	dir := t.TempDir()
	dbA := filepath.Join(dir, "a.db")
	dbB := filepath.Join(dir, "b.db")

	guardA, err := TryAcquire(dbA, "walmart")
	require.NoError(t, err)
	require.NotNil(t, guardA)

	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(dbA + ".lock")
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Second acquire on the same DB (even with SQLite query parameters) must fail fast with holder metadata.
	_, err = TryAcquire(dbA+"?_time_format=sqlite", "costco")
	require.ErrorIs(t, err, ErrLocked)
	var lockedErr *LockedError
	require.ErrorAs(t, err, &lockedErr)
	assert.Equal(t, os.Getpid(), lockedErr.Holder.PID)
	assert.Equal(t, "walmart", lockedErr.Holder.Operation)
	assert.False(t, lockedErr.Holder.StartedAt.IsZero())
	assert.Contains(t, err.Error(), "walmart")

	// A different database path is not blocked.
	guardB, err := TryAcquire(dbB, "costco")
	require.NoError(t, err)
	guardB.Release()

	// Empty / in-memory paths return safe no-op guards.
	mem1, err := TryAcquire(":memory:", "walmart")
	require.NoError(t, err)
	mem2, err := TryAcquire("", "costco")
	require.NoError(t, err)
	mem1.Release()
	mem2.Release()
	var nilGuard *Guard
	nilGuard.Release()

	// Release clears metadata, is idempotent, and lets the next caller acquire cleanly.
	guardA.Release()
	guardA.Release()

	afterData, err := os.ReadFile(dbA + ".lock")
	require.NoError(t, err)
	assert.Empty(t, afterData)

	guardA2, err := TryAcquire(dbA, "undo")
	require.NoError(t, err)
	guardA2.Release()
}

func TestTryAcquire_InvalidLockDirectoryReturnsError(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	_, err := TryAcquire(filepath.Join(blocker, "monarch_sync.db"), "walmart")
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrLocked))
}

func TestTryAcquire_CreatesParentDirectory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", ".itemize", "monarch_sync.db")
	guard, err := TryAcquire(dbPath, "sync")
	require.NoError(t, err)
	defer guard.Release()

	info, err := os.Stat(filepath.Dir(dbPath))
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func TestTryAcquire_CorruptOrEmptyHolderMetadataFallsBackCleanly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "empty", content: ""},
		{name: "corrupt json", content: "{not-json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
			f, err := os.OpenFile(dbPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
			require.NoError(t, err)
			defer func() {
				_ = UnlockFile(f)
				_ = f.Close()
			}()
			require.NoError(t, LockFile(f))
			if tc.content != "" {
				_, err = f.WriteString(tc.content)
				require.NoError(t, err)
			}

			_, err = TryAcquire(dbPath, "walmart")
			require.ErrorIs(t, err, ErrLocked)
			var lockedErr *LockedError
			require.ErrorAs(t, err, &lockedErr)
			assert.Zero(t, lockedErr.Holder.PID)
			assert.Empty(t, lockedErr.Holder.Operation)
			assert.Equal(t, "another itemize process is already running; wait for it to finish and try again", err.Error())
		})
	}
}

func TestLockFile_BlockingSerializesHolders(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "cred.lock")
	f1, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer func() { _ = f1.Close() }()

	f2, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer func() { _ = f2.Close() }()

	require.NoError(t, LockFile(f1))
	require.ErrorIs(t, TryLockFile(f2), ErrLocked)

	acquired := make(chan error, 1)
	go func() {
		acquired <- LockFile(f2)
	}()

	select {
	case err := <-acquired:
		t.Fatalf("blocking LockFile acquired before first holder unlocked (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}

	require.NoError(t, UnlockFile(f1))

	select {
	case err := <-acquired:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("blocking LockFile did not acquire after UnlockFile")
	}
	require.NoError(t, UnlockFile(f2))
}

func TestTryAcquire_MultiProcessContentionAndRelease(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	startHolder := func(t *testing.T, dbPath, op string) (*exec.Cmd, io.WriteCloser) {
		t.Helper()
		cmd := exec.Command(exe, "-test.run=^TestProcguardHelperProcess$")
		cmd.Env = append(os.Environ(),
			helperEnvMode+"=hold",
			helperEnvDBPath+"="+dbPath,
			helperEnvOp+"="+op,
		)
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err := cmd.StdoutPipe()
		require.NoError(t, err)
		var stderrBuf syncStringBuilder
		cmd.Stderr = &stderrBuf

		require.NoError(t, cmd.Start())

		lineCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			r := bufio.NewReader(stdout)
			line, readErr := r.ReadString('\n')
			if readErr != nil {
				errCh <- readErr
				return
			}
			lineCh <- strings.TrimSpace(line)
		}()

		select {
		case line := <-lineCh:
			require.Equal(t, "LOCKED", line, "stderr=%s", stderrBuf.String())
		case readErr := <-errCh:
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper failed before acquiring lock: %v (stderr=%s)", readErr, stderrBuf.String())
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("timed out waiting for helper lock (stderr=%s)", stderrBuf.String())
		}

		return cmd, stdin
	}

	t.Run("rejects overlapping processes and releases cleanly on normal exit", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		holderCmd, holderStdin := startHolder(t, dbPath, "serve:walmart")
		defer func() {
			_ = holderStdin.Close()
			if holderCmd.Process != nil {
				_ = holderCmd.Process.Kill()
				_ = holderCmd.Wait()
			}
		}()

		// Parent process fails fast with holder PID and operation.
		_, err := TryAcquire(dbPath, "sync")
		require.ErrorIs(t, err, ErrLocked)
		var lockedErr *LockedError
		require.ErrorAs(t, err, &lockedErr)
		assert.Equal(t, holderCmd.Process.Pid, lockedErr.Holder.PID)
		assert.Equal(t, "serve:walmart", lockedErr.Holder.Operation)

		// A third separate process also fails fast with ErrLocked.
		contender := exec.Command(exe, "-test.run=^TestProcguardHelperProcess$")
		contender.Env = append(os.Environ(),
			helperEnvMode+"=try",
			helperEnvDBPath+"="+dbPath,
			helperEnvOp+"=undo",
		)
		out, runErr := contender.CombinedOutput()
		var exitErr *exec.ExitError
		require.ErrorAs(t, runErr, &exitErr, "output=%s", string(out))
		assert.Equal(t, 10, exitErr.ExitCode(), "output=%s", string(out))
		assert.Contains(t, string(out), "serve:walmart")
		assert.Contains(t, string(out), fmt.Sprintf("pid %d", holderCmd.Process.Pid))

		// Signal clean exit to holder and wait.
		require.NoError(t, holderStdin.Close())
		require.NoError(t, holderCmd.Wait())
		holderCmd.Process = nil

		// Once holder exits, lock can be acquired immediately.
		guard, err := TryAcquire(dbPath, "undo")
		require.NoError(t, err)
		guard.Release()
	})

	t.Run("releases lock automatically when holder process is killed abruptly", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "crash.db")
		holderCmd, holderStdin := startHolder(t, dbPath, "walmart")
		defer func() { _ = holderStdin.Close() }()

		_, err := TryAcquire(dbPath, "costco")
		require.ErrorIs(t, err, ErrLocked)

		require.NoError(t, holderCmd.Process.Kill())
		_ = holderCmd.Wait()

		guard, err := TryAcquire(dbPath, "costco")
		require.NoError(t, err)
		guard.Release()
	})
}

func TestPathMutex_LockSidecar_AndLockPath(t *testing.T) {
	t.Run("PathMutex normalizes paths and isolates distinct files", func(t *testing.T) {
		dir := t.TempDir()
		p1 := filepath.Join(dir, "owners.yaml")
		p1Unclean := filepath.Join(dir, ".", "owners.yaml")
		p2 := filepath.Join(dir, "other.yaml")

		assert.Same(t, PathMutex(p1), PathMutex(p1Unclean))
		assert.NotSame(t, PathMutex(p1), PathMutex(p2))
	})

	t.Run("LockSidecar creates parent directory via mkdir, blocks second caller, and is idempotent on unlock", func(t *testing.T) {
		nested := filepath.Join(t.TempDir(), "sub", "owners.yaml")
		var mkdirDir string
		unlock1, err := LockSidecar(nested, func(dir string) error {
			mkdirDir = dir
			return os.MkdirAll(dir, 0o700)
		})
		require.NoError(t, err)
		assert.Equal(t, filepath.Dir(nested), mkdirDir)

		acquired := make(chan func(), 1)
		errCh := make(chan error, 1)
		go func() {
			u2, lockErr := LockSidecar(nested, nil)
			if lockErr != nil {
				errCh <- lockErr
				return
			}
			acquired <- u2
		}()

		select {
		case u2 := <-acquired:
			u2()
			t.Fatal("second LockSidecar acquired before first unlocked")
		case lockErr := <-errCh:
			t.Fatalf("unexpected second LockSidecar error: %v", lockErr)
		case <-time.After(40 * time.Millisecond):
		}

		unlock1()
		unlock1() // idempotent

		select {
		case u2 := <-acquired:
			u2()
		case lockErr := <-errCh:
			t.Fatalf("unexpected second LockSidecar error: %v", lockErr)
		case <-time.After(2 * time.Second):
			t.Fatal("second LockSidecar did not acquire after first unlock")
		}
	})

	t.Run("LockSidecar rejects empty path and symlinked lock sidecar", func(t *testing.T) {
		_, err := LockSidecar("   ", nil)
		require.Error(t, err)

		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim.txt")
		require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
		target := filepath.Join(dir, "owners.yaml")
		require.NoError(t, os.Symlink(victim, target+".lock"))

		_, err = LockSidecar(target, nil)
		require.Error(t, err)

		got, readErr := os.ReadFile(victim)
		require.NoError(t, readErr)
		assert.Equal(t, "keep", string(got))
	})

	t.Run("LockPath serializes goroutines and releases cleanly", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "owners.yaml")
		unlock1, err := LockPath(target, nil)
		require.NoError(t, err)

		acquired := make(chan func(), 1)
		errCh := make(chan error, 1)
		go func() {
			u2, lockErr := LockPath(target, nil)
			if lockErr != nil {
				errCh <- lockErr
				return
			}
			acquired <- u2
		}()

		select {
		case u2 := <-acquired:
			u2()
			t.Fatal("second LockPath acquired while first was held")
		case lockErr := <-errCh:
			t.Fatalf("unexpected LockPath error: %v", lockErr)
		case <-time.After(40 * time.Millisecond):
		}

		unlock1()
		unlock1()

		select {
		case u2 := <-acquired:
			u2()
		case lockErr := <-errCh:
			t.Fatalf("unexpected LockPath error: %v", lockErr)
		case <-time.After(2 * time.Second):
			t.Fatal("second LockPath did not acquire after release")
		}
	})
}
