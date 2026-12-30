package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/google/uuid"
)

// Reserved provider keys across Wave 1-3 AI backends and non-AI connections.
const (
	ProviderChatGPT    = "chatgpt"
	ProviderOpenRouter = "openrouter"
	ProviderOpenAI     = "openai"
	ProviderAnthropic  = "anthropic"
	ProviderGemini     = "gemini"
	ProviderOllama     = "ollama"
	ProviderLMStudio   = "lmstudio"
	ProviderAgyCLI     = "agy-cli"
	ProviderMonarch    = "monarch"
)

// IsNonAIProvider reports whether provider belongs to a non-AI connection (such as Monarch)
// that shares the credential store without participating in AI active-provider selection.
func IsNonAIProvider(provider string) bool {
	return normalizeProvider(provider) == ProviderMonarch
}

// IsNonAIRecord reports whether rec belongs to a non-AI connection (such as a
// Monarch session cookie) that must not participate in AI provider selection.
func IsNonAIRecord(rec Record) bool {
	return isNonAIEntry(rec.Provider, rec.Kind)
}

func isNonAIEntry(provider string, kind AuthKind) bool {
	return kind == KindSessionCookie || IsNonAIProvider(provider)
}

// Store backend names reported by StoreInfo and `itemize auth status`.
const (
	BackendKeyring     = "keyring"
	BackendFile        = "file"
	BackendUnsupported = "unsupported"
)

// Environment variables controlling credential store behavior.
const (
	EnvDisableKeychain = "ITEMIZE_DISABLE_KEYCHAIN"
	EnvCredentialsFile = "ITEMIZE_CREDENTIALS_FILE"
	EnvAuthDir         = "ITEMIZE_AUTH_DIR"
)

// ErrNotFound indicates that no credential exists for the requested provider.
var ErrNotFound = errors.New("credential not found")

// ErrNonAIProvider indicates an attempt to activate a non-AI credential (such as Monarch)
// as the active AI categorizer provider.
var ErrNonAIProvider = errors.New("non-AI credential cannot be set as active AI provider")

// ErrCredentialExpired indicates a stored credential has passed its expiration time
// and cannot be activated without re-authenticating.
var ErrCredentialExpired = errors.New("stored credential has expired; re-authenticate first")

// ErrCredentialMissingSecret indicates a stored non-local credential has no secret
// (API key or OAuth token) and cannot be activated without re-authenticating.
var ErrCredentialMissingSecret = errors.New("stored credential has no secret; re-authenticate first")

// ErrLocalModelRequired indicates a local provider (ollama/lmstudio) requires a
// non-empty model name and cannot be cleared to empty.
var ErrLocalModelRequired = errors.New("local provider requires a non-empty model name")

// FallbackCleanupError indicates the credential was saved to the OS keyring,
// but retiring the superseded fallback file copy failed (for example, due to a
// malformed or read-only fallback file). Callers may treat the save as
// committed while surfacing the cleanup warning so subsequent reads aren't
// blocked silently.
type FallbackCleanupError struct {
	Provider string
	Err      error
}

func (e *FallbackCleanupError) Error() string {
	return fmt.Sprintf("saved credential for %q in keyring, but failed to retire superseded fallback file copy: %v", e.Provider, e.Err)
}

func (e *FallbackCleanupError) Unwrap() error {
	return e.Err
}

// IsFallbackCleanupError reports whether err represents a committed keyring
// save whose superseded fallback-file cleanup failed.
func IsFallbackCleanupError(err error) bool {
	var cleanupErr *FallbackCleanupError
	return errors.As(err, &cleanupErr)
}

const (
	keyringIndexUser      = "index"
	keyringActiveUser     = "active"
	keyringProviderPrefix = "provider:"
	osWindows             = "windows"
)

// Record stores a provider credential and associated non-secret metadata.
type Record struct {
	Provider            string    `json:"provider"`
	Kind                AuthKind  `json:"kind"`
	AccessToken         string    `json:"access_token,omitempty"`
	RefreshToken        string    `json:"refresh_token,omitempty"`
	APIKey              string    `json:"api_key,omitempty"`
	SessionCookie       string    `json:"session_cookie,omitempty"`
	ClientID            string    `json:"client_id,omitempty"`
	Scopes              []string  `json:"scopes,omitempty"`
	Model               string    `json:"model,omitempty"`
	BaseURL             string    `json:"base_url,omitempty"`
	ExpiresAt           time.Time `json:"expires_at,omitzero"`
	UpdatedAt           time.Time `json:"updated_at,omitzero"`
	WrittenAt           time.Time `json:"written_at,omitzero"`
	WriteSeq            uint64    `json:"write_seq,omitempty"`
	WriteID             string    `json:"write_id,omitempty"`
	SupersedesKeyring   bool      `json:"supersedes_keyring,omitempty"`
	ObservedFileWriteID string    `json:"observed_file_write_id,omitempty"`
}

// LogValue implements slog.LogValuer so secret fields are always redacted if a Record is logged.
func (r Record) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("provider", normalizeProvider(r.Provider)),
		slog.String("kind", string(r.Kind)),
		slog.Bool("has_secret", r.HasSecret()),
		slog.String("model", strings.TrimSpace(r.Model)),
		slog.String("base_url", sanitizeBaseURL(r.BaseURL)),
	)
}

// String implements fmt.Stringer without exposing secret values.
func (r Record) String() string {
	return fmt.Sprintf("Record{provider:%q, kind:%q, has_secret:%t, model:%q}", normalizeProvider(r.Provider), r.Kind, r.HasSecret(), strings.TrimSpace(r.Model))
}

// HasSecret reports whether the record carries an API key, OAuth token, or session cookie.
func (r Record) HasSecret() bool {
	return strings.TrimSpace(r.AccessToken) != "" ||
		strings.TrimSpace(r.RefreshToken) != "" ||
		strings.TrimSpace(r.APIKey) != "" ||
		strings.TrimSpace(r.SessionCookie) != ""
}

// CanRefresh reports whether r carries OAuth PKCE refresh credentials capable
// of minting a fresh access token on demand after ExpiresAt passes.
func (r Record) CanRefresh() bool {
	return r.Kind == KindOAuthPKCE &&
		strings.TrimSpace(r.RefreshToken) != "" &&
		strings.TrimSpace(r.ClientID) != ""
}

// IsExpired reports whether r has passed ExpiresAt and cannot refresh itself.
func (r Record) IsExpired(now time.Time) bool {
	return !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now) && !r.CanRefresh()
}

// Redacted returns a secret-free summary of r suitable for CLI/API/JSON output.
func (r Record) Redacted(now time.Time) RedactedStatus {
	expired := r.IsExpired(now)
	var scopes []string
	if len(r.Scopes) > 0 {
		scopes = append([]string(nil), r.Scopes...)
	}
	return RedactedStatus{
		Provider:  normalizeProvider(r.Provider),
		Kind:      r.Kind,
		HasSecret: r.HasSecret(),
		Model:     strings.TrimSpace(r.Model),
		BaseURL:   sanitizeBaseURL(r.BaseURL),
		ExpiresAt: r.ExpiresAt,
		Expired:   expired,
		UpdatedAt: r.UpdatedAt,
		Scopes:    scopes,
	}
}

func sanitizeBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid endpoint>"
	}
	cleaned := url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
	}
	return cleaned.String()
}

// IsNonAI reports whether this redacted credential status belongs to a non-AI
// connection (such as a Monarch session cookie).
func (s RedactedStatus) IsNonAI() bool {
	return isNonAIEntry(s.Provider, s.Kind)
}

// StoreInfo describes the credential store backend actively in use.
type StoreInfo struct {
	Backend string `json:"backend"`
	Path    string `json:"path,omitempty"`
}

// Store defines Itemize's local credential persistence contract.
type Store interface {
	Get(ctx context.Context, provider string) (*Record, error)
	GetWithInfo(ctx context.Context, provider string) (*Record, StoreInfo, error)
	Set(ctx context.Context, rec Record) error
	Delete(ctx context.Context, provider string) error
	List(ctx context.Context) ([]RedactedStatus, error)
	GetActive(ctx context.Context) (string, error)
	SetActiveRecord(ctx context.Context, rec Record) error
	ActivateExisting(ctx context.Context, provider string, model *string) (Record, error)
	UpdateExisting(ctx context.Context, provider string, update func(current Record) (Record, error)) (Record, error)
	StatusSnapshot(ctx context.Context) (StoreInfo, []RedactedStatus, string, error)
	BackendName() string
	Info(ctx context.Context) StoreInfo
	// ConfiguredFilePath returns the store's static configured file path (if any)
	// without probing the OS keyring or performing I/O.
	ConfiguredFilePath() string
}

// StoreOptions configures DefaultStore / NewStore behavior for production and tests.
type StoreOptions struct {
	Keyring         Keyring
	FilePath        string
	KeyringLockPath string
	Logger          *slog.Logger
	WarnWriter      io.Writer
	DisableKeychain bool
	ForceFile       bool
	GOOS            string
	Now             func() time.Time
}

type keyringIndex struct {
	ActiveProvider string   `json:"active_provider,omitempty"`
	Providers      []string `json:"providers,omitempty"`
}

