// Package auth provides shared local AI authentication orchestration across
// CLI commands (`itemize auth`, `itemize init`) and HTTP handlers (`itemize serve`).
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/google/uuid"
)

// DefaultFlowTimeout is the default lifetime for an initiated OAuth login flow,
// matching the loopback callback listener's 5-minute timeout.
const DefaultFlowTimeout = flowtrack.DefaultFlowTimeout

var (
	// ErrUnknownProvider indicates that no AuthProvider is registered under the requested name.
	ErrUnknownProvider = errors.New("unknown auth provider")
	// ErrFlowNotFound indicates that no active or tracked login flow matches the given ID.
	ErrFlowNotFound = errors.New("auth flow not found")
	// ErrFlowNotCancellable indicates that the flow is already committing or in a terminal state.
	ErrFlowNotCancellable = errors.New("auth flow is not cancellable")
	// ErrTooManyFlows indicates that the global cap of concurrent pending login flows has been reached.
	ErrTooManyFlows = flowtrack.ErrTooManyFlows
	// ErrFlowExpired marks a provider-internal callback wait timeout so Service
	// records the flow as "expired" while flowCtx is still live, distinct from
	// upstream token-exchange or validation timeouts (recorded as "failed").
	ErrFlowExpired = errors.New("auth flow expired")
)

// WrapCallbackWaitError wraps a provider-internal callback timeout with
// ErrFlowExpired when waitCtx is still live, preserving context.DeadlineExceeded
// while leaving caller cancellations/deadlines and other errors untouched.
func WrapCallbackWaitError(waitCtx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && (waitCtx == nil || waitCtx.Err() == nil) {
		return fmt.Errorf("%w: %w", ErrFlowExpired, err)
	}
	return err
}

// LoginOptions configures a provider login flow.
type LoginOptions struct {
	Model       string
	NoBrowser   bool
	Timeout     time.Duration
	OpenBrowser func(ctx context.Context, authURL string) error
	OnPrompt    func(authURL string)
}

// PendingFlow represents an initiated, in-flight authentication flow.
type PendingFlow struct {
	ID          string
	Provider    string
	DisplayName string
	AuthURL     string
	RedirectURI string
	ExpiresAt   time.Time
	Wait        func(ctx context.Context) (credentials.Record, error)
	Cancel      func()
}

// FlowSnapshot captures non-secret status for a tracked authentication flow.
type FlowSnapshot struct {
	ID          string                      `json:"id"`
	Provider    string                      `json:"provider"`
	State       string                      `json:"state"`
	AuthURL     string                      `json:"auth_url,omitempty"`
	RedirectURI string                      `json:"redirect_uri,omitempty"`
	ExpiresAt   time.Time                   `json:"expires_at,omitzero"`
	Credential  *credentials.RedactedStatus `json:"credential,omitempty"`
	Error       string                      `json:"error,omitempty"`
}

// AuthProvider is implemented by concrete OAuth/credential providers in #179/#180.
type AuthProvider interface {
	Name() string
	DisplayName() string
	StartLogin(ctx context.Context, opts LoginOptions) (*PendingFlow, error)
	Validate(ctx context.Context, rec *credentials.Record) error
}

// AuthStatus summarizes the local credential store and redacted provider entries.
type AuthStatus struct {
	Store               credentials.StoreInfo        `json:"store"`
	ActiveProvider      string                       `json:"active_provider,omitempty"`
	Credentials         []credentials.RedactedStatus `json:"credentials"`
	RegisteredProviders []string                     `json:"registered_providers"`
}

type authFlow struct {
	*flowtrack.Flow[FlowSnapshot]
	waiting bool
}

func authFlowTerminalInfo(af *authFlow) (bool, time.Time) {
	var isTerm bool
	var ts time.Time
	af.WithLock(func(snap *FlowSnapshot, _ *error, _ *func(), updatedAt *time.Time) {
		isTerm = snap.State != "pending" && snap.State != "committing"
		ts = *updatedAt
	})
	return isTerm, ts
}

