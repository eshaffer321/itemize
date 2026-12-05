package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	hostIDFilename = "chatgpt-host.json"
	hostIDPrefix   = "urn:uuid:"
)

type hostIDPayload struct {
	HostID string `json:"host_id"`
}

func readExistingHostID(cleanPath string) (string, bool, error) {
	info, lstatErr := os.Lstat(cleanPath)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat host id file %s: %w", cleanPath, lstatErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("refusing symlink host id file %s", cleanPath)
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("host id path %s is not a regular file", cleanPath)
	}
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read host id file %s: %w", cleanPath, err)
	}
	var payload hostIDPayload
	if unmarshalErr := json.Unmarshal(data, &payload); unmarshalErr != nil {
		return "", false, fmt.Errorf("parse host id file %s: %w", cleanPath, unmarshalErr)
	}
	id := strings.TrimSpace(payload.HostID)
	if id == "" {
		return "", false, nil
	}
	if !strings.HasPrefix(id, hostIDPrefix) {
		return "", false, fmt.Errorf("invalid host id format in %s", cleanPath)
	}
	rawUUID := strings.TrimPrefix(id, hostIDPrefix)
	parsed, parseErr := uuid.Parse(rawUUID)
	if parseErr != nil || parsed == uuid.Nil {
		return "", false, fmt.Errorf("invalid host id uuid in %s", cleanPath)
	}
	return hostIDPrefix + parsed.String(), true, nil
}

func createHostIDIfAbsent(cleanPath string, data []byte) (bool, error) {
	dir := filepath.Dir(cleanPath)
	if err := mkdirAllDurable(dir, 0o700); err != nil {
		return false, fmt.Errorf("prepare auth directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".chatgpt-host-*.tmp")
	if err != nil {
		return false, fmt.Errorf("create temporary host id file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("chmod temporary host id file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("write temporary host id file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("sync temporary host id file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("close temporary host id file: %w", err)
	}

	unlockProc, lockErr := lockFileCrossProcess(cleanPath)
	if lockErr != nil {
		return false, fmt.Errorf("lock host id file %s: %w", cleanPath, lockErr)
	}
	defer unlockProc()
	pathMu := lockForFilePath(cleanPath)
	pathMu.Lock()
	defer pathMu.Unlock()

	linkErr := os.Link(tmpPath, cleanPath)
	if linkErr != nil {
		if errors.Is(linkErr, os.ErrExist) {
			return false, nil
		}
		if _, lstatErr := os.Lstat(cleanPath); lstatErr == nil {
			return false, nil
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return false, fmt.Errorf("stat host id file %s: %w", cleanPath, lstatErr)
		}
		if err := writeFileAtomic(cleanPath, data); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := syncDir(dir); err != nil {
		return true, fmt.Errorf("sync auth directory %s: %w", dir, err)
	}
	return true, nil
}

// DefaultHostIDPath returns ~/.itemize/auth/chatgpt-host.json (or
// $ITEMIZE_AUTH_DIR/chatgpt-host.json when ITEMIZE_AUTH_DIR is set).
func DefaultHostIDPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv(EnvAuthDir)); override != "" {
		return filepath.Join(filepath.Clean(override), hostIDFilename), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".itemize", "auth", hostIDFilename), nil
}

// LoadOrCreateHostID reads an existing persistent SIWC ext_agent_host_id
// (urn:uuid:<uuid>) from path, or creates and atomically writes one (with 0600
// permissions on newly created files on Unix; Windows ACLs are not configured
// by Chmod) without replacing a concurrent creator's file.
func LoadOrCreateHostID(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		resolved, err := DefaultHostIDPath()
		if err != nil {
			return "", err
		}
		path = resolved
	}
	cleanPath := filepath.Clean(path)

	if id, ok, err := readExistingHostID(cleanPath); err != nil {
		return "", err
	} else if ok {
		return id, nil
	}

	hostID := hostIDPrefix + uuid.NewString()
	encoded, err := json.MarshalIndent(hostIDPayload{HostID: hostID}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode host id: %w", err)
	}
	encoded = append(encoded, '\n')

	created, err := createHostIDIfAbsent(cleanPath, encoded)
	if err != nil {
		return "", err
	}
	if !created {
		if id, ok, readErr := readExistingHostID(cleanPath); readErr != nil {
			return "", readErr
		} else if ok {
			if syncErr := syncDir(filepath.Dir(cleanPath)); syncErr != nil {
				return "", fmt.Errorf("sync auth directory for %s: %w", cleanPath, syncErr)
			}
			return id, nil
		}
		return "", fmt.Errorf("existing host id file %s does not contain a valid urn:uuid host_id", cleanPath)
	}
	return hostID, nil
}