type keyringActiveRecord struct {
	Provider                  string    `json:"provider"`
	UpdatedAt                 time.Time `json:"updated_at,omitzero"`
	ActiveSeq                 uint64    `json:"active_seq,omitempty"`
	ObservedFileActiveWriteID string    `json:"observed_file_active_write_id,omitempty"`
}

var (
	processWarnMu    sync.Mutex
	processWarnPaths = make(map[string]bool)
	keyringIndexMu   sync.Mutex
)

// DefaultStore returns the production Store using OS keyring first with
// transparent 0600 JSON file fallback on macOS and Linux.
func DefaultStore(logger *slog.Logger) Store {
	filePath, err := DefaultCredentialsPath()
	if err != nil && logger != nil {
		logger.Debug("failed to resolve default credentials path", "error", err)
	}
	disableKeychain := strings.TrimSpace(os.Getenv(EnvDisableKeychain)) == "1"
	hasExplicitFile := strings.TrimSpace(os.Getenv(EnvCredentialsFile)) != ""

	return NewStore(StoreOptions{
		Keyring:         newZalandoKeyring(),
		FilePath:        filePath,
		KeyringLockPath: defaultKeyringLockPath(),
		Logger:          logger,
		WarnWriter:      os.Stderr,
		DisableKeychain: disableKeychain,
		ForceFile:       disableKeychain || hasExplicitFile,
		GOOS:            runtime.GOOS,
		Now:             time.Now,
	})
}

func defaultKeyringLockPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("itemize-keyring-%d", os.Getuid()))
}

// NewStore builds a Store with the supplied options.
func NewStore(opts StoreOptions) Store {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	warnWriter := opts.WarnWriter
	if warnWriter == nil {
		warnWriter = os.Stderr
	}
	filePath := strings.TrimSpace(opts.FilePath)
	if filePath == "" {
		if resolved, err := DefaultCredentialsPath(); err == nil {
			filePath = resolved
		}
	}
	if filePath != "" {
		filePath = filepath.Clean(filePath)
	}
	var fs *FileStore
	if filePath != "" {
		fs = newFileStoreWithOS(filePath, goos)
		fs.now = nowFn
	}
	return &fallbackStore{
		keyring:         opts.Keyring,
		file:            fs,
		filePath:        filePath,
		keyringLockPath: strings.TrimSpace(opts.KeyringLockPath),
		logger:          opts.Logger,
		warnWriter:      warnWriter,
		disableKeychain: opts.DisableKeychain,
		forceFile:       opts.ForceFile || opts.Keyring == nil,
		goos:            goos,
		now:             nowFn,
	}
}

type fallbackStore struct {
	mu              sync.Mutex
	keyring         Keyring
	file            *FileStore
	filePath        string
	keyringLockPath string
	logger          *slog.Logger
	warnWriter      io.Writer
	disableKeychain bool
	forceFile       bool
	goos            string
	now             func() time.Time
	usedFile        bool
	warnOnce        sync.Once
}

func (s *fallbackStore) lockKeyringShared() (func(), error) {
	keyringIndexMu.Lock()
	if s.keyringLockPath == "" {
		return func() { keyringIndexMu.Unlock() }, nil
	}
	unlockProc, err := procguard.LockSidecar(s.keyringLockPath, ensureCredsDir)
	if err != nil {
		keyringIndexMu.Unlock()
		return nil, err
	}
	return func() {
		unlockProc()
		keyringIndexMu.Unlock()
	}, nil
}

func (s *fallbackStore) BackendName() string {
	return s.Info(context.Background()).Backend
}

func (s *fallbackStore) ConfiguredFilePath() string {
	return s.filePath
}

func (s *fallbackStore) Info(_ context.Context) StoreInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *fallbackStore) infoLocked() StoreInfo {
	if s.goos == osWindows {
		if s.forceFile || s.disableKeychain || s.keyring == nil {
			return StoreInfo{Backend: BackendUnsupported}
		}
		return StoreInfo{Backend: BackendKeyring}
	}

	if s.forceFile || s.disableKeychain || s.keyring == nil {
		return StoreInfo{Backend: BackendFile, Path: s.filePath}
	}
	_, err := s.keyring.Get(ServiceName, keyringIndexUser)
	krHealthy := err == nil || errors.Is(err, ErrKeyringNotFound)
	return s.infoFromKeyringHealthLocked(krHealthy)
}

func (s *fallbackStore) infoFromKeyringHealthLocked(krHealthy bool) StoreInfo {
	if s.goos == osWindows {
		if s.forceFile || s.disableKeychain || s.keyring == nil {
			return StoreInfo{Backend: BackendUnsupported}
		}
		return StoreInfo{Backend: BackendKeyring}
	}
	if s.forceFile || s.disableKeychain || s.keyring == nil {
		return StoreInfo{Backend: BackendFile, Path: s.filePath}
	}
	if !krHealthy {
		return StoreInfo{Backend: BackendFile, Path: s.filePath}
	}
	if s.usedFile {
		if s.file != nil {
			if has, fErr := s.file.hasAIState(); fErr == nil && !has {
				s.usedFile = false
				return StoreInfo{Backend: BackendKeyring}
			}
		}
		return StoreInfo{Backend: BackendFile, Path: s.filePath}
	}
	return StoreInfo{Backend: BackendKeyring}
}

func (s *fallbackStore) StatusSnapshot(_ context.Context) (StoreInfo, []RedactedStatus, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.shouldUseFileDirectLocked() {
		info := s.infoFromKeyringHealthLocked(false)
		creds, active, err := s.fileStatusSnapshotLocked()
		if err != nil {
			return StoreInfo{}, nil, "", err
		}
		return info, creds, active, nil
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		creds, active, err := s.fileStatusSnapshotLocked()
		if err != nil {
			return StoreInfo{}, nil, "", err
		}
		return s.infoFromKeyringHealthLocked(false), creds, active, nil
	}

	byProvider, itemErrs, listErr, decodeErr := s.readKeyringListLocked()
	krActive, krTS, krSeq, krObsFileID, legacyActive, krActErr := s.readKeyringActiveStateLocked()

	var fileSnap fileSnapshot
	var fileErr error
	if decodeErr == nil {
		if fileExists, statErr := s.fileExistsOrErr(); statErr != nil {
			fileErr = statErr
		} else if fileExists {
			unlockFile, lockFileErr := s.file.lockExclusive()
			if lockFileErr != nil {
				fileErr = lockFileErr
			} else {
				fileSnap, fileErr = s.file.snapshotFullUnlocked()
				unlockFile()
			}
		} else if s.goos == osWindows && (listErr != nil || len(itemErrs) > 0 || (krActErr != nil && !errors.Is(krActErr, ErrKeyringNotFound))) {
			unlockShared()
			return StoreInfo{}, nil, "", ErrWindowsFileFallbackUnsupported
		}
	}
	if decodeErr == nil && listErr == nil && fileErr == nil && len(fileSnap.Tombstones) > 0 {
		for prov, tomb := range fileSnap.Tombstones {
			if krRec, exists := byProvider[prov]; exists && tombstoneMasksKeyring(tomb, krRec) {
				s.reconcileTombstonedKeyringLocked(prov)
				delete(byProvider, prov)
			}
		}
	}
	unlockShared()

	if decodeErr != nil {
		return StoreInfo{}, nil, "", decodeErr
	}
	if listErr == nil && fileErr != nil {
		return StoreInfo{}, nil, "", fileErr
	}

	krHealthy := listErr == nil && len(itemErrs) == 0 && (krActErr == nil || errors.Is(krActErr, ErrKeyringNotFound))
	info := s.infoFromKeyringHealthLocked(krHealthy)

	var creds []RedactedStatus
	now := s.now().UTC()
	if listErr != nil {
		if fileErr != nil {
			return StoreInfo{}, nil, "", fileErr
		}
		creds = make([]RedactedStatus, 0, len(fileSnap.Records))
		for _, rec := range fileSnap.Records {
			creds = append(creds, rec.Redacted(now))
		}
	} else {
		creds = s.mergeAndSortListLocked(byProvider, fileSnap.Records, now)
		if err := firstUncoveredItemErr(itemErrs, byProvider, fileSnap.Tombstones); err != nil {
			return StoreInfo{}, nil, "", err
		}
	}

	active, err := s.resolveActiveFromFileValuesLocked(krActive, krTS, krSeq, krObsFileID, legacyActive, krActErr, fileSnap.Active, fileErr)
	if err != nil {
		return StoreInfo{}, nil, "", err
	}
	return info, creds, active, nil
}

func (s *fallbackStore) fileStatusSnapshotLocked() ([]RedactedStatus, string, error) {
	if s.goos == osWindows {
		return nil, "", ErrWindowsFileFallbackUnsupported
	}
	if s.file == nil {
		return nil, "", nil
	}
	fileRecords, active, err := s.file.statusSnapshot()
	if err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	creds := make([]RedactedStatus, 0, len(fileRecords))
	for _, rec := range fileRecords {
		creds = append(creds, rec.Redacted(now))
	}
	return creds, active, nil
}

func (s *fallbackStore) Get(ctx context.Context, provider string) (*Record, error) {
	rec, _, err := s.GetWithInfo(ctx, provider)
	return rec, err
}

func (s *fallbackStore) GetWithInfo(ctx context.Context, provider string) (*Record, StoreInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getWithInfoLocked(ctx, provider)
}