type activeRecordSetter interface {
	SetActiveRecord(ctx context.Context, rec credentials.Record) error
}

type statusSnapshotReader interface {
	StatusSnapshot(ctx context.Context) (credentials.StoreInfo, []credentials.RedactedStatus, string, error)
}

type providerState struct {
	mu        sync.Mutex
	logoutGen atomic.Uint64
}

// Service coordinates provider login flows, status inspection, and logout against credentials.Store.
type Service struct {
	store          credentials.Store
	logger         *slog.Logger
	mu             sync.RWMutex
	providers      map[string]AuthProvider
	providerStates map[string]*providerState
	flows          *flowtrack.Registry[*authFlow]
}

// NewService creates an AuthService backed by store.
func NewService(store credentials.Store, logger *slog.Logger) *Service {
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	return &Service{
		store:          store,
		logger:         logger,
		providers:      make(map[string]AuthProvider),
		providerStates: make(map[string]*providerState),
		flows:          flowtrack.NewRegistry[*authFlow](flowtrack.DefaultMaxTerminal),
	}
}

func (s *Service) providerStateFor(key string) *providerState {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.providerStates[key]
	if !ok {
		ps = &providerState{}
		s.providerStates[key] = ps
	}
	return ps
}

// Store returns the underlying credential store used by this service.
func (s *Service) Store() credentials.Store {
	return s.store
}

// SaveActiveRecord atomically persists rec and activates its provider in the
// underlying store. It returns an error if ctx is canceled, rec.Provider is
// empty, or the store does not support atomic save-and-activate.
func (s *Service) SaveActiveRecord(ctx context.Context, rec credentials.Record) error {
	_, err := s.commitActiveRecord(ctx, rec)
	return err
}

// SelectLocal atomically persists a local OpenAI-compatible server record
// (ollama or lmstudio) as KindLocal and activates it in the credential store.
func (s *Service) SelectLocal(ctx context.Context, provider, baseURL, model string) (credentials.RedactedStatus, error) {
	key := normalizeProvider(provider)
	if key != credentials.ProviderOllama && key != credentials.ProviderLMStudio {
		return credentials.RedactedStatus{}, fmt.Errorf("unsupported local provider %q", strings.TrimSpace(provider))
	}
	trimmedURL := strings.TrimSpace(baseURL)
	if trimmedURL == "" {
		return credentials.RedactedStatus{}, errors.New("base_url cannot be empty")
	}
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return credentials.RedactedStatus{}, errors.New("model cannot be empty")
	}
	now := time.Now().UTC()
	rec := credentials.Record{
		Provider:  key,
		Kind:      credentials.KindLocal,
		BaseURL:   trimmedURL,
		Model:     trimmedModel,
		UpdatedAt: now,
	}
	committed, err := s.commitActiveRecord(ctx, rec)
	if !committed {
		return credentials.RedactedStatus{}, err
	}
	return rec.Redacted(now), err
}

func (s *Service) requireAtomicStore() (activeRecordSetter, error) {
	atomicStore, ok := s.store.(activeRecordSetter)
	if !ok {
		return nil, errors.New("credential store does not support atomic save and activation")
	}
	return atomicStore, nil
}

func (s *Service) commitActiveRecord(ctx context.Context, rec credentials.Record) (committed bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := normalizeProvider(rec.Provider)
	if key == "" {
		return false, errors.New("provider cannot be empty")
	}
	rec.Provider = key
	if credentials.IsNonAIRecord(rec) {
		return false, fmt.Errorf("%w: %q", credentials.ErrNonAIProvider, key)
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	}
	atomicStore, err := s.requireAtomicStore()
	if err != nil {
		return false, err
	}
	err = atomicStore.SetActiveRecord(ctx, rec)
	isCleanup := credentials.IsFallbackCleanupError(err)
	committed = err == nil || isCleanup
	if committed && s.logger != nil {
		storeName := s.store.BackendName()
		if isCleanup {
			storeName = credentials.BackendKeyring
		}
		s.logger.Info("saved AI credential", "provider", rec.Provider, "store", storeName)
	}
	return committed, err
}

