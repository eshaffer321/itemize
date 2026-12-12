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
	"time"

	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/google/uuid"
)

var (
	// ErrUnknownProvider indicates that no AuthProvider is registered under the requested name.
	ErrUnknownProvider = errors.New("unknown auth provider")
	// ErrFlowNotFound indicates that no active or tracked login flow matches the given ID.
	ErrFlowNotFound = errors.New("auth flow not found")
)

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
	Wait        func(ctx context.Context) (credentials.Record, error)
	Cancel      func()
}

// FlowSnapshot captures non-secret status for a tracked authentication flow.
type FlowSnapshot struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	State    string `json:"state"`
	AuthURL  string `json:"auth_url,omitempty"`
	Error    string `json:"error,omitempty"`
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

// Service coordinates provider login flows, status inspection, and logout against credentials.Store.
type Service struct {
	store     credentials.Store
	logger    *slog.Logger
	mu        sync.RWMutex
	providers map[string]AuthProvider
	flows     *flowtrack.Registry[*authFlow]
}

// NewService creates an AuthService backed by store.
func NewService(store credentials.Store, logger *slog.Logger) *Service {
	if store == nil {
		store = credentials.DefaultStore(logger)
	}
	return &Service{
		store:     store,
		logger:    logger,
		providers: make(map[string]AuthProvider),
		flows:     flowtrack.NewRegistry[*authFlow](flowtrack.DefaultMaxTerminal),
	}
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
func (s *Service) StartLogin(ctx context.Context, provider string, opts LoginOptions) (*PendingFlow, error) {
	key := normalizeProvider(provider)
	p, ok := s.Provider(key)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownProvider, strings.TrimSpace(provider))
	}

	flowCtx, cancel := context.WithCancel(ctx)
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
			ID:       flowID,
			Provider: key,
			State:    "pending",
			AuthURL:  flow.AuthURL,
		}, runCleanup, time.Now().UTC()),
	}

	s.flows.Put(flowID, tf, authFlowTerminalInfo)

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
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, resolveWaitFlowErr(tf, flowCtx, waitCtx, waitErr))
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
			return credentials.Record{}, s.markFlowFailedOrCanceled(tf, resolveWaitFlowErr(tf, flowCtx, waitCtx, err))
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
			commitCancelErr := flowCtx.Err()
			if commitCancelErr == nil {
				commitCancelErr = *te
			}
			if commitCancelErr == nil {
				commitCancelErr = execCtx.Err()
			}
			if snap.State == "canceled" || commitCancelErr != nil {
				if commitCancelErr == nil {
					commitCancelErr = context.Canceled
				}
				if errors.Is(commitCancelErr, context.Canceled) {
					snap.State = "canceled"
				} else {
					snap.State = "failed"
				}
				*te = commitCancelErr
				snap.Error = commitCancelErr.Error()
				snap.AuthURL = ""
				*cancelFn = nil
				*updatedAt = time.Now().UTC()
				commitAbortErr = commitCancelErr
				return
			}
			snap.State = "committing"
			snap.AuthURL = ""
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

		tf.WithLock(func(snap *FlowSnapshot, _ *error, _ *func(), updatedAt *time.Time) {
			snap.State = "completed"
			*updatedAt = time.Now().UTC()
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

// CancelFlow cancels an in-flight login flow by ID.
func (s *Service) CancelFlow(flowID string) error {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return ErrFlowNotFound
	}
	s.cancelTrackedFlow(tf, context.Canceled)
	return nil
}

// FlowStatus returns the current non-secret snapshot for a tracked login flow.
func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error) {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return FlowSnapshot{}, ErrFlowNotFound
	}
	return tf.Snapshot(nil), nil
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

// Logout removes saved credentials for provider from the store.
func (s *Service) Logout(ctx context.Context, provider string) error {
	key := normalizeProvider(provider)
	if key == "" {
		return errors.New("provider cannot be empty")
	}
	if credentials.IsNonAIProvider(key) {
		return fmt.Errorf("%q is not an AI provider credential; run 'itemize disconnect %s' instead", key, key)
	}
	if err := s.store.Delete(ctx, key); err != nil {
		return err
	}
	if s.logger != nil {
		s.logger.Info("removed AI credential", "provider", key)
	}
	return nil
}

func (s *Service) cancelTrackedFlow(tf *authFlow, cause error) {
	if cause == nil {
		cause = context.Canceled
	}
	canceled := tf.Cancel(time.Now().UTC(), cause, func(snap *FlowSnapshot, cause error) bool {
		if snap.State != "pending" {
			return false
		}
		if errors.Is(cause, context.Canceled) {
			snap.State = "canceled"
		} else {
			snap.State = "failed"
		}
		snap.Error = cause.Error()
		snap.AuthURL = ""
		return true
	})
	if canceled {
		s.flows.Prune(authFlowTerminalInfo)
	}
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
	return nil
}

func (s *Service) markFlowFailedOrCanceled(tf *authFlow, err error) error {
	var resolved error
	tf.WithLock(func(snap *FlowSnapshot, te *error, cancelFn *func(), updatedAt *time.Time) {
		if *te != nil {
			resolved = *te
			return
		}
		if snap.State == "canceled" || errors.Is(err, context.Canceled) {
			snap.State = "canceled"
		} else {
			snap.State = "failed"
		}
		*te = err
		snap.Error = err.Error()
		snap.AuthURL = ""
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