func (s *fallbackStore) getWithInfoLocked(ctx context.Context, provider string) (*Record, StoreInfo, error) {
	key := normalizeProvider(provider)
	if key == "" {
		return nil, StoreInfo{}, ErrNotFound
	}
	if s.shouldUseFileDirectLocked() {
		return s.getFromFileWithInfoLocked(ctx, key)
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		return s.getFromFileWithInfoLocked(ctx, key)
	}
	rec, info, _, _, fallbackToFile, err := s.readRecordUnderKeyringLockLocked(key, false)
	unlockShared()
	if fallbackToFile {
		return s.getFromFileWithInfoLocked(ctx, key)
	}
	return rec, info, err
}

// readRecordUnderKeyringLockLocked reads the authoritative record for key while
// the caller holds both s.mu and lockKeyringShared(). When fileAlreadyLocked is
// true, the caller also holds s.file.lockExclusive() and retains it past return
// so concurrent FileStore writers cannot interleave before commit/retire.
// When keyring reads fail with a non-NotFound error, fallbackToFile is true and
// prevGetErr carries the keyring error so the caller can release locks and fall
// back to file storage.
func (s *fallbackStore) readRecordUnderKeyringLockLocked(key string, fileAlreadyLocked bool) (rec *Record, info StoreInfo, prevRaw string, prevGetErr error, fallbackToFile bool, err error) {
	raw, getErr := s.keyring.Get(ServiceName, providerKeyringUser(key))
	if getErr == nil {
		var krRec Record
		if unmarshalErr := json.Unmarshal([]byte(raw), &krRec); unmarshalErr != nil {
			return nil, StoreInfo{}, raw, nil, false, fmt.Errorf("decode keyring credential for %q: %w", key, unmarshalErr)
		}
		fileExists, statErr := s.fileExistsOrErr()
		if statErr != nil {
			return nil, StoreInfo{}, raw, nil, false, statErr
		}
		if fileExists {
			var unlockFile func()
			if !fileAlreadyLocked {
				var fLockErr error
				unlockFile, fLockErr = s.file.lockExclusive()
				if fLockErr != nil {
					return nil, StoreInfo{}, raw, nil, false, fLockErr
				}
			}
			fileRec, fileTomb, fileErr := s.file.getRecordAndTombstoneUnlocked(key)
			if unlockFile != nil {
				unlockFile()
			}
			if fileErr != nil {
				return nil, StoreInfo{}, raw, nil, false, fileErr
			}
			if fileTomb != nil && tombstoneMasksKeyring(*fileTomb, krRec) {
				s.reconcileTombstonedKeyringWithFileLockLocked(key, fileAlreadyLocked)
				return nil, StoreInfo{}, "", ErrKeyringNotFound, false, ErrNotFound
			}
			if fileRec != nil && fileRecordBeatsKeyring(*fileRec, krRec) {
				return fileRec, StoreInfo{Backend: BackendFile, Path: s.filePath}, raw, nil, false, nil
			}
		}
		return &krRec, StoreInfo{Backend: BackendKeyring}, raw, nil, false, nil
	}
	if errors.Is(getErr, ErrKeyringNotFound) {
		fileExists, statErr := s.fileExistsOrErr()
		if statErr != nil {
			return nil, StoreInfo{}, "", getErr, false, statErr
		}
		if fileExists {
			var unlockFile func()
			if !fileAlreadyLocked {
				var fLockErr error
				unlockFile, fLockErr = s.file.lockExclusive()
				if fLockErr != nil {
					return nil, StoreInfo{}, "", getErr, false, fLockErr
				}
			}
			fileRec, fileTomb, fileErr := s.file.getRecordAndTombstoneUnlocked(key)
			if fileErr == nil && fileRec == nil && fileTomb != nil {
				_ = s.file.clearTombstoneUnlocked(key)
			}
			if unlockFile != nil {
				unlockFile()
			}
			if fileErr != nil {
				return nil, StoreInfo{}, "", getErr, false, fileErr
			}
			if fileRec != nil {
				return fileRec, StoreInfo{Backend: BackendFile, Path: s.filePath}, "", getErr, false, nil
			}
			return nil, StoreInfo{}, "", getErr, false, ErrNotFound
		}
		return nil, StoreInfo{}, "", getErr, false, ErrNotFound
	}
	return nil, StoreInfo{}, "", getErr, true, nil
}

func (s *fallbackStore) Set(ctx context.Context, rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setLocked(ctx, rec)
}

func (s *fallbackStore) setLocked(ctx context.Context, rec Record) error {
	key := normalizeProvider(rec.Provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	rec.Provider = key
	now := s.now().UTC()
	rec.WrittenAt = now
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	rec.WriteID = uuid.NewString()
	rec.SupersedesKeyring = false
	rec.ObservedFileWriteID = ""

	if s.shouldUseFileDirectLocked() {
		rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", ErrKeyringNotFound)
		return s.writeRecordToFileLocked(ctx, rec, errors.New("keyring disabled"))
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", lockErr)
		rec.SupersedesKeyring = true
		return s.writeRecordToFileLocked(ctx, rec, lockErr)
	}
	prevRaw, prevGetErr := s.keyring.Get(ServiceName, providerKeyringUser(key))
	if prevGetErr != nil && !errors.Is(prevGetErr, ErrKeyringNotFound) {
		unlockShared()
		rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", prevGetErr)
		rec.SupersedesKeyring = true
		return s.writeRecordToFileLocked(ctx, rec, prevGetErr)
	}

	_, err := s.commitRecordUnderKeyringLockLocked(ctx, key, rec, prevRaw, prevGetErr, false, unlockShared)
	return err
}

// UpdateExisting atomically reads the stored credential for provider, passes it
// to update under the store, keyring, and file locks, and persists the updated
// record without changing the active provider.
// WHY: Holding the same s.mu -> lockKeyringShared -> file.lockExclusive lock
// hierarchy as ActivateExisting prevents TOCTOU races between ChatGPT SIWC
// token refreshes and concurrent model edits or re-logins.
func (s *fallbackStore) UpdateExisting(ctx context.Context, provider string, update func(current Record) (Record, error)) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Record{}, err
		}
	}

	key := normalizeProvider(provider)
	if key == "" {
		return Record{}, errors.New("provider cannot be empty")
	}
	if update == nil {
		return Record{}, errors.New("update function cannot be nil")
	}

	if s.shouldUseFileDirectLocked() {
		return s.updateExistingInFileLocked(ctx, key, update, false, errors.New("keyring disabled"))
	}

	fileAlreadyLocked, releaseLocks, lockErr, err := s.acquireKeyringAndFileLocksLocked(ctx)
	if lockErr != nil {
		return s.updateExistingInFileLocked(ctx, key, update, true, lockErr)
	}
	if err != nil {
		return Record{}, err
	}

	existing, _, prevRaw, prevGetErr, fallbackToFile, readErr := s.readRecordUnderKeyringLockLocked(key, fileAlreadyLocked)
	if fallbackToFile {
		releaseLocks()
		if s.file != nil && s.goos != osWindows {
			return s.updateExistingInFileLocked(ctx, key, update, true, prevGetErr)
		}
		return Record{}, fmt.Errorf("read existing credential for %q: %w", key, prevGetErr)
	}
	if readErr != nil {
		releaseLocks()
		return Record{}, readErr
	}

	nextRec, cbErr := update(*existing)
	if cbErr != nil {
		releaseLocks()
		return Record{}, cbErr
	}

	return s.commitRecordUnderKeyringLockLocked(ctx, key, nextRec, prevRaw, prevGetErr, fileAlreadyLocked, releaseLocks)
}

func (s *fallbackStore) commitRecordUnderKeyringLockLocked(
	ctx context.Context,
	key string,
	rec Record,
	prevRaw string,
	prevGetErr error,
	fileAlreadyLocked bool,
	releaseLocks func(),
) (Record, error) {
	rec.Provider = key
	now := s.now().UTC()
	rec.WrittenAt = now
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	rec.WriteID = uuid.NewString()
	rec.SupersedesKeyring = false
	rec.ObservedFileWriteID = ""

	nextSeq, obsFileID := s.nextWriteSeqWithFileLockLocked(key, prevRaw, prevGetErr, fileAlreadyLocked)
	rec.WriteSeq = nextSeq
	rec.ObservedFileWriteID = obsFileID
	encoded, err := json.Marshal(rec)
	if err != nil {
		releaseLocks()
		return Record{}, fmt.Errorf("encode credential for %q: %w", key, err)
	}

	if setErr := s.keyring.Set(ServiceName, providerKeyringUser(key), string(encoded)); setErr != nil {
		rec.ObservedFileWriteID = ""
		return s.writeRecordToFileWithFileLockLocked(ctx, rec, setErr, fileAlreadyLocked, releaseLocks)
	}

	var idx keyringIndex
	idx, idxErr := s.loadKeyringIndexLocked()
	if idxErr == nil {
		idx.Providers = addUniqueSorted(idx.Providers, key)
		idxErr = s.saveKeyringIndexLocked(idx)
	}
	if idxErr != nil {
		rbErr := s.rollbackKeyringRecordLocked(key, string(encoded), prevRaw, prevGetErr)
		if rbErr != nil {
			releaseLocks()
			return Record{}, fmt.Errorf("update credential index for %q failed (%w) and rollback failed (%w); credential store may be partially updated", key, idxErr, rbErr)
		}
		rec.ObservedFileWriteID = ""
		return s.writeRecordToFileWithFileLockLocked(ctx, rec, idxErr, fileAlreadyLocked, releaseLocks)
	}
	if s.file != nil && s.goos != osWindows {
		var retireErr error
		if fileAlreadyLocked {
			retireErr = s.file.retireRecordIfSupersededUnlocked(key, rec)
		} else {
			retireErr = s.file.retireRecordIfSuperseded(key, rec)
		}
		if retireErr != nil {
			releaseLocks()
			return rec, &FallbackCleanupError{Provider: key, Err: retireErr}
		}
	}
	releaseLocks()
	return rec, nil
}