// RegisterProvider registers a concrete AuthProvider by its normalized Name().
func (s *Service) RegisterProvider(p AuthProvider) {
	if p == nil {
		return
	}
	name := normalizeProvider(p.Name())
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providers[name] = p
}

// Provider returns the registered AuthProvider for name, if any.
func (s *Service) Provider(name string) (AuthProvider, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.providers[normalizeProvider(name)]
	return p, ok
}

// Providers returns the sorted list of registered provider names.
func (s *Service) Providers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.providers))
	for name := range s.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// StartLogin initiates a login flow for provider without blocking on user consent.
// It replaces any prior pending flow for the same provider and enforces a global
// cap of flowtrack.DefaultMaxConcurrent concurrent pending flows across distinct providers.
func (s *Service) StartLogin(ctx context.Context, provider string, opts LoginOptions) (*PendingFlow, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := normalizeProvider(provider)
	p, ok := s.Provider(key)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownProvider, strings.TrimSpace(provider))
	}
	// Fast-fail before p.StartLogin opens an ephemeral loopback listener when the
	// global cap is already full; PutWithPolicy enforces the same cap atomically.
	if s.flows.Count(func(tf *authFlow) bool { return isPendingOtherProvider(tf, key) }) >= flowtrack.DefaultMaxConcurrent {
		return nil, ErrTooManyFlows
	}

	ps := s.providerStateFor(key)
	// Record the provider's logout generation before provider setup so a Logout
	// that finishes while p.StartLogin is opening its listener aborts registration.
	startGen := ps.logoutGen.Load()

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFlowTimeout
	}
	opts.Timeout = timeout
	flowCtx, cancel := context.WithTimeout(ctx, timeout)
	expiresAt, _ := flowCtx.Deadline()
	expiresAt = expiresAt.UTC()

	flow, err := p.StartLogin(flowCtx, opts)
	if err != nil {
		cancel()
		return nil, err
	}
	if flow == nil || flow.Wait == nil {
		cancel()
		if flow != nil && flow.Cancel != nil {
			flow.Cancel()
		}
		return nil, fmt.Errorf("provider %q returned an incomplete login flow", key)
	}

	// Assign each StartLogin attempt a fresh unique public ID so delayed CancelFlow /
	// FlowStatus calls from an earlier attempt can never target a later attempt even
	// if the provider reuses its own internal ID.
	flowID := fmt.Sprintf("%s-%s", key, uuid.NewString())
	flow.ID = flowID
	flow.Provider = key
	flow.ExpiresAt = expiresAt
	if flow.DisplayName == "" {
		flow.DisplayName = p.DisplayName()
	}

	userCancel := flow.Cancel
	var cleanupOnce sync.Once
	runCleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			if userCancel != nil {
				userCancel()
			}
		})
	}

	tf := &authFlow{
		Flow: flowtrack.NewFlow(FlowSnapshot{
			ID:          flowID,
			Provider:    key,
			State:       "pending",
			AuthURL:     flow.AuthURL,
			RedirectURI: flow.RedirectURI,
			ExpiresAt:   expiresAt,
		}, runCleanup, time.Now().UTC()),
	}

	// Serialize registration with Logout for the same provider so a concurrent
	// Logout cannot finish deleting credentials right before a new flow inserts.
	// Lock order is strictly providerState.mu -> s.flows.mu -> flow.mu; replaced
	// cancel hooks (which may call listener.Close) execute after releasing all locks.
	ps.mu.Lock()
	var replacedCancels []func()
	putErr := s.flows.PutWithPolicy(flowID, tf, flowtrack.PutPolicy[*authFlow]{
		MaxActive: flowtrack.DefaultMaxConcurrent,
		Precheck: func() error {
			// Check flowCtx (covers both parent ctx cancellation and opts.Timeout expiry)
			// so a slow provider StartLogin that already expired never evicts a live flow.
			if err := flowCtx.Err(); err != nil {
				return err
			}
			if ps.logoutGen.Load() != startGen {
				return context.Canceled
			}
			return nil
		},
		CountsTowardCap: func(existing *authFlow) bool {
			return isPendingOtherProvider(existing, key)
		},
		OnAdmit: func(flows map[string]*authFlow) {
			now := time.Now().UTC()
			for _, existing := range flows {
				if existing.Snapshot(nil).Provider != key {
					continue
				}
				if ok, cancelFn := existing.MarkCanceled(now, context.Canceled, applyAuthFlowCanceled); ok && cancelFn != nil {
					replacedCancels = append(replacedCancels, cancelFn)
				}
			}
		},
		TerminalInfo: authFlowTerminalInfo,
	})
	ps.mu.Unlock()
	if putErr != nil {
		runCleanup()
		return nil, putErr
	}
	for _, fn := range replacedCancels {
		fn()
	}

	stopFlowObs := context.AfterFunc(flowCtx, func() {
		s.cancelTrackedFlow(tf, flowCtx.Err())
	})

	flow.Cancel = func() {
		s.cancelTrackedFlow(tf, context.Canceled)
	}

	origWait := flow.Wait
	flow.Wait = func(waitCtx context.Context) (credentials.Record, error) {
		var (
			alreadyWaiting bool
			notPending     bool
			termErr        error
			state          string
		)
		tf.WithLock(func(snap *FlowSnapshot, te *error, _ *func(), _ *time.Time) {
			if tf.waiting {
				alreadyWaiting = true
				return
			}
			if snap.State != "pending" {
				notPending = true
				termErr = *te
				state = snap.State
				return
			}
			tf.waiting = true
		})
		if alreadyWaiting {
			return credentials.Record{}, errors.New("auth flow Wait may only be called once")
		}
		if notPending {
			runCleanup()
			if termErr != nil {
				return credentials.Record{}, termErr
			}
			if err := flowCtx.Err(); err != nil {
				return credentials.Record{}, err
			}
			if state == "canceled" {
				return credentials.Record{}, context.Canceled
			}
			if state == "expired" {
				return credentials.Record{}, context.DeadlineExceeded
			}
			return credentials.Record{}, fmt.Errorf("auth flow %q is already %s", flowID, state)
		}

		defer stopFlowObs()
		defer runCleanup()
		execCtx, execCancel := context.WithCancel(waitCtx)
		stop := context.AfterFunc(flowCtx, execCancel)
		defer stop()
		defer execCancel()

		if err := flowCtx.Err(); err != nil {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		}
		if err := flowCanceledOrErr(tf, execCtx); err != nil {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		}

		rec, waitErr := origWait(execCtx)
		if waitErr != nil {
			resolvedErr := resolveWaitFlowErr(tf, flowCtx, waitCtx, waitErr)
			// Only treat a deadline inside origWait as "expired" when flowCtx/waitCtx
			// elapsed or the provider marked a callback-listener timeout with ErrFlowExpired;
			// upstream token-exchange timeouts on a live flow stay "failed".
			allowExpired := flowCtx.Err() != nil || waitCtx.Err() != nil || errors.Is(waitErr, ErrFlowExpired)
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, resolvedErr, allowExpired)
		}
		if err := flowCtx.Err(); err != nil {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		}
		if err := flowCanceledOrErr(tf, execCtx); err != nil {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		}
		if norm := normalizeProvider(rec.Provider); norm == "" {
			rec.Provider = key
		} else if norm != key {
			err := fmt.Errorf("provider %q returned credential for mismatched provider %q", key, rec.Provider)
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		} else {
			rec.Provider = key
		}
		if err := p.Validate(execCtx, &rec); err != nil {
			valErr := resolveWaitFlowErr(tf, flowCtx, waitCtx, err)
			// An internal deadline inside Validate while flowCtx and waitCtx are still
			// live is a provider timeout ("failed"), not OAuth consent expiry.
			allowExpired := flowCtx.Err() != nil || waitCtx.Err() != nil
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, valErr, allowExpired)
		}
		if norm := normalizeProvider(rec.Provider); norm == "" {
			rec.Provider = key
		} else if norm != key {
			err := fmt.Errorf("provider %q validation changed credential provider to %q", key, rec.Provider)
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		} else {
			rec.Provider = key
		}

		if _, err := s.requireAtomicStore(); err != nil {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, err)
		}

		// Commit point: transition atomically out of "pending" to "committing"
		// and clear cancel so CancelFlow / flow.Cancel cannot abort store writes.
		var commitAbortErr error
		tf.WithLock(func(snap *FlowSnapshot, te *error, cancelFn *func(), updatedAt *time.Time) {
			// Preserve an already-recorded terminal state (e.g., "canceled") even if
			// flowCtx subsequently hits its deadline before runCleanup invokes cancel.
			if snap.State == "canceled" || snap.State == "expired" || *te != nil {
				err := *te
				if err == nil {
					if snap.State == "expired" {
						err = context.DeadlineExceeded
					} else {
						err = context.Canceled
					}
				}
				snap.AuthURL = ""
				snap.RedirectURI = ""
				*cancelFn = nil
				commitAbortErr = err
				return
			}
			commitCancelErr := flowCtx.Err()
			if commitCancelErr == nil {
				commitCancelErr = execCtx.Err()
			}
			if commitCancelErr != nil {
				snap.State = terminalStateForErr(commitCancelErr)
				*te = commitCancelErr
				snap.Error = commitCancelErr.Error()
				snap.AuthURL = ""
				snap.RedirectURI = ""
				*cancelFn = nil
				*updatedAt = time.Now().UTC()
				commitAbortErr = commitCancelErr
				return
			}
			snap.State = "committing"
			snap.AuthURL = ""
			snap.RedirectURI = ""
			*cancelFn = nil
			*updatedAt = time.Now().UTC()
		})
		if commitAbortErr != nil {
			s.flows.Prune(authFlowTerminalInfo)
			return credentials.Record{}, commitAbortErr
		}
		stopFlowObs()

		if m := strings.TrimSpace(opts.Model); m != "" {
			rec.Model = m
		}
		rec.UpdatedAt = time.Now().UTC()

		// Once committed, decouple persistence from caller/start contexts with a bounded write timeout.
		writeCtx, writeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		committed, writeErr := s.commitActiveRecord(writeCtx, rec)
		writeCancel()
		if !committed {
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, writeErr)
		}

		now := time.Now().UTC()
		redacted := rec.Redacted(now)
		tf.WithLock(func(snap *FlowSnapshot, _ *error, _ *func(), updatedAt *time.Time) {
			snap.State = "completed"
			snap.Credential = &redacted
			*updatedAt = now
		})
		s.flows.Prune(authFlowTerminalInfo)
		return rec, writeErr
	}

	return flow, nil
}

