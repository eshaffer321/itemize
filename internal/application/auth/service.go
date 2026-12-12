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

	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/google/uuid"
)

var (
	// ErrUnknownProvider indicates that no AuthProvider is registered under the requested name.
	ErrUnknownProvider = errors.New("unknown auth provider")
	// ErrFlowNotFound indicates that no active or tracked login flow matches the given ID.
	ErrFlowNotFound = errors.New("auth flow not found")
)

const maxTrackedTerminalFlows = 64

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

type trackedFlow struct {
	mu        sync.Mutex
	snapshot  FlowSnapshot
	cancel    func()
	termErr   error
	waiting   bool
	updatedAt time.Time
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
	flows     map[string]*trackedFlow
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
		flows:     make(map[string]*trackedFlow),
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
	if rec.Kind == credentials.KindSessionCookie || credentials.IsNonAIProvider(key) {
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

	tf := &trackedFlow{
		snapshot: FlowSnapshot{
			ID:       flowID,
			Provider: key,
			State:    "pending",
			AuthURL:  flow.AuthURL,
		},
		cancel:    runCleanup,
		updatedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	s.flows[flowID] = tf
	s.pruneTerminalFlowsLocked()
	s.mu.Unlock()

	stopFlowObs := context.AfterFunc(flowCtx, func() {
		s.cancelTrackedFlow(tf, flowCtx.Err())
	})

	flow.Cancel = func() {
		s.cancelTrackedFlow(tf, context.Canceled)
	}

	origWait := flow.Wait
	flow.Wait = func(waitCtx context.Context) (credentials.Record, error) {
		tf.mu.Lock()
		if tf.waiting {
			tf.mu.Unlock()
			return credentials.Record{}, errors.New("auth flow Wait may only be called once")
		}
		if tf.snapshot.State != "pending" {
			termErr := tf.termErr
			state := tf.snapshot.State
			tf.mu.Unlock()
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
		tf.waiting = true
		tf.mu.Unlock()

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
		// and clear tf.cancel so CancelFlow / flow.Cancel cannot abort store writes.
		tf.mu.Lock()
		commitCancelErr := flowCtx.Err()
		if commitCancelErr == nil {
			commitCancelErr = tf.termErr
		}
		if commitCancelErr == nil {
			commitCancelErr = execCtx.Err()
		}
		if tf.snapshot.State == "canceled" || commitCancelErr != nil {
			if commitCancelErr == nil {
				commitCancelErr = context.Canceled
			}
			if errors.Is(commitCancelErr, context.Canceled) {
				tf.snapshot.State = "canceled"
			} else {
				tf.snapshot.State = "failed"
			}
			tf.termErr = commitCancelErr
			tf.snapshot.Error = commitCancelErr.Error()
			tf.snapshot.AuthURL = ""
			tf.cancel = nil
			tf.updatedAt = time.Now().UTC()
			tf.mu.Unlock()
			s.pruneTerminalFlows()
			return credentials.Record{}, commitCancelErr
		}
		tf.snapshot.State = "committing"
		tf.snapshot.AuthURL = ""
		tf.cancel = nil
		tf.updatedAt = time.Now().UTC()
		tf.mu.Unlock()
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

		tf.mu.Lock()
		tf.snapshot.State = "completed"
		tf.updatedAt = time.Now().UTC()
		tf.mu.Unlock()
		s.pruneTerminalFlows()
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
	s.mu.RLock()
	tf, ok := s.flows[strings.TrimSpace(flowID)]
	s.mu.RUnlock()
	if !ok {
		return ErrFlowNotFound
	}
	s.cancelTrackedFlow(tf, context.Canceled)
	return nil
}

// FlowStatus returns the current non-secret snapshot for a tracked login flow.
func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error) {
	s.mu.RLock()
	tf, ok := s.flows[strings.TrimSpace(flowID)]
	s.mu.RUnlock()
	if !ok {
		return FlowSnapshot{}, ErrFlowNotFound
	}
	tf.mu.Lock()
	defer tf.mu.Unlock()
	return tf.snapshot, nil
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
		if c.Kind == credentials.KindSessionCookie || credentials.IsNonAIProvider(c.Provider) {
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

func (s *Service) pruneTerminalFlows() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneTerminalFlowsLocked()
}

func (s *Service) pruneTerminalFlowsLocked() {
	if len(s.flows) <= maxTrackedTerminalFlows {
		return
	}
	type terminalEntry struct {
		id        string
		updatedAt time.Time
	}
	var terminal []terminalEntry
	for id, tf := range s.flows {
		tf.mu.Lock()
		state := tf.snapshot.State
		ts := tf.updatedAt
		tf.mu.Unlock()
		if state != "pending" && state != "committing" {
			terminal = append(terminal, terminalEntry{id: id, updatedAt: ts})
		}
	}
	if len(terminal) <= maxTrackedTerminalFlows {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].updatedAt.Before(terminal[j].updatedAt)
	})
	for i := 0; i < len(terminal)-maxTrackedTerminalFlows; i++ {
		delete(s.flows, terminal[i].id)
	}
}

func (s *Service) cancelTrackedFlow(tf *trackedFlow, cause error) {
	if cause == nil {
		cause = context.Canceled
	}
	tf.mu.Lock()
	if tf.snapshot.State != "pending" {
		tf.mu.Unlock()
		return
	}
	if errors.Is(cause, context.Canceled) {
		tf.snapshot.State = "canceled"
	} else {
		tf.snapshot.State = "failed"
	}
	tf.termErr = cause
	tf.snapshot.Error = cause.Error()
	tf.snapshot.AuthURL = ""
	cancel := tf.cancel
	tf.cancel = nil
	tf.updatedAt = time.Now().UTC()
	tf.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.pruneTerminalFlows()
}

func resolveWaitFlowErr(tf *trackedFlow, flowCtx, waitCtx context.Context, err error) error {
	if ctxErr := flowCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
		return ctxErr
	}
	if cancelErr := flowCanceledOrErr(tf, waitCtx); cancelErr != nil {
		return cancelErr
	}
	return err
}

func flowCanceledOrErr(tf *trackedFlow, ctx context.Context) error {
	tf.mu.Lock()
	termErr := tf.termErr
	state := tf.snapshot.State
	tf.mu.Unlock()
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

func (s *Service) markFlowFailedOrCanceled(tf *trackedFlow, err error) error {
	tf.mu.Lock()
	if tf.termErr != nil {
		resolved := tf.termErr
		tf.mu.Unlock()
		return resolved
	}
	if tf.snapshot.State == "canceled" || errors.Is(err, context.Canceled) {
		tf.snapshot.State = "canceled"
	} else {
		tf.snapshot.State = "failed"
	}
	tf.termErr = err
	tf.snapshot.Error = err.Error()
	tf.snapshot.AuthURL = ""
	tf.cancel = nil
	tf.updatedAt = time.Now().UTC()
	tf.mu.Unlock()
	s.pruneTerminalFlows()
	return err
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