func (s *fallbackStore) updateExistingInFileLocked(
	ctx context.Context,
	key string,
	update func(current Record) (Record, error),
	supersedesKeyring bool,
	cause error,
) (Record, error) {
	if s.goos == osWindows {
		return Record{}, fmt.Errorf("%w: keyring error: %v", ErrWindowsFileFallbackUnsupported, cause)
	}
	if s.file == nil {
		if s.shouldUseFileDirectLocked() {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("keyring unavailable (%w) and credentials file path could not be resolved", cause)
	}
	updated, err := s.file.updateExistingWithMeta(ctx, key, update, supersedesKeyring)
	if err != nil {
		return Record{}, err
	}
	if !IsNonAIRecord(updated) {
		s.usedFile = true
	}
	if updated.HasSecret() {
		s.emitFallbackWarningLocked(cause)
	}
	return updated, nil
}

func (s *fallbackStore) acquireKeyringAndFileLocksLocked(ctx context.Context) (fileAlreadyLocked bool, releaseLocks func(), keyringLockErr error, err error) {
	if beforeKeyringSharedLock != nil {
		beforeKeyringSharedLock()
	}
	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		return false, nil, lockErr, nil
	}
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			unlockShared()
			return false, nil, nil, ctxErr
		}
	}
	// Acquire the file lock in the same s.mu -> lockKeyringShared -> file.lockExclusive
	// order used by deleteLocked so a concurrent FileStore.Set cannot interleave
	// between reading the record and retiring or falling back to file storage.
	var unlockFile func()
	if s.file != nil && s.goos != osWindows && strings.TrimSpace(s.file.path) != "" {
		var fLockErr error
		unlockFile, fLockErr = s.file.lockExclusive()
		if fLockErr != nil {
			unlockShared()
			return false, nil, nil, fLockErr
		}
		fileAlreadyLocked = true
	}
	releaseLocks = func() {
		if unlockFile != nil {
			unlockFile()
			unlockFile = nil
		}
		if unlockShared != nil {
			unlockShared()
			unlockShared = nil
		}
	}
	return fileAlreadyLocked, releaseLocks, nil, nil
}

var beforeKeyringSharedLock func()

// SetActiveRecord stores rec and sets it as the active provider atomically
// under the store lock, rolling back if activation fails.
func (s *fallbackStore) SetActiveRecord(ctx context.Context, rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	key := normalizeProvider(rec.Provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	rec.Provider = key
	if IsNonAIRecord(rec) {
		return fmt.Errorf("%w: %q", ErrNonAIProvider, key)
	}
	activeTS := s.now().UTC()
	rec.WrittenAt = activeTS
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = activeTS
	}
	rec.WriteID = uuid.NewString()
	rec.SupersedesKeyring = false
	rec.ObservedFileWriteID = ""
	activeMeta := fileActiveMeta{
		Provider:  key,
		UpdatedAt: activeTS,
		WriteID:   uuid.NewString(),
	}

	if s.shouldUseFileDirectLocked() {
		rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", ErrKeyringNotFound)
		activeMeta.Seq, _ = s.nextActiveSeqLocked(0)
		return s.writeActiveRecordToFileLocked(ctx, rec, activeMeta, errors.New("keyring disabled"))
	}

	if beforeKeyringSharedLock != nil {
		beforeKeyringSharedLock()
	}
	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", lockErr)
		rec.SupersedesKeyring = true
		activeMeta.Seq, _ = s.nextActiveSeqLocked(0)
		activeMeta.SupersedesKeyring = true
		return s.writeActiveRecordToFileLocked(ctx, rec, activeMeta, lockErr)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			unlockShared()
			return err
		}
	}

	prevRaw, prevGetErr := s.keyring.Get(ServiceName, providerKeyringUser(key))
	if prevGetErr != nil && !errors.Is(prevGetErr, ErrKeyringNotFound) {
		unlockShared()
		if s.file != nil && s.goos != osWindows {
			rec.WriteSeq, _ = s.nextWriteSeqLocked(key, "", prevGetErr)
			rec.SupersedesKeyring = true
			activeMeta.Seq, _ = s.nextActiveSeqLocked(0)
			activeMeta.SupersedesKeyring = true
			return s.writeActiveRecordToFileLocked(ctx, rec, activeMeta, prevGetErr)
		}
		return fmt.Errorf("read existing credential for %q: %w", key, prevGetErr)
	}

	_, err := s.commitActiveUnderKeyringLockLocked(ctx, key, rec, activeTS, prevRaw, prevGetErr, false, unlockShared)
	return err
}

var beforeActivateKeyringCommit func()

// ActivateExisting atomically reads the existing AI credential for provider,
// optionally updates its model (preserving existing secrets and rotated tokens),
// and marks provider active under the store and keyring/file locks.
// WHY: Holding s.mu, lockKeyringShared(), and s.file.lockExclusive() across the
// full read-modify-commit-retire sequence prevents clobbering concurrently
// rotated ChatGPT SIWC OAuth tokens or retiring a newer fallback-file write.
func (s *fallbackStore) ActivateExisting(ctx context.Context, provider string, model *string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Record{}, err
		}
	}

	key := normalizeProvider(provider)
	if key == "" {
		return Record{}, errors.New("provider cannot be empty")
	}
	if IsNonAIProvider(key) {
		return Record{}, fmt.Errorf("%w: %q", ErrNonAIProvider, key)
	}

	if s.shouldUseFileDirectLocked() {
		return s.activateExistingInFileLocked(ctx, key, model, false, errors.New("keyring disabled"))
	}

	fileAlreadyLocked, releaseLocks, lockErr, err := s.acquireKeyringAndFileLocksLocked(ctx)
	if lockErr != nil {
		return s.activateExistingInFileLocked(ctx, key, model, true, lockErr)
	}
	if err != nil {
		return Record{}, err
	}

	existing, sourceInfo, prevRaw, prevGetErr, fallbackToFile, readErr := s.readRecordUnderKeyringLockLocked(key, fileAlreadyLocked)
	if fallbackToFile {
		releaseLocks()
		if s.file != nil && s.goos != osWindows {
			return s.activateExistingInFileLocked(ctx, key, model, true, prevGetErr)
		}
		return Record{}, fmt.Errorf("read existing credential for %q: %w", key, prevGetErr)
	}
	if readErr != nil {
		releaseLocks()
		return Record{}, readErr
	}

	activeTS := s.now().UTC()
	updatedRec, recordChanged, prepErr := prepareActivatedRecord(key, *existing, model, activeTS)
	if prepErr != nil {
		releaseLocks()
		return Record{}, prepErr
	}

	if beforeActivateKeyringCommit != nil {
		beforeActivateKeyringCommit()
	}

	// When activating an unchanged record that is already authoritative in the
	// keyring, update only the keyring index (if needed) and active pointer
	// without minting a new WriteID so concurrent SIWC token refreshes don't
	// trip their WriteID CAS check and discard rotated single-use refresh tokens.
	if sourceInfo.Backend == BackendKeyring && prevGetErr == nil && !recordChanged {
		return s.activateUnchangedKeyringRecordLocked(ctx, key, updatedRec, activeTS, fileAlreadyLocked, releaseLocks)
	}

	return s.commitActiveUnderKeyringLockLocked(ctx, key, updatedRec, activeTS, prevRaw, prevGetErr, fileAlreadyLocked, releaseLocks)
}