// Login runs a complete interactive login flow for provider, opening the browser
// unless NoBrowser is true while always providing the manual URL fallback prompt.
func (s *Service) Login(ctx context.Context, provider string, opts LoginOptions) (credentials.RedactedStatus, error) {
	flow, err := s.StartLogin(ctx, provider, opts)
	if err != nil {
		return credentials.RedactedStatus{}, err
	}
	defer func() {
		if flow.Cancel != nil {
			flow.Cancel()
		}
	}()

	if flow.AuthURL != "" {
		if !opts.NoBrowser && opts.OpenBrowser != nil {
			if openErr := opts.OpenBrowser(ctx, flow.AuthURL); openErr != nil && s.logger != nil {
				s.logger.Debug("browser launch failed; falling back to manual URL prompt", "error", openErr)
			}
		}
		if opts.OnPrompt != nil {
			opts.OnPrompt(flow.AuthURL)
		}
	}

	rec, err := flow.Wait(ctx)
	if err != nil {
		if credentials.IsFallbackCleanupError(err) {
			return rec.Redacted(time.Now().UTC()), err
		}
		return credentials.RedactedStatus{}, err
	}
	return rec.Redacted(time.Now().UTC()), nil
}

// CancelFlow cancels an in-flight pending login flow by ID. It returns
// ErrFlowNotFound if the ID is unknown and ErrFlowNotCancellable if the flow is
// already committing or in a terminal state.
func (s *Service) CancelFlow(flowID string) error {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return ErrFlowNotFound
	}
	if !s.cancelTrackedFlow(tf, context.Canceled) {
		return ErrFlowNotCancellable
	}
	return nil
}

