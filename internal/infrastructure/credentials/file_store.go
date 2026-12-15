package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ErrWindowsFileFallbackUnsupported is returned when file-based credential
// storage is attempted on Windows, where POSIX 0600 permissions do not apply.
var ErrWindowsFileFallbackUnsupported = errors.New("file-based credential fallback is not supported on Windows (0600 file permissions do not apply)")

type fileTombstone struct {
	DeletedAt         time.Time `json:"deleted_at,omitzero"`
	WriteSeq          uint64    `json:"write_seq,omitempty"`
	WriteID           string    `json:"write_id,omitempty"`
	SupersedesKeyring bool      `json:"supersedes_keyring,omitempty"`
}

type fileActiveMeta struct {
	Provider          string
	UpdatedAt         time.Time
	Seq               uint64
	WriteID           string
	SupersedesKeyring bool
}

type fileSnapshot struct {
	Records    []Record
	Tombstones map[string]fileTombstone
	Active     fileActiveMeta
}

type fileCredentialsPayload struct {
	ActiveProvider          string                   `json:"active_provider,omitempty"`
	ActiveUpdatedAt         time.Time                `json:"active_updated_at,omitzero"`
	ActiveSeq               uint64                   `json:"active_seq,omitempty"`
	ActiveWriteID           string                   `json:"active_write_id,omitempty"`
	ActiveSupersedesKeyring bool                     `json:"active_supersedes_keyring,omitempty"`
	Records                 map[string]Record        `json:"records,omitempty"`
	Tombstones              map[string]fileTombstone `json:"tombstones,omitempty"`
}

// FileStore persists AI credentials in an atomic 0600 JSON file on macOS and Linux.
type FileStore struct {
	mu   sync.Mutex
	path string
	goos string
	now  func() time.Time
}

var filePathLocks sync.Map

func lockForFilePath(path string) *sync.Mutex {
	clean := filepath.Clean(path)
	if existing, ok := filePathLocks.Load(clean); ok {
		return existing.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := filePathLocks.LoadOrStore(clean, mu)
	return actual.(*sync.Mutex)
}

// DefaultCredentialsPath returns the fallback credentials file path
// (~/.itemize/credentials.json, or ITEMIZE_CREDENTIALS_FILE when set).
func DefaultCredentialsPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv(EnvCredentialsFile)); override != "" {
		return filepath.Clean(override), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".itemize", "credentials.json"), nil
}

// NewFileStore constructs a FileStore at path using the host GOOS.
func NewFileStore(path string) *FileStore {
	return newFileStoreWithOS(path, runtime.GOOS)
}

func newFileStoreWithOS(path, goos string) *FileStore {
	if goos == "" {
		goos = runtime.GOOS
	}
	cleaned := ""
	if strings.TrimSpace(path) != "" {
		cleaned = filepath.Clean(path)
	}
	return &FileStore{
		path: cleaned,
		goos: goos,
		now:  time.Now,
	}
}

func (f *FileStore) BackendName() string {
	return BackendFile
}

func (f *FileStore) ConfiguredFilePath() string {
	return f.path
}

func (f *FileStore) Info(_ context.Context) StoreInfo {
	return StoreInfo{
		Backend: BackendFile,
		Path:    f.path,
	}
}

func (f *FileStore) Get(ctx context.Context, provider string) (*Record, error) {
	rec, _, err := f.GetWithInfo(ctx, provider)
	return rec, err
}