func (s *fallbackStore) activateUnchangedKeyringRecordLocked(
	ctx context.Context,
	key string,
	rec Record,
	activeTS time.Time,
	fileAlreadyLocked bool,
	releaseLocks func(),
) (Record, error) {
	_, _, prevKRSeq, _, prevKRActErr := s.loadKeyringActiveLocked()
	krActiveUnreadable := prevKRActErr != nil && !errors.Is(prevKRActErr, ErrKeyringNotFound)
	activeSeq, obsFileActiveID := s.nextActiveSeqWithFileLockLocked(prevKRSeq, fileAlreadyLocked)

	prevIdx, idxErr := s.loadKeyringIndexLocked()
	var idxModified bool
	if idxErr == nil {
		updated := prevIdx
		updated.Providers = addUniqueSorted(append([]string(nil), prevIdx.Providers...), key)
		if len(updated.Providers) != len(prevIdx.Providers) {
			idxErr = s.saveKeyringIndexLocked(updated)
			if idxErr == nil {
				idxModified = true
			}
		}
	}
	if idxErr != nil {
		if s.file != nil && s.goos != osWindows {
			activeMeta := fileActiveMeta{
				Provider:          key,
				UpdatedAt:         activeTS,
				Seq:               activeSeq,
				WriteID:           uuid.NewString(),
				SupersedesKeyring: krActiveUnreadable,
			}
			rec.ObservedFileWriteID = ""
			if fbErr := s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, activeMeta, idxErr, fileAlreadyLocked, releaseLocks); fbErr != nil {
				return Record{}, fbErr
			}
			return rec, nil
		}
		releaseLocks()
		return Record{}, idxErr
	}

	if actErr := s.saveKeyringActiveLocked(key, activeTS, activeSeq, obsFileActiveID); actErr != nil {
		if idxModified {
			if idxRBErr := s.saveKeyringIndexLocked(prevIdx); idxRBErr != nil {
				releaseLocks()
				return Record{}, fmt.Errorf("activate credential for %q failed (%w) and rollback failed (%w); credential store may be partially updated", key, actErr, idxRBErr)
			}
		}
		if s.file != nil && s.goos != osWindows {
			activeMeta := fileActiveMeta{
				Provider:          key,
				UpdatedAt:         activeTS,
				Seq:               activeSeq,
				WriteID:           uuid.NewString(),
				SupersedesKeyring: krActiveUnreadable,
			}
			rec.ObservedFileWriteID = ""
			if fbErr := s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, activeMeta, actErr, fileAlreadyLocked, releaseLocks); fbErr != nil {
				return Record{}, fbErr
			}
			return rec, nil
		}
		releaseLocks()
		return Record{}, actErr
	}

	releaseLocks()
	return rec, nil
}

// commitActiveUnderKeyringLockLocked writes rec and marks key active while the
// caller holds s.mu, lockKeyringShared(), and (when fileAlreadyLocked is true)
// s.file.lockExclusive(). It always invokes releaseLocks before returning or
// falling back to file storage.
func (s *fallbackStore) commitActiveUnderKeyringLockLocked(
	ctx context.Context,
	key string,
	rec Record,
	activeTS time.Time,
	prevRaw string,
	prevGetErr error,
	fileAlreadyLocked bool,
	releaseLocks func(),
) (Record, error) {
	rec.Provider = key
	rec.WrittenAt = activeTS
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = activeTS
	}
	rec.WriteID = uuid.NewString()
	rec.SupersedesKeyring = false
	rec.ObservedFileWriteID = ""
	activeMeta := fileActiveMeta{
		Provider:  key,
		UpdatedAt: activeTS,
		WriteID:   uuid.NewString(),
	}

	_, _, prevKRSeq, _, prevKRActErr := s.loadKeyringActiveLocked()
	krActiveUnreadable := prevKRActErr != nil && !errors.Is(prevKRActErr, ErrKeyringNotFound)
	activeSeq, obsFileActiveID := s.nextActiveSeqWithFileLockLocked(prevKRSeq, fileAlreadyLocked)
	activeMeta.Seq = activeSeq

	nextSeq, obsFileWriteID := s.nextWriteSeqWithFileLockLocked(key, prevRaw, prevGetErr, fileAlreadyLocked)
	rec.WriteSeq = nextSeq
	rec.ObservedFileWriteID = obsFileWriteID
	encoded, err := json.Marshal(rec)
	if err != nil {
		releaseLocks()
		return Record{}, fmt.Errorf("encode credential for %q: %w", key, err)
	}

	if setErr := s.keyring.Set(ServiceName, providerKeyringUser(key), string(encoded)); setErr != nil {
		rec.ObservedFileWriteID = ""
		activeMeta.SupersedesKeyring = krActiveUnreadable
		if fbErr := s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, activeMeta, setErr, fileAlreadyLocked, releaseLocks); fbErr != nil {
			return Record{}, fbErr
		}
		return rec, nil
	}

	prevIdx, idxErr := s.loadKeyringIndexLocked()
	var idxModified bool
	if idxErr == nil {
		updated := prevIdx
		updated.Providers = addUniqueSorted(append([]string(nil), prevIdx.Providers...), key)
		idxErr = s.saveKeyringIndexLocked(updated)
		if idxErr == nil {
			idxModified = len(updated.Providers) != len(prevIdx.Providers)
		}
	}
	if idxErr != nil {
		rbErr := s.rollbackKeyringRecordLocked(key, string(encoded), prevRaw, prevGetErr)
		if rbErr != nil {
			releaseLocks()
			return Record{}, fmt.Errorf("update credential index for %q failed (%w) and rollback failed (%w); credential store may be partially updated", key, idxErr, rbErr)
		}
		rec.ObservedFileWriteID = ""
		activeMeta.SupersedesKeyring = krActiveUnreadable
		if fbErr := s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, activeMeta, idxErr, fileAlreadyLocked, releaseLocks); fbErr != nil {
			return Record{}, fbErr
		}
		return rec, nil
	}

	if actErr := s.saveKeyringActiveLocked(key, activeTS, activeSeq, obsFileActiveID); actErr != nil {
		var rbErrs []error
		if rbErr := s.rollbackKeyringRecordLocked(key, string(encoded), prevRaw, prevGetErr); rbErr != nil {
			rbErrs = append(rbErrs, rbErr)
		}
		if idxModified {
			if idxRBErr := s.saveKeyringIndexLocked(prevIdx); idxRBErr != nil {
				rbErrs = append(rbErrs, idxRBErr)
			}
		}
		if len(rbErrs) > 0 {
			releaseLocks()
			return Record{}, fmt.Errorf("activate credential for %q failed (%w) and rollback failed (%w); credential store may be partially updated", key, actErr, errors.Join(rbErrs...))
		}
		if s.file != nil && s.goos != osWindows {
			rec.ObservedFileWriteID = ""
			activeMeta.SupersedesKeyring = krActiveUnreadable
			if fbErr := s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, activeMeta, actErr, fileAlreadyLocked, releaseLocks); fbErr != nil {
				return Record{}, fbErr
			}
			return rec, nil
		}
		releaseLocks()
		return Record{}, actErr
	}

	if s.file != nil && s.goos != osWindows {
		var retireErr error
		if fileAlreadyLocked {
			retireErr = s.file.retireRecordIfSupersededUnlocked(key, rec)
		} else {
			retireErr = s.file.retireRecordIfSuperseded(key, rec)
		}
		if retireErr != nil {
			releaseLocks()
			return rec, &FallbackCleanupError{Provider: key, Err: retireErr}
		}
	}
	releaseLocks()
	return rec, nil
}