// CancelAllFlows cancels every pending login flow and runs its cleanup hook
// (closing ephemeral loopback listeners). Committing and terminal flows are left untouched.
func (s *Service) CancelAllFlows() {
	s.flows.CancelAll(func(tf *authFlow) {
		s.cancelTrackedFlow(tf, context.Canceled)
	})
}

// FlowStatus returns the current non-secret snapshot for a tracked login flow.
func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error) {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return FlowSnapshot{}, ErrFlowNotFound
	}
	return tf.Snapshot(cloneFlowSnapshot), nil
}

// Status returns the current store metadata and all redacted stored credentials.
func (s *Service) Status(ctx context.Context) (AuthStatus, error) {
	var (
		info   credentials.StoreInfo
		creds  []credentials.RedactedStatus
		active string
		err    error
	)
	if snapReader, ok := s.store.(statusSnapshotReader); ok {
		info, creds, active, err = snapReader.StatusSnapshot(ctx)
		if err != nil {
			return AuthStatus{}, err
		}
	} else {
		info = s.store.Info(ctx)
		creds, err = s.store.List(ctx)
		if err != nil {
			return AuthStatus{}, err
		}
		active, err = s.store.GetActive(ctx)
		if err != nil {
			return AuthStatus{}, err
		}
	}
	filtered := make([]credentials.RedactedStatus, 0, len(creds))
	nonAIKeys := make(map[string]struct{})
	for _, c := range creds {
		if c.IsNonAI() {
			nonAIKeys[normalizeProvider(c.Provider)] = struct{}{}
			continue
		}
		filtered = append(filtered, c)
	}
	if _, isNonAI := nonAIKeys[normalizeProvider(active)]; isNonAI || credentials.IsNonAIProvider(active) {
		active = ""
	}
	return AuthStatus{
		Store:               info,
		ActiveProvider:      active,
		Credentials:         filtered,
		RegisteredProviders: s.Providers(),
	}, nil
}