func (f *FileStore) GetWithInfo(_ context.Context, provider string) (*Record, StoreInfo, error) {
	if f.goos == osWindows {
		return nil, StoreInfo{}, ErrWindowsFileFallbackUnsupported
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.getUnlocked(provider)
	if err != nil {
		return nil, StoreInfo{}, err
	}
	return rec, StoreInfo{Backend: BackendFile, Path: f.path}, nil
}

func (f *FileStore) getUnlocked(provider string) (*Record, error) {
	key := normalizeProvider(provider)
	if key == "" {
		return nil, ErrNotFound
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rec, ok := payload.Records[key]
	if !ok {
		return nil, ErrNotFound
	}
	copyRec := rec
	return &copyRec, nil
}

func (f *FileStore) getRecordAndTombstoneUnlocked(provider string) (*Record, *fileTombstone, error) {
	key := normalizeProvider(provider)
	if key == "" {
		return nil, nil, ErrNotFound
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var recPtr *Record
	if rec, ok := payload.Records[key]; ok {
		copyRec := rec
		recPtr = &copyRec
	}
	var tombPtr *fileTombstone
	if tomb, ok := payload.Tombstones[key]; ok {
		copyTomb := tomb
		tombPtr = &copyTomb
	}
	return recPtr, tombPtr, nil
}

func (f *FileStore) clearTombstoneUnlocked(provider string) error {
	key := normalizeProvider(provider)
	if key == "" {
		return nil
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if _, ok := payload.Tombstones[key]; !ok {
		return nil
	}
	delete(payload.Tombstones, key)
	return f.saveLocked(payload)
}

func (f *FileStore) deleteAndTombstoneIfPresentUnlocked(provider string, now time.Time) (bool, error) {
	key := normalizeProvider(provider)
	if key == "" {
		return false, nil
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	rec, hasRec := payload.Records[key]
	wasActive := normalizeProvider(payload.ActiveProvider) == key
	oldTomb, hasTomb := payload.Tombstones[key]
	if !hasRec && !wasActive && !hasTomb {
		return false, nil
	}
	if now.IsZero() {
		now = f.now().UTC()
	}
	if payload.Tombstones == nil {
		payload.Tombstones = make(map[string]fileTombstone)
	}
	nextSeq := maxUint64(rec.WriteSeq, oldTomb.WriteSeq) + 1
	delete(payload.Records, key)
	payload.Tombstones[key] = fileTombstone{
		DeletedAt:         now,
		WriteSeq:          nextSeq,
		WriteID:           uuid.NewString(),
		SupersedesKeyring: true,
	}
	if wasActive {
		payload.ActiveProvider = ""
		payload.ActiveUpdatedAt = now
		payload.ActiveSeq = payload.ActiveSeq + 1
		payload.ActiveWriteID = uuid.NewString()
		payload.ActiveSupersedesKeyring = true
	}
	if saveErr := f.saveLocked(payload); saveErr != nil {
		return false, saveErr
	}
	return true, nil
}

func (f *FileStore) getRecordVersionHint(provider string) (uint64, string) {
	if f.goos == osWindows || strings.TrimSpace(f.path) == "" {
		return 0, ""
	}
	key := normalizeProvider(provider)
	if key == "" {
		return 0, ""
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return 0, ""
	}
	unlock, err := f.lockExclusive()
	if err != nil {
		return 0, ""
	}
	defer unlock()

	payload, loadErr := f.loadLocked()
	if loadErr != nil {
		return 0, ""
	}
	rec, hasRec := payload.Records[key]
	tomb, hasTomb := payload.Tombstones[key]
	maxSeq := rec.WriteSeq
	writeID := rec.WriteID
	if hasTomb && (tomb.WriteSeq > maxSeq || !hasRec) {
		if tomb.WriteSeq > maxSeq {
			maxSeq = tomb.WriteSeq
		}
		if writeID == "" || tomb.WriteSeq >= rec.WriteSeq {
			writeID = tomb.WriteID
		}
	}
	return maxSeq, writeID
}

func (f *FileStore) retireRecordIfSuperseded(key string, replacement Record) error {
	if f.goos == osWindows || strings.TrimSpace(f.path) == "" {
		return nil
	}
	key = normalizeProvider(key)
	if key == "" {
		return nil
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	unlock, err := f.lockExclusive()
	if err != nil {
		return err
	}
	defer unlock()

	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	changed := false
	if existing, exists := payload.Records[key]; exists && !fileRecordBeatsKeyring(existing, replacement) {
		delete(payload.Records, key)
		changed = true
	}
	if tomb, exists := payload.Tombstones[key]; exists && !tombstoneMasksKeyring(tomb, replacement) {
		delete(payload.Tombstones, key)
		changed = true
	}
	if !changed {
		return nil
	}
	return f.saveLocked(payload)
}

func (f *FileStore) Set(ctx context.Context, rec Record) error {
	key := normalizeProvider(rec.Provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	rec.Provider = key
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = f.now().UTC()
	}

	return f.mutatePayload(ctx, func(payload *fileCredentialsPayload) error {
		if payload.Records == nil {
			payload.Records = make(map[string]Record)
		}
		if cur, ok := payload.Records[key]; ok && rec.WriteSeq <= cur.WriteSeq {
			rec.WriteSeq = cur.WriteSeq + 1
		}
		if tomb, ok := payload.Tombstones[key]; ok {
			if rec.WriteSeq <= tomb.WriteSeq {
				rec.WriteSeq = tomb.WriteSeq + 1
			}
			delete(payload.Tombstones, key)
		}
		payload.Records[key] = rec
		return nil
	})
}

func (f *FileStore) SetActiveRecord(ctx context.Context, rec Record) error {
	return f.setActiveRecordWithMeta(ctx, rec, fileActiveMeta{})
}

func (f *FileStore) setActiveRecordWithMeta(ctx context.Context, rec Record, meta fileActiveMeta) error {
	key := normalizeProvider(rec.Provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	rec.Provider = key
	if IsNonAIRecord(rec) {
		return fmt.Errorf("%w: %q", ErrNonAIProvider, key)
	}
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = f.now().UTC()
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = meta.UpdatedAt
	}

	return f.mutatePayload(ctx, func(payload *fileCredentialsPayload) error {
		if payload.Records == nil {
			payload.Records = make(map[string]Record)
		}
		if cur, ok := payload.Records[key]; ok && rec.WriteSeq <= cur.WriteSeq {
			rec.WriteSeq = cur.WriteSeq + 1
		}
		if tomb, ok := payload.Tombstones[key]; ok {
			if rec.WriteSeq <= tomb.WriteSeq {
				rec.WriteSeq = tomb.WriteSeq + 1
			}
			delete(payload.Tombstones, key)
		}
		if meta.Seq <= payload.ActiveSeq {
			meta.Seq = payload.ActiveSeq + 1
		}
		payload.Records[key] = rec
		payload.ActiveProvider = key
		payload.ActiveUpdatedAt = meta.UpdatedAt
		payload.ActiveSeq = meta.Seq
		payload.ActiveWriteID = meta.WriteID
		payload.ActiveSupersedesKeyring = meta.SupersedesKeyring
		return nil
	})
}

var beforeFileCrossProcessLock func()

func (f *FileStore) mutatePayload(ctx context.Context, update func(payload *fileCredentialsPayload) error) error {
	if f.goos == osWindows {
		return ErrWindowsFileFallbackUnsupported
	}
	if strings.TrimSpace(f.path) == "" {
		return errors.New("credentials file path cannot be empty")
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	if beforeFileCrossProcessLock != nil {
		beforeFileCrossProcessLock()
	}
	unlockProc, err := lockFileCrossProcess(f.path)
	if err != nil {
		return err
	}
	defer unlockProc()

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	payload, err := f.loadOrEmptyLocked()
	if err != nil {
		return err
	}
	if err := update(&payload); err != nil {
		return err
	}
	return f.saveLocked(payload)
}

func (f *FileStore) lockExclusive() (func(), error) {
	if f.goos == osWindows {
		return nil, ErrWindowsFileFallbackUnsupported
	}
	if strings.TrimSpace(f.path) == "" {
		return nil, errors.New("credentials file path cannot be empty")
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	f.mu.Lock()
	unlockProc, err := lockFileCrossProcess(f.path)
	if err != nil {
		f.mu.Unlock()
		pathMu.Unlock()
		return nil, err
	}
	return func() {
		unlockProc()
		f.mu.Unlock()
		pathMu.Unlock()
	}, nil
}

func (f *FileStore) Delete(_ context.Context, provider string) error {
	return f.deleteWithActivePolicy(provider, true)
}

func (f *FileStore) deleteWithActivePolicy(provider string, stampClear bool) error {
	key := normalizeProvider(provider)
	if key == "" {
		if f.goos == osWindows {
			return ErrWindowsFileFallbackUnsupported
		}
		return nil
	}
	unlock, err := f.lockExclusive()
	if err != nil {
		return err
	}
	defer unlock()
	return f.deleteWithActivePolicyUnlocked(key, stampClear, 0)
}

func (f *FileStore) deleteWithActivePolicyUnlocked(key string, stampClear bool, clearSeq uint64) error {
	if key == "" {
		return nil
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_, exists := payload.Records[key]
	wasActive := normalizeProvider(payload.ActiveProvider) == key
	_, hasTomb := payload.Tombstones[key]
	if !exists && !wasActive && !hasTomb {
		return nil
	}
	delete(payload.Records, key)
	delete(payload.Tombstones, key)
	if wasActive {
		payload.ActiveProvider = ""
		payload.ActiveWriteID = ""
		payload.ActiveSupersedesKeyring = false
		if stampClear {
			payload.ActiveUpdatedAt = f.now().UTC()
			if clearSeq <= payload.ActiveSeq {
				clearSeq = payload.ActiveSeq + 1
			}
			payload.ActiveSeq = clearSeq
		} else {
			payload.ActiveUpdatedAt = time.Time{}
			payload.ActiveSeq = 0
		}
	}
	return f.saveLocked(payload)
}

func (f *FileStore) List(_ context.Context) ([]RedactedStatus, error) {
	if f.goos == osWindows {
		return nil, ErrWindowsFileFallbackUnsupported
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(payload.Records))
	for name := range payload.Records {
		names = append(names, name)
	}
	sort.Strings(names)

	now := f.now().UTC()
	out := make([]RedactedStatus, 0, len(names))
	for _, name := range names {
		out = append(out, payload.Records[name].Redacted(now))
	}
	return out, nil
}

func (f *FileStore) GetActive(_ context.Context) (string, error) {
	p, _, _, err := f.getActiveMeta()
	return p, err
}

func (f *FileStore) hasAIState() (bool, error) {
	if f.goos == osWindows {
		return false, ErrWindowsFileFallbackUnsupported
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if active := normalizeProvider(payload.ActiveProvider); active != "" && !IsNonAIProvider(active) {
		return true, nil
	}
	for _, rec := range payload.Records {
		if !IsNonAIRecord(rec) {
			return true, nil
		}
	}
	return false, nil
}

func (f *FileStore) statusSnapshot() (records []Record, active string, activeTS time.Time, activeSeq uint64, err error) {
	if f.goos == osWindows {
		return nil, "", time.Time{}, 0, ErrWindowsFileFallbackUnsupported
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.statusSnapshotUnlocked()
}

func (f *FileStore) statusSnapshotUnlocked() (records []Record, active string, activeTS time.Time, activeSeq uint64, err error) {
	snap, err := f.snapshotFullUnlocked()
	if err != nil {
		return nil, "", time.Time{}, 0, err
	}
	return snap.Records, snap.Active.Provider, snap.Active.UpdatedAt, snap.Active.Seq, nil
}

func (f *FileStore) snapshotFullUnlocked() (fileSnapshot, error) {
	payload, loadErr := f.loadLocked()
	if loadErr != nil {
		if errors.Is(loadErr, os.ErrNotExist) {
			return fileSnapshot{}, nil
		}
		return fileSnapshot{}, loadErr
	}
	names := make([]string, 0, len(payload.Records))
	for name := range payload.Records {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]Record, 0, len(names))
	for _, name := range names {
		out = append(out, payload.Records[name])
	}
	var tombs map[string]fileTombstone
	if len(payload.Tombstones) > 0 {
		tombs = make(map[string]fileTombstone, len(payload.Tombstones))
		for k, v := range payload.Tombstones {
			tombs[k] = v
		}
	}
	return fileSnapshot{
		Records:    out,
		Tombstones: tombs,
		Active: fileActiveMeta{
			Provider:          normalizeProvider(payload.ActiveProvider),
			UpdatedAt:         payload.ActiveUpdatedAt,
			Seq:               payload.ActiveSeq,
			WriteID:           payload.ActiveWriteID,
			SupersedesKeyring: payload.ActiveSupersedesKeyring,
		},
	}, nil
}

func (f *FileStore) getActiveMeta() (string, time.Time, uint64, error) {
	meta, err := f.getActiveMetaFull()
	if err != nil {
		return "", time.Time{}, 0, err
	}
	return meta.Provider, meta.UpdatedAt, meta.Seq, nil
}

func (f *FileStore) getActiveMetaFull() (fileActiveMeta, error) {
	if f.goos == osWindows {
		return fileActiveMeta{}, ErrWindowsFileFallbackUnsupported
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.getActiveMetaFullUnlocked()
}

func (f *FileStore) getActiveMetaFullUnlocked() (fileActiveMeta, error) {
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileActiveMeta{}, nil
		}
		return fileActiveMeta{}, err
	}
	return fileActiveMeta{
		Provider:          normalizeProvider(payload.ActiveProvider),
		UpdatedAt:         payload.ActiveUpdatedAt,
		Seq:               payload.ActiveSeq,
		WriteID:           payload.ActiveWriteID,
		SupersedesKeyring: payload.ActiveSupersedesKeyring,
	}, nil
}

func (f *FileStore) getActiveMetaHint() (uint64, string) {
	if f.goos == osWindows || strings.TrimSpace(f.path) == "" {
		return 0, ""
	}
	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return 0, ""
	}
	meta, err := f.getActiveMetaFull()
	if err != nil {
		return 0, ""
	}
	return meta.Seq, meta.WriteID
}

func (f *FileStore) SetActive(ctx context.Context, provider string) error {
	return f.setActiveWithMeta(ctx, fileActiveMeta{Provider: provider})
}

func (f *FileStore) setActiveWithMeta(ctx context.Context, meta fileActiveMeta) error {
	key := normalizeProvider(meta.Provider)
	if IsNonAIProvider(key) {
		return fmt.Errorf("%w: %q", ErrNonAIProvider, key)
	}
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = f.now().UTC()
	}
	return f.mutatePayload(ctx, func(payload *fileCredentialsPayload) error {
		if key != "" {
			if existing, ok := payload.Records[key]; ok && IsNonAIRecord(existing) {
				return fmt.Errorf("%w: %q", ErrNonAIProvider, key)
			}
		}
		if meta.Seq <= payload.ActiveSeq {
			meta.Seq = payload.ActiveSeq + 1
		}
		payload.ActiveProvider = key
		payload.ActiveUpdatedAt = meta.UpdatedAt
		payload.ActiveSeq = meta.Seq
		payload.ActiveWriteID = meta.WriteID
		payload.ActiveSupersedesKeyring = meta.SupersedesKeyring
		return nil
	})
}

func (f *FileStore) clearActiveIfExists(ts time.Time, seq, obsFileSeq uint64, obsFileWriteID string) error {
	if f.goos == osWindows {
		return nil
	}
	if strings.TrimSpace(f.path) == "" {
		return nil
	}
	pathMu := lockForFilePath(f.path)
	pathMu.Lock()
	defer pathMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, statErr := os.Lstat(f.path); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	unlockProc, err := lockFileCrossProcess(f.path)
	if err != nil {
		return err
	}
	defer unlockProc()

	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if payload.ActiveSeq != obsFileSeq || payload.ActiveWriteID != obsFileWriteID {
		return nil
	}
	if normalizeProvider(payload.ActiveProvider) == "" && !payload.ActiveUpdatedAt.IsZero() && payload.ActiveSeq >= seq {
		return nil
	}
	if ts.IsZero() {
		ts = f.now().UTC()
	}
	if seq <= payload.ActiveSeq {
		seq = payload.ActiveSeq + 1
	}
	payload.ActiveProvider = ""
	payload.ActiveUpdatedAt = ts
	payload.ActiveSeq = seq
	payload.ActiveWriteID = ""
	payload.ActiveSupersedesKeyring = false
	return f.saveLocked(payload)
}

func (f *FileStore) loadOrEmptyLocked() (fileCredentialsPayload, error) {
	payload, err := f.loadLocked()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileCredentialsPayload{Records: make(map[string]Record)}, nil
		}
		return fileCredentialsPayload{}, err
	}
	return payload, nil
}

func (f *FileStore) loadLocked() (fileCredentialsPayload, error) {
	if strings.TrimSpace(f.path) == "" {
		return fileCredentialsPayload{}, errors.New("credentials file path cannot be empty")
	}
	info, lstatErr := os.Lstat(f.path)
	if lstatErr != nil {
		return fileCredentialsPayload{}, lstatErr
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fileCredentialsPayload{}, fmt.Errorf("refusing symlink credentials file %s", f.path)
	}
	if !info.Mode().IsRegular() {
		return fileCredentialsPayload{}, fmt.Errorf("credentials path %s is not a regular file", f.path)
	}
	data, err := os.ReadFile(f.path)
	if err != nil {
		return fileCredentialsPayload{}, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return fileCredentialsPayload{Records: make(map[string]Record)}, nil
	}
	var payload fileCredentialsPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return fileCredentialsPayload{}, fmt.Errorf("parse credentials file %s: %w", f.path, err)
	}
	if payload.Records == nil {
		payload.Records = make(map[string]Record)
	}
	return payload, nil
}

func (f *FileStore) saveLocked(payload fileCredentialsPayload) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	data = append(data, '\n')
	return WriteFileAtomic(f.path, data)
}

// StageFileAtomic prepares dir (0700), writes data to a new 0600 temporary
// file in dir, fsyncs and closes it, and returns the staged temp path. The
// caller is responsible for renaming or removing the returned temp file.
func StageFileAtomic(dir string, data []byte) (string, error) {
	if err := MkdirAllDurable(dir, 0o700); err != nil {
		return "", fmt.Errorf("prepare credentials directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary credentials file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("set permissions on temporary credentials file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temporary credentials file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temporary credentials file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temporary credentials file: %w", err)
	}
	cleanup = false
	return tmpPath, nil
}

// WriteFileAtomic durably writes data to path with 0600 permissions using a
// same-directory temp file, fsync, atomic rename, and parent-directory fsync.
func WriteFileAtomic(path string, data []byte) error {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	tmpPath, err := StageFileAtomic(dir, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cleanPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace credentials file %s: %w", cleanPath, err)
	}
	if err := SyncDir(dir); err != nil {
		return fmt.Errorf("sync credentials directory %s: %w", dir, err)
	}
	return nil
}

// MkdirAllDurable creates any missing directory components with perm, applies
// os.Chmod strictly to directories it creates (preserving permissions on
// pre-existing parent directories), and fsyncs each parent directory on Unix.
func MkdirAllDurable(dir string, perm os.FileMode) error {
	cleanDir := filepath.Clean(dir)
	if cleanDir == "" || cleanDir == "." {
		return nil
	}
	var toCreate []string
	cur := cleanDir
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s exists and is not a directory", cur)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat directory %s: %w", cur, err)
		}
		toCreate = append(toCreate, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(toCreate) - 1; i >= 0; i-- {
		d := toCreate[i]
		if err := os.Mkdir(d, perm); err != nil {
			if errors.Is(err, os.ErrExist) {
				if info, statErr := os.Stat(d); statErr != nil || !info.IsDir() {
					return fmt.Errorf("directory %s exists and is not a directory: %w", d, err)
				}
				continue
			}
			return fmt.Errorf("create directory %s: %w", d, err)
		}
		if runtime.GOOS != osWindows {
			if err := os.Chmod(d, perm); err != nil {
				return fmt.Errorf("set permissions on directory %s: %w", d, err)
			}
		}
		if err := SyncDir(filepath.Dir(d)); err != nil {
			return fmt.Errorf("sync parent directory for %s: %w", d, err)
		}
	}
	return nil
}

// SyncDir fsyncs dir on Unix platforms so directory entry renames and creations
// are durable across crashes.
func SyncDir(dir string) error {
	if runtime.GOOS == osWindows || strings.TrimSpace(dir) == "" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