func (s *fallbackStore) activateExistingInFileLocked(
	ctx context.Context,
	key string,
	model *string,
	supersedesKeyring bool,
	cause error,
) (Record, error) {
	if s.goos == osWindows {
		return Record{}, fmt.Errorf("%w: keyring error: %v", ErrWindowsFileFallbackUnsupported, cause)
	}
	if s.file == nil {
		if s.shouldUseFileDirectLocked() {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("keyring unavailable (%w) and credentials file path could not be resolved", cause)
	}
	activeTS := s.now().UTC()
	activeMeta := fileActiveMeta{
		Provider:          key,
		UpdatedAt:         activeTS,
		WriteID:           uuid.NewString(),
		SupersedesKeyring: supersedesKeyring,
	}
	activated, err := s.file.activateExistingWithMeta(ctx, key, model, activeMeta, supersedesKeyring)
	if err != nil {
		return Record{}, err
	}
	s.usedFile = true
	if activated.HasSecret() {
		s.emitFallbackWarningLocked(cause)
	}
	return activated, nil
}

func prepareActivatedRecord(key string, rec Record, model *string, now time.Time) (updated Record, changed bool, err error) {
	rec.Provider = key
	if IsNonAIRecord(rec) {
		return Record{}, false, fmt.Errorf("%w: %q", ErrNonAIProvider, key)
	}
	isLocal := rec.Kind == KindLocal || key == ProviderOllama || key == ProviderLMStudio
	isKeylessAllowed := isLocal || (rec.Kind == KindCLI && key == ProviderAgyCLI)
	if !isKeylessAllowed && !rec.HasSecret() {
		return Record{}, false, fmt.Errorf("%w: %q", ErrCredentialMissingSecret, key)
	}
	if rec.IsExpired(now) {
		return Record{}, false, fmt.Errorf("%w: %q", ErrCredentialExpired, key)
	}
	if model != nil {
		trimmed := strings.TrimSpace(*model)
		if isLocal && trimmed == "" {
			return Record{}, false, fmt.Errorf("%w: %q", ErrLocalModelRequired, key)
		}
		if trimmed != rec.Model {
			rec.Model = trimmed
			rec.UpdatedAt = now
			changed = true
		}
	} else if isLocal && strings.TrimSpace(rec.Model) == "" {
		return Record{}, false, fmt.Errorf("%w: %q", ErrLocalModelRequired, key)
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
		changed = true
	}
	return rec, changed, nil
}

func (s *fallbackStore) rollbackKeyringRecordLocked(key, expectedEncoded, prevRaw string, prevGetErr error) error {
	// Only roll back if the temporary entry we wrote is still present; if another
	// writer replaced or deleted it, leave that newer outcome untouched.
	cur, curErr := s.keyring.Get(ServiceName, providerKeyringUser(key))
	if errors.Is(curErr, ErrKeyringNotFound) {
		return nil
	}
	if curErr != nil {
		return curErr
	}
	if cur != expectedEncoded {
		return nil
	}
	if prevGetErr == nil {
		return s.keyring.Set(ServiceName, providerKeyringUser(key), prevRaw)
	}
	if errors.Is(prevGetErr, ErrKeyringNotFound) {
		err := s.keyring.Delete(ServiceName, providerKeyringUser(key))
		if errors.Is(err, ErrKeyringNotFound) {
			return nil
		}
		return err
	}
	return nil
}

func (s *fallbackStore) Delete(ctx context.Context, provider string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(ctx, provider)
}

func (s *fallbackStore) deleteLocked(ctx context.Context, provider string) error {
	key := normalizeProvider(provider)
	if key == "" {
		return nil
	}
	if s.shouldUseFileDirectLocked() {
		if s.goos == osWindows {
			return ErrWindowsFileFallbackUnsupported
		}
		if s.file == nil {
			return errors.New("credentials file path unavailable")
		}
		return s.file.Delete(ctx, key)
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		if s.file != nil && s.goos != osWindows && strings.TrimSpace(s.file.path) != "" {
			if unlockFile, fErr := s.file.lockExclusive(); fErr == nil {
				handled, dErr := s.file.deleteAndTombstoneIfPresentUnlocked(key, s.now().UTC())
				unlockFile()
				if dErr != nil {
					return dErr
				}
				if handled {
					return nil
				}
			}
		}
		return lockErr
	}
	defer unlockShared()

	var unlockFile func()
	var fileMeta fileActiveMeta
	var fileActiveErr error
	if s.file != nil && s.goos != osWindows && strings.TrimSpace(s.file.path) != "" {
		var fileLockErr error
		unlockFile, fileLockErr = s.file.lockExclusive()
		if fileLockErr != nil {
			return fileLockErr
		}
		defer unlockFile()
		fileMeta, fileActiveErr = s.file.getActiveMetaFullUnlocked()
	}

	delErr := s.keyring.Delete(ServiceName, providerKeyringUser(key))
	keyringConfirmedAbsent := delErr == nil || errors.Is(delErr, ErrKeyringNotFound)
	var probeErr error
	if !keyringConfirmedAbsent {
		if _, probeErr = s.keyring.Get(ServiceName, providerKeyringUser(key)); errors.Is(probeErr, ErrKeyringNotFound) {
			keyringConfirmedAbsent = true
		}
	}

	if !keyringConfirmedAbsent {
		// During a keyring outage (both Delete and Get failed), allow deleting a
		// credential/selection present in the fallback file while recording a tombstone
		// so a stale keyring entry cannot resurrect on recovery.
		if probeErr != nil && unlockFile != nil {
			handled, tombErr := s.file.deleteAndTombstoneIfPresentUnlocked(key, s.now().UTC())
			if tombErr != nil {
				return tombErr
			}
			if handled {
				return nil
			}
		}
		// Do not remove a newer fallback credential when keyring still holds an entry
		// or the outage did not affect any fallback copy.
		return delErr
	}

	var idxErr error
	var activeClearErr error
	var keyringHasNewerOtherActive bool
	var clearSeq uint64
	if keyringConfirmedAbsent {
		var idx keyringIndex
		idx, idxErr = s.loadKeyringIndexLocked()
		idxLoaded := idxErr == nil
		legacyOtherActive := normalizeProvider(idx.ActiveProvider)
		if idxErr == nil {
			filtered := removeString(idx.Providers, key)
			activeChanged := legacyOtherActive == key
			if len(filtered) != len(idx.Providers) || activeChanged {
				idx.Providers = filtered
				if activeChanged {
					idx.ActiveProvider = ""
				}
				idxErr = s.saveKeyringIndexLocked(idx)
			}
		}
		curActive, krTS, krSeq, krObsFileID, aErr := s.loadKeyringActiveLocked()
		clearSeq = maxUint64(krSeq, fileMeta.Seq) + 1
		if aErr != nil && !errors.Is(aErr, ErrKeyringNotFound) {
			keyringHasNewerOtherActive = true
			activeClearErr = fmt.Errorf("read active selection during delete for %q: %w", key, aErr)
		} else {
			if aErr == nil {
				fileBeatsKeyring := fileActiveErr == nil && fileMeta.Provider != "" && fileMeta.Provider != key && fileActiveBeatsKeyring(fileMeta, krTS, krSeq, krObsFileID)
				fileDeletedWasActive := fileActiveErr == nil && fileMeta.Provider == key && fileActiveBeatsKeyring(fileMeta, krTS, krSeq, krObsFileID)
				if curActive != "" && curActive != key && !fileBeatsKeyring && !fileDeletedWasActive {
					keyringHasNewerOtherActive = true
				}
				if curActive == key || fileDeletedWasActive {
					if fileBeatsKeyring {
						// Preserve the newer file-store active provider: drop stale keyring key without stamping a clear.
						if delActErr := s.keyring.Delete(ServiceName, keyringActiveUser); delActErr != nil && !errors.Is(delActErr, ErrKeyringNotFound) {
							activeClearErr = delActErr
						}
					} else {
						activeClearErr = s.saveKeyringActiveLocked("", s.now().UTC(), clearSeq, fileMeta.WriteID)
					}
				}
			}
			// Match readKeyringActiveStateLocked: empty/zero-timestamp keyringActiveUser falls back to idx.ActiveProvider.
			// When the index could not be read, avoid stamping a clear that could mask a distinct legacy active provider.
			if (errors.Is(aErr, ErrKeyringNotFound) || (aErr == nil && curActive == "" && krTS.IsZero())) &&
				fileActiveErr == nil && fileMeta.Provider == key && fileMeta.UpdatedAt.IsZero() &&
				(!idxLoaded || (legacyOtherActive != "" && legacyOtherActive != key)) {
				keyringHasNewerOtherActive = true
			}
		}
	}

	var fileDelErr error
	if unlockFile != nil {
		fileDelErr = s.file.deleteWithActivePolicyUnlocked(key, !keyringHasNewerOtherActive, clearSeq)
	}

	if idxErr != nil {
		return idxErr
	}
	if activeClearErr != nil {
		return activeClearErr
	}
	return fileDelErr
}

func (s *fallbackStore) List(ctx context.Context) ([]RedactedStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked(ctx)
}

func (s *fallbackStore) listLocked(ctx context.Context) ([]RedactedStatus, error) {
	if s.shouldUseFileDirectLocked() {
		return s.listFromFileLocked(ctx)
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		return s.listFromFileLocked(ctx)
	}
	byProvider, itemErrs, listErr, decodeErr := s.readKeyringListLocked()

	if decodeErr != nil {
		unlockShared()
		return nil, decodeErr
	}
	if listErr != nil {
		unlockShared()
		return s.listFromFileLocked(ctx)
	}
	fileExists, statErr := s.fileExistsOrErr()
	if statErr != nil {
		unlockShared()
		return nil, statErr
	}
	var fileSnap fileSnapshot
	if fileExists {
		unlockFile, fLockErr := s.file.lockExclusive()
		if fLockErr != nil {
			unlockShared()
			return nil, fLockErr
		}
		var fileErr error
		fileSnap, fileErr = s.file.snapshotFullUnlocked()
		unlockFile()
		if fileErr != nil {
			unlockShared()
			return nil, fileErr
		}
	}
	if len(fileSnap.Tombstones) > 0 {
		for prov, tomb := range fileSnap.Tombstones {
			if krRec, exists := byProvider[prov]; exists && tombstoneMasksKeyring(tomb, krRec) {
				s.reconcileTombstonedKeyringLocked(prov)
				delete(byProvider, prov)
			}
		}
	}
	unlockShared()
	statuses := s.mergeAndSortListLocked(byProvider, fileSnap.Records, s.now().UTC())
	if err := firstUncoveredItemErr(itemErrs, byProvider, fileSnap.Tombstones); err != nil {
		return nil, err
	}
	return statuses, nil
}

func (s *fallbackStore) readKeyringListLocked() (byProvider map[string]Record, itemErrs map[string]error, indexErr error, decodeErr error) {
	idx, err := s.loadKeyringIndexLocked()
	if err != nil {
		return nil, nil, err, nil
	}
	byProvider = make(map[string]Record)
	for _, provider := range idx.Providers {
		raw, getErr := s.keyring.Get(ServiceName, providerKeyringUser(provider))
		if errors.Is(getErr, ErrKeyringNotFound) {
			continue
		}
		if getErr != nil {
			if itemErrs == nil {
				itemErrs = make(map[string]error)
			}
			itemErrs[normalizeProvider(provider)] = getErr
			continue
		}
		var rec Record
		if unmarshalErr := json.Unmarshal([]byte(raw), &rec); unmarshalErr != nil {
			return nil, nil, nil, fmt.Errorf("decode keyring credential for %q: %w", provider, unmarshalErr)
		}
		byProvider[normalizeProvider(rec.Provider)] = rec
	}
	return byProvider, itemErrs, nil, nil
}

func firstUncoveredItemErr(itemErrs map[string]error, byProvider map[string]Record, tombstones map[string]fileTombstone) error {
	if len(itemErrs) == 0 {
		return nil
	}
	names := make([]string, 0, len(itemErrs))
	for prov := range itemErrs {
		names = append(names, prov)
	}
	sort.Strings(names)
	for _, prov := range names {
		if _, ok := byProvider[prov]; ok {
			continue
		}
		if _, tomb := tombstones[prov]; tomb {
			continue
		}
		return fmt.Errorf("read keyring credential for %q: %w", prov, itemErrs[prov])
	}
	return nil
}

func (s *fallbackStore) fileExistsOrErr() (bool, error) {
	if s.file == nil || s.goos == osWindows || strings.TrimSpace(s.file.path) == "" {
		return false, nil
	}
	if _, statErr := os.Lstat(s.file.path); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		return false, statErr
	}
	return true, nil
}