// Logout cancels any pending login flow for provider, rejects with
// ErrFlowNotCancellable if a matching flow is currently committing, and removes
// saved credentials for provider from the store (succeeding even if none exist).
func (s *Service) Logout(ctx context.Context, provider string) error {
	return s.logout(ctx, provider, false)
}

// LogoutExisting behaves like Logout, except it returns credentials.ErrNotFound
// after checking for committing flows and canceling any pending flows when no
// saved credential exists for provider.
func (s *Service) LogoutExisting(ctx context.Context, provider string) error {
	return s.logout(ctx, provider, true)
}

func (s *Service) logout(ctx context.Context, provider string, requireExisting bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := normalizeProvider(provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	if credentials.IsNonAIProvider(key) {
		return fmt.Errorf("%q is not an AI provider credential; run 'itemize disconnect %s' instead", key, key)
	}

	ps := s.providerStateFor(key)
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	for _, tf := range s.flows.Snapshot() {
		snap := tf.Snapshot(nil)
		if snap.Provider != key {
			continue
		}
		if snap.State == "committing" {
			return ErrFlowNotCancellable
		}
		if snap.State == "pending" && !s.cancelTrackedFlow(tf, context.Canceled) {
			if tf.Snapshot(nil).State == "committing" {
				return ErrFlowNotCancellable
			}
		}
	}
	// Invalidate any StartLogin that entered provider setup before this logout.
	ps.logoutGen.Add(1)

	if requireExisting {
		rec, err := s.store.Get(ctx, key)
		if err != nil {
			return err
		}
		if rec == nil {
			return credentials.ErrNotFound
		}
	}

	if err := s.store.Delete(ctx, key); err != nil {
		return err
	}
	if s.logger != nil {
		s.logger.Info("removed AI credential", "provider", key)
	}
	return nil
}

func isPendingOtherProvider(tf *authFlow, provider string) bool {
	var match bool
	tf.WithLock(func(snap *FlowSnapshot, _ *error, _ *func(), _ *time.Time) {
		match = snap.State == "pending" && snap.Provider != provider
	})
	return match
}

func cloneFlowSnapshot(snap FlowSnapshot) FlowSnapshot {
	if snap.Credential != nil {
		cp := *snap.Credential
		if len(cp.Scopes) > 0 {
			cp.Scopes = append([]string(nil), cp.Scopes...)
		}
		snap.Credential = &cp
	}
	return snap
}

func terminalStateForErr(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrFlowExpired):
		return "expired"
	default:
		return "failed"
	}
}

func applyAuthFlowCanceled(snap *FlowSnapshot, cause error) bool {
	if snap.State != "pending" {
		return false
	}
	snap.State = terminalStateForErr(cause)
	snap.Error = cause.Error()
	snap.AuthURL = ""
	snap.RedirectURI = ""
	return true
}

func (s *Service) cancelTrackedFlow(tf *authFlow, cause error) bool {
	if cause == nil {
		cause = context.Canceled
	}
	canceled := tf.Cancel(time.Now().UTC(), cause, applyAuthFlowCanceled)
	if canceled {
		s.flows.Prune(authFlowTerminalInfo)
	}
	return canceled
}

func resolveWaitFlowErr(tf *authFlow, flowCtx, waitCtx context.Context, err error) error {
	if ctxErr := flowCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
		return ctxErr
	}
	if cancelErr := flowCanceledOrErr(tf, waitCtx); cancelErr != nil {
		return cancelErr
	}
	return err
}

func flowCanceledOrErr(tf *authFlow, ctx context.Context) error {
	var (
		termErr error
		state   string
	)
	tf.WithLock(func(snap *FlowSnapshot, te *error, _ *func(), _ *time.Time) {
		termErr = *te
		state = snap.State
	})
	if termErr != nil {
		return termErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if state == "canceled" {
		return context.Canceled
	}
	if state == "expired" {
		return context.DeadlineExceeded
	}
	return nil
}

func (s *Service) markFlowFailedOrCanceled(tf *authFlow, err error, allowExpired ...bool) error {
	canExpire := len(allowExpired) == 0 || allowExpired[0]
	var resolved error
	tf.WithLock(func(snap *FlowSnapshot, te *error, cancelFn *func(), updatedAt *time.Time) {
		if *te != nil {
			resolved = *te
			return
		}
		switch snap.State {
		case "committing":
			// A write timeout or error after the commit boundary is a persistence
			// failure, not an expired user-consent flow.
			snap.State = "failed"
		case "canceled", "expired":
		default:
			if !canExpire && errors.Is(err, context.DeadlineExceeded) {
				snap.State = "failed"
			} else {
				snap.State = terminalStateForErr(err)
			}
		}
		*te = err
		snap.Error = err.Error()
		snap.AuthURL = ""
		snap.RedirectURI = ""
		*cancelFn = nil
		*updatedAt = time.Now().UTC()
		resolved = err
	})
	s.flows.Prune(authFlowTerminalInfo)
	return resolved
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