func (s *fallbackStore) mergeAndSortListLocked(byProvider map[string]Record, fileRecords []Record, now time.Time) []RedactedStatus {
	for _, rec := range fileRecords {
		prov := normalizeProvider(rec.Provider)
		existing, exists := byProvider[prov]
		if !exists || fileRecordBeatsKeyring(rec, existing) {
			byProvider[prov] = rec
		}
	}

	statuses := make([]RedactedStatus, 0, len(byProvider))
	for _, rec := range byProvider {
		statuses = append(statuses, rec.Redacted(now))
	}
	sort.Slice(statuses, func(i, j int) bool {
		return statuses[i].Provider < statuses[j].Provider
	})
	return statuses
}

func (s *fallbackStore) GetActive(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getActiveLocked(ctx)
}

func (s *fallbackStore) getActiveLocked(ctx context.Context) (string, error) {
	if s.shouldUseFileDirectLocked() {
		return s.getActiveFromFileLocked(ctx)
	}

	unlockShared, lockErr := s.lockKeyringShared()
	if lockErr != nil {
		return s.getActiveFromFileLocked(ctx)
	}
	krActive, krTS, krSeq, krObsFileID, legacyActive, krErr := s.readKeyringActiveStateLocked()

	var fileMeta fileActiveMeta
	var fileErr error
	if fileExists, statErr := s.fileExistsOrErr(); statErr != nil {
		fileErr = statErr
	} else if fileExists {
		if unlockFile, fLockErr := s.file.lockExclusive(); fLockErr == nil {
			fileMeta, fileErr = s.file.getActiveMetaFullUnlocked()
			unlockFile()
		} else {
			fileErr = fLockErr
		}
	}
	unlockShared()
	return s.resolveActiveFromFileValuesLocked(krActive, krTS, krSeq, krObsFileID, legacyActive, krErr, fileMeta, fileErr)
}

func (s *fallbackStore) readKeyringActiveStateLocked() (krActive string, krTS time.Time, krSeq uint64, krObsFileID string, legacyActive string, krErr error) {
	krActive, krTS, krSeq, krObsFileID, krErr = s.loadKeyringActiveLocked()
	if krErr == nil || errors.Is(krErr, ErrKeyringNotFound) {
		if krActive == "" && krTS.IsZero() {
			if idx, idxErr := s.loadKeyringIndexLocked(); idxErr == nil {
				legacyActive = normalizeProvider(idx.ActiveProvider)
			}
		}
	}
	return krActive, krTS, krSeq, krObsFileID, legacyActive, krErr
}

func (s *fallbackStore) resolveActiveFromFileValuesLocked(krActive string, krTS time.Time, krSeq uint64, krObsFileID string, legacyActive string, krErr error, fileMeta fileActiveMeta, fileErr error) (string, error) {
	if krErr != nil && !errors.Is(krErr, ErrKeyringNotFound) {
		if s.goos == osWindows {
			return "", ErrWindowsFileFallbackUnsupported
		}
		if s.file == nil {
			return "", nil
		}
		return fileMeta.Provider, fileErr
	}
	if krActive == "" && krTS.IsZero() && legacyActive != "" {
		krActive = legacyActive
	}

	if s.file != nil && s.goos != osWindows {
		if fileErr != nil {
			return "", fileErr
		}
		if fileActiveBeatsKeyring(fileMeta, krTS, krSeq, krObsFileID) {
			return fileMeta.Provider, nil
		}
		if krActive == "" && krTS.IsZero() && fileMeta.Provider != "" {
			return fileMeta.Provider, nil
		}
	}

	return krActive, nil
}

func (s *fallbackStore) nextWriteSeqLocked(key, prevRaw string, prevGetErr error) (uint64, string) {
	return s.nextWriteSeqWithFileLockLocked(key, prevRaw, prevGetErr, false)
}

func (s *fallbackStore) nextWriteSeqWithFileLockLocked(key, prevRaw string, prevGetErr error, fileAlreadyLocked bool) (uint64, string) {
	var maxSeq uint64
	if prevGetErr == nil && strings.TrimSpace(prevRaw) != "" {
		var prevKR Record
		if json.Unmarshal([]byte(prevRaw), &prevKR) == nil && prevKR.WriteSeq > maxSeq {
			maxSeq = prevKR.WriteSeq
		}
	}
	var obsFileID string
	if s.file != nil && s.goos != osWindows {
		var fSeq uint64
		var fWriteID string
		if fileAlreadyLocked {
			fSeq, fWriteID = s.file.getRecordVersionHintUnlocked(key)
		} else {
			fSeq, fWriteID = s.file.getRecordVersionHint(key)
		}
		if fSeq > maxSeq {
			maxSeq = fSeq
		}
		obsFileID = fWriteID
	}
	return maxSeq + 1, obsFileID
}

func (s *fallbackStore) nextActiveSeqLocked(krSeq uint64) (nextSeq uint64, obsFileActiveID string) {
	return s.nextActiveSeqWithFileLockLocked(krSeq, false)
}

func (s *fallbackStore) nextActiveSeqWithFileLockLocked(krSeq uint64, fileAlreadyLocked bool) (nextSeq uint64, obsFileActiveID string) {
	maxSeq := krSeq
	if s.file != nil && s.goos != osWindows {
		var fSeq uint64
		var fWriteID string
		if fileAlreadyLocked {
			fSeq, fWriteID = s.file.getActiveMetaHintUnlocked()
		} else {
			fSeq, fWriteID = s.file.getActiveMetaHint()
		}
		if fSeq > maxSeq {
			maxSeq = fSeq
		}
		obsFileActiveID = fWriteID
	}
	return maxSeq + 1, obsFileActiveID
}

func activeSelectionBeats(candTS time.Time, candSeq uint64, existTS time.Time, existSeq uint64) bool {
	if candTS.IsZero() {
		return false
	}
	if existTS.IsZero() {
		return true
	}
	if candSeq > 0 && existSeq > 0 && candSeq != existSeq {
		return candSeq > existSeq
	}
	if !candTS.Equal(existTS) {
		return candTS.After(existTS)
	}
	return candSeq > existSeq
}

func fileActiveBeatsKeyring(fileMeta fileActiveMeta, krTS time.Time, krSeq uint64, krObsFileID string) bool {
	if fileMeta.SupersedesKeyring && fileMeta.WriteID != "" && krObsFileID != fileMeta.WriteID {
		return !fileMeta.UpdatedAt.IsZero()
	}
	return activeSelectionBeats(fileMeta.UpdatedAt, fileMeta.Seq, krTS, krSeq)
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func effectiveWriteTime(r Record) time.Time {
	if !r.WrittenAt.IsZero() {
		return r.WrittenAt
	}
	return r.UpdatedAt
}

func recordIsNewer(candidate, existing Record) bool {
	if candidate.WriteSeq > 0 && existing.WriteSeq > 0 && candidate.WriteSeq != existing.WriteSeq {
		return candidate.WriteSeq > existing.WriteSeq
	}
	candTime := effectiveWriteTime(candidate)
	existTime := effectiveWriteTime(existing)
	if !candTime.Equal(existTime) {
		return candTime.After(existTime)
	}
	return candidate.WriteSeq > existing.WriteSeq
}

func fileRecordBeatsKeyring(fileRec, krRec Record) bool {
	if fileRec.SupersedesKeyring && fileRec.WriteID != "" && krRec.ObservedFileWriteID != fileRec.WriteID {
		return true
	}
	return recordIsNewer(fileRec, krRec)
}

func tombstoneMasksKeyring(tomb fileTombstone, krRec Record) bool {
	if tomb.SupersedesKeyring && tomb.WriteID != "" && krRec.ObservedFileWriteID != tomb.WriteID {
		return true
	}
	if tomb.WriteSeq > 0 && krRec.WriteSeq > 0 && tomb.WriteSeq != krRec.WriteSeq {
		return tomb.WriteSeq > krRec.WriteSeq
	}
	if tomb.WriteSeq > 0 && krRec.WriteSeq == 0 {
		return true
	}
	return !tomb.DeletedAt.Before(effectiveWriteTime(krRec))
}

func (s *fallbackStore) shouldUseFileDirectLocked() bool {
	return s.forceFile || s.disableKeychain || s.keyring == nil
}

func (s *fallbackStore) getFromFileWithInfoLocked(ctx context.Context, key string) (*Record, StoreInfo, error) {
	if s.goos == osWindows {
		return nil, StoreInfo{}, ErrWindowsFileFallbackUnsupported
	}
	if s.file == nil {
		return nil, StoreInfo{}, ErrNotFound
	}
	return s.file.GetWithInfo(ctx, key)
}

func (s *fallbackStore) listFromFileLocked(ctx context.Context) ([]RedactedStatus, error) {
	if s.goos == osWindows {
		return nil, ErrWindowsFileFallbackUnsupported
	}
	if s.file == nil {
		return nil, nil
	}
	return s.file.List(ctx)
}

func (s *fallbackStore) getActiveFromFileLocked(ctx context.Context) (string, error) {
	if s.goos == osWindows {
		return "", ErrWindowsFileFallbackUnsupported
	}
	if s.file == nil {
		return "", nil
	}
	return s.file.GetActive(ctx)
}

func (s *fallbackStore) writeRecordToFileLocked(ctx context.Context, rec Record, cause error) error {
	_, err := s.writeRecordToFileWithFileLockLocked(ctx, rec, cause, false, func() {})
	return err
}

func (s *fallbackStore) writeRecordToFileWithFileLockLocked(
	ctx context.Context,
	rec Record,
	cause error,
	fileAlreadyLocked bool,
	releaseLocks func(),
) (Record, error) {
	if !fileAlreadyLocked {
		releaseLocks()
	} else {
		defer releaseLocks()
	}
	if s.goos == osWindows {
		return Record{}, fmt.Errorf("%w: keyring error: %v", ErrWindowsFileFallbackUnsupported, cause)
	}
	if s.file == nil {
		return Record{}, fmt.Errorf("keyring unavailable (%w) and credentials file path could not be resolved", cause)
	}
	var err error
	stored := rec
	if fileAlreadyLocked {
		stored, err = s.file.setRecordUnlocked(ctx, rec)
	} else {
		err = s.file.Set(ctx, rec)
	}
	if err != nil {
		return Record{}, err
	}
	if !IsNonAIRecord(stored) {
		s.usedFile = true
	}
	if stored.HasSecret() {
		s.emitFallbackWarningLocked(cause)
	}
	return stored, nil
}

func (s *fallbackStore) writeActiveRecordToFileLocked(ctx context.Context, rec Record, meta fileActiveMeta, cause error) error {
	return s.writeActiveRecordToFileWithFileLockLocked(ctx, rec, meta, cause, false, func() {})
}

// writeActiveRecordToFileWithFileLockLocked falls back to the file store while
// keeping s.file.lockExclusive() held when fileAlreadyLocked is true, so no
// concurrent FileStore writer can slip in between reading the record and saving
// the fallback copy. It always calls releaseLocks before returning.
func (s *fallbackStore) writeActiveRecordToFileWithFileLockLocked(
	ctx context.Context,
	rec Record,
	meta fileActiveMeta,
	cause error,
	fileAlreadyLocked bool,
	releaseLocks func(),
) error {
	if !fileAlreadyLocked {
		releaseLocks()
	} else {
		defer releaseLocks()
	}
	if s.goos == osWindows {
		return fmt.Errorf("%w: keyring error: %v", ErrWindowsFileFallbackUnsupported, cause)
	}
	if s.file == nil {
		return fmt.Errorf("keyring unavailable (%w) and credentials file path could not be resolved", cause)
	}
	var err error
	if fileAlreadyLocked {
		err = s.file.setActiveRecordWithMetaUnlocked(ctx, rec, meta)
	} else {
		err = s.file.setActiveRecordWithMeta(ctx, rec, meta)
	}
	if err != nil {
		return err
	}
	s.usedFile = true
	if rec.HasSecret() {
		s.emitFallbackWarningLocked(cause)
	}
	return nil
}

func (s *fallbackStore) reconcileTombstonedKeyringLocked(key string) {
	s.reconcileTombstonedKeyringWithFileLockLocked(key, false)
}

func (s *fallbackStore) reconcileTombstonedKeyringWithFileLockLocked(key string, fileAlreadyLocked bool) {
	delErr := s.keyring.Delete(ServiceName, providerKeyringUser(key))
	if delErr != nil && !errors.Is(delErr, ErrKeyringNotFound) {
		return
	}
	if idx, idxErr := s.loadKeyringIndexLocked(); idxErr == nil {
		filtered := removeString(idx.Providers, key)
		activeChanged := normalizeProvider(idx.ActiveProvider) == key
		if len(filtered) != len(idx.Providers) || activeChanged {
			idx.Providers = filtered
			if activeChanged {
				idx.ActiveProvider = ""
			}
			_ = s.saveKeyringIndexLocked(idx)
		}
	}
	if curActive, krTS, krSeq, krObsFileID, aErr := s.loadKeyringActiveLocked(); aErr == nil && curActive == key {
		var fileMeta fileActiveMeta
		fileActiveErr := errors.New("fallback file unavailable")
		if s.file != nil && s.goos != osWindows && strings.TrimSpace(s.file.path) != "" {
			if fileAlreadyLocked {
				fileMeta, fileActiveErr = s.file.getActiveMetaFullUnlocked()
			} else if unlockFile, lockErr := s.file.lockExclusive(); lockErr == nil {
				fileMeta, fileActiveErr = s.file.getActiveMetaFullUnlocked()
				unlockFile()
			}
		}
		fileBeatsKeyring := fileActiveErr == nil && fileMeta.Provider != "" && fileMeta.Provider != key && fileActiveBeatsKeyring(fileMeta, krTS, krSeq, krObsFileID)
		if fileBeatsKeyring {
			_ = s.keyring.Delete(ServiceName, keyringActiveUser)
		} else {
			_ = s.saveKeyringActiveLocked("", s.now().UTC(), maxUint64(krSeq, fileMeta.Seq)+1, fileMeta.WriteID)
		}
	}
	if s.file != nil && s.goos != osWindows {
		if fileAlreadyLocked {
			_ = s.file.clearTombstoneUnlocked(key)
		} else if unlockFile, lockErr := s.file.lockExclusive(); lockErr == nil {
			_ = s.file.clearTombstoneUnlocked(key)
			unlockFile()
		}
	}
}

func (s *fallbackStore) emitFallbackWarningLocked(cause error) {
	emit := func() {
		if s.warnWriter != nil {
			_, _ = fmt.Fprintf(
				s.warnWriter,
				"Warning: system keyring unavailable (%v); credentials stored in %s (mode 0600)\n",
				cause,
				s.filePath,
			)
		}
		if s.logger != nil {
			s.logger.Warn("system keyring unavailable; using file credential store", "path", s.filePath, "error", cause)
		}
	}

	if s.warnWriter == os.Stderr {
		processWarnMu.Lock()
		already := processWarnPaths[s.filePath]
		if !already {
			processWarnPaths[s.filePath] = true
		}
		processWarnMu.Unlock()
		if !already {
			emit()
		}
		return
	}

	s.warnOnce.Do(emit)
}

func (s *fallbackStore) loadKeyringActiveLocked() (string, time.Time, uint64, string, error) {
	raw, err := s.keyring.Get(ServiceName, keyringActiveUser)
	if err != nil {
		return "", time.Time{}, 0, "", err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", time.Time{}, 0, "", nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var rec keyringActiveRecord
		if unmarshalErr := json.Unmarshal([]byte(trimmed), &rec); unmarshalErr != nil {
			return "", time.Time{}, 0, "", fmt.Errorf("decode keyring active selection: %w", unmarshalErr)
		}
		return normalizeProvider(rec.Provider), rec.UpdatedAt, rec.ActiveSeq, rec.ObservedFileActiveWriteID, nil
	}
	return normalizeProvider(trimmed), time.Time{}, 0, "", nil
}

func (s *fallbackStore) saveKeyringActiveLocked(provider string, ts time.Time, seq uint64, observedFileActiveWriteID string) error {
	data, err := json.Marshal(keyringActiveRecord{
		Provider:                  normalizeProvider(provider),
		UpdatedAt:                 ts,
		ActiveSeq:                 seq,
		ObservedFileActiveWriteID: observedFileActiveWriteID,
	})
	if err != nil {
		return fmt.Errorf("encode keyring active selection: %w", err)
	}
	return s.keyring.Set(ServiceName, keyringActiveUser, string(data))
}

func (s *fallbackStore) loadKeyringIndexLocked() (keyringIndex, error) {
	raw, err := s.keyring.Get(ServiceName, keyringIndexUser)
	if err != nil {
		if errors.Is(err, ErrKeyringNotFound) {
			return keyringIndex{}, nil
		}
		return keyringIndex{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return keyringIndex{}, nil
	}
	var idx keyringIndex
	if err := json.Unmarshal([]byte(raw), &idx); err != nil {
		return keyringIndex{}, fmt.Errorf("decode keyring index: %w", err)
	}
	return idx, nil
}

func (s *fallbackStore) saveKeyringIndexLocked(idx keyringIndex) error {
	data, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("encode keyring index: %w", err)
	}
	return s.keyring.Set(ServiceName, keyringIndexUser, string(data))
}

func providerKeyringUser(provider string) string {
	return keyringProviderPrefix + normalizeProvider(provider)
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func addUniqueSorted(items []string, val string) []string {
	for _, existing := range items {
		if existing == val {
			sort.Strings(items)
			return items
		}
	}
	items = append(items, val)
	sort.Strings(items)
	return items
}

func removeString(items []string, val string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != val {
			out = append(out, item)
		}
	}
	return out
}
