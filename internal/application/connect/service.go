// Package connect orchestrates human-in-the-loop guided browser and paste login
// flows for Monarch and retail providers across CLI commands and future HTTP APIs.
package connect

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
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/google/uuid"
)

const (
	StateStarting        = "starting"
	StateWaitingForLogin = "waiting_for_login"
	StateValidating      = "validating"
	StateCommitting      = "committing"
	StateCompleted       = "completed"
	StateFailed          = "failed"
	StateCanceled        = "canceled"
	StateExpired         = "expired"

	DefaultFlowTimeout = flowtrack.DefaultFlowTimeout
	commitWriteTimeout = 30 * time.Second
	defaultReplaceWait = 3 * time.Second
)

var (
	ErrUnknownTarget      = errors.New("unknown connect target")
	ErrFlowNotFound       = errors.New("connect flow not found")
	ErrFlowNotCancellable = errors.New("connect flow is not cancellable")
	ErrFlowCommitting     = errors.New("connect flow for this target is already committing")
	ErrFlowStillStopping  = errors.New("previous connect flow is still stopping")
	ErrTooManyFlows       = flowtrack.ErrTooManyFlows
	ErrPasteUnsupported   = errors.New("target does not support -paste")
	ErrAccountUnsupported = errors.New("target does not support -account")
	ErrAccountRequired    = errors.New("target requires -account")
	ErrInvalidAccountName = targets.ErrInvalidAccountName
	ErrNotConnected       = errors.New("target is not connected")
)

// Request configures a single guided connect flow.
type Request struct {
	Target         string
	Account        string          // normalized via Connector.NormalizeAccount; validated via targets.IsValidAccountName
	BrowserPath    string          // CLI-only; NEVER exposed in HTTP DTOs
	ProfileDir     string          // CLI-only (amazon -import-browser-profile); NEVER exposed in HTTP DTOs
	CookieFile     string          // CLI-only (amazon -cookie-file); NEVER exposed in HTTP DTOs
	Headless       bool            // CLI-only (amazon -import-browser-profile -headless)
	PasteInput     string          // non-empty => skip browser and parse pasted Cookie/cURL
	SkipValidation bool            // CLI-only (legacy amazon -skip-auth-check)
	ForDisconnect  bool            // internal: set by Service.Disconnect so NormalizeAccount matches Disconnect target
	AdmissionCtx   context.Context // optional: cancels per-key lock/replacement wait without binding worker lifetime
	Timeout        time.Duration   // default 5m
	OnStatus       func(StatusEvent)
}

// StatusEvent carries live human-facing progress updates for a flow.
type StatusEvent struct {
	State   string
	Message string
}

// ConnectionSummary describes a successfully validated and saved connection.
type ConnectionSummary struct {
	Target          string         `json:"target"`
	Account         string         `json:"account,omitempty"`
	StorageBackend  string         `json:"storage_backend"`            // keyring | file
	StorageLocation string         `json:"storage_location,omitempty"` // omitted in HTTP DTOs
	ExpiresAt       time.Time      `json:"expires_at,omitzero"`
	ShadowWarning   string         `json:"shadow_warning,omitempty"`
	Details         map[string]any `json:"details,omitempty"` // secret-free counts only
}

// TargetStatus summarizes whether a target currently has saved credentials.
type TargetStatus struct {
	Connected bool      `json:"connected"`
	Accounts  []string  `json:"accounts,omitempty"`
	Source    string    `json:"source,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// TargetDescriptor advertises a registered connector's capabilities and live status.
type TargetDescriptor struct {
	Name             string        `json:"name"`
	DisplayName      string        `json:"display_name"`
	SupportsAccounts bool          `json:"supports_accounts"`
	SupportsPaste    bool          `json:"supports_paste"`
	Status           *TargetStatus `json:"status,omitempty"`
}

// FlowSnapshot is a secret-free point-in-time view of a tracked connect flow.
type FlowSnapshot struct {
	ID         string             `json:"flow_id"`
	Target     string             `json:"target"`
	Account    string             `json:"account,omitempty"`
	State      string             `json:"state"`
	Message    string             `json:"message,omitempty"`
	ExpiresAt  time.Time          `json:"expires_at,omitzero"`
	Connection *ConnectionSummary `json:"connection,omitempty"`
	Error      string             `json:"error,omitempty"`
}

// CommitFunc serializes credential persistence with CancelFlow. The service
// acquires the flow mutex, aborts without invoking fn if the flow is already
// canceled/expired, atomically transitions state to StateCommitting (making
// subsequent CancelFlow calls return ErrFlowNotCancellable), and invokes fn
// with a detached bounded write context (30s).
type CommitFunc func(fn func(writeCtx context.Context) error) error

// DisconnectSummary describes the exact credential artifact removed by Disconnect.
type DisconnectSummary struct {
	Target          string `json:"target"`
	Account         string `json:"account,omitempty"`
	StorageLocation string `json:"storage_location,omitempty"`
}

// Connector implements target-specific login harvesting, validation, and disconnect.
type Connector interface {
	Descriptor() TargetDescriptor
	NormalizeAccount(req Request) (string, error)
	Status(ctx context.Context) (TargetStatus, error)
	Connect(ctx context.Context, req Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error)
	Disconnect(ctx context.Context, account string) (*DisconnectSummary, error)
}

type flowKey struct {
	target  string
	account string
}

type connectFlow struct {
	*flowtrack.Flow[FlowSnapshot]
	key  flowKey
	done chan struct{}
}

func connectFlowTerminalInfo(cf *connectFlow) (bool, time.Time) {
	if !isFlowDone(cf) {
		return false, time.Time{}
	}
	var ts time.Time
	cf.WithLock(func(_ *FlowSnapshot, _ *error, _ *func(), updatedAt *time.Time) {
		ts = *updatedAt
	})
	return true, ts
}

func cloneFlowSnapshot(snap FlowSnapshot) FlowSnapshot {
	snap.Connection = cloneSummary(snap.Connection)
	return snap
}

// Service owns tracked connect flows, per-(target, account) serialization,
// commit/cancel barriers, and graceful cleanup across CLI and future HTTP callers.
type Service struct {
	logger      *slog.Logger
	replaceWait time.Duration
	now         func() time.Time

	mu           sync.RWMutex
	shuttingDown bool
	connectors   map[string]Connector
	keyLocks     map[flowKey]chan struct{}
	flows        *flowtrack.Registry[*connectFlow]

	wg sync.WaitGroup
}

// NewService creates a connect Service with no registered connectors.
func NewService(logger *slog.Logger) *Service {
	return &Service{
		logger:      logger,
		replaceWait: defaultReplaceWait,
		now:         time.Now,
		connectors:  make(map[string]Connector),
		keyLocks:    make(map[flowKey]chan struct{}),
		flows:       flowtrack.NewRegistry[*connectFlow](flowtrack.DefaultMaxTerminal),
	}
}

// Register registers a concrete Connector by its normalized Descriptor().Name.
func (s *Service) Register(c Connector) {
	if c == nil {
		return
	}
	name := normalizeTarget(c.Descriptor().Name)
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connectors[name] = c
}

func (s *Service) sortedConnectors() []Connector {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.connectors))
	for name := range s.connectors {
		names = append(names, name)
	}
	sort.Strings(names)
	list := make([]Connector, 0, len(names))
	for _, name := range names {
		list = append(list, s.connectors[name])
	}
	return list
}

// TargetDescriptors returns static descriptors for all registered targets in
// sorted order without invoking any connector's Status check or touching
// credential storage.
func (s *Service) TargetDescriptors() []TargetDescriptor {
	list := s.sortedConnectors()
	out := make([]TargetDescriptor, 0, len(list))
	for _, c := range list {
		out = append(out, c.Descriptor())
	}
	return out
}

// Targets returns descriptors and live statuses for all registered targets in sorted order.
func (s *Service) Targets(ctx context.Context) []TargetDescriptor {
	if ctx == nil {
		ctx = context.Background()
	}
	list := s.sortedConnectors()

	out := make([]TargetDescriptor, 0, len(list))
	for _, c := range list {
		desc := c.Descriptor()
		if st, err := c.Status(ctx); err == nil {
			stCopy := st
			desc.Status = &stCopy
		}
		out = append(out, desc)
	}
	return out
}

// Start validates req, replaces any non-committing active flow on the same
// normalized (target, account) key, spawns the connect worker goroutine, and
// returns immediately with FlowSnapshot{State: StateStarting}.
func (s *Service) Start(ctx context.Context, req Request) (FlowSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FlowSnapshot{}, err
	}
	admissionCtx := req.AdmissionCtx
	if admissionCtx == nil {
		admissionCtx = ctx
	}
	if err := admissionCtx.Err(); err != nil {
		return FlowSnapshot{}, err
	}

	target := normalizeTarget(req.Target)
	connector, ok := s.connector(target)
	if !ok {
		return FlowSnapshot{}, fmt.Errorf("%w: %q", ErrUnknownTarget, strings.TrimSpace(req.Target))
	}

	desc := connector.Descriptor()
	if req.PasteInput != "" {
		if !desc.SupportsPaste {
			return FlowSnapshot{}, fmt.Errorf("%w: %s", ErrPasteUnsupported, target)
		}
		if strings.TrimSpace(req.BrowserPath) != "" {
			return FlowSnapshot{}, errors.New("cannot combine -paste with -browser")
		}
	}

	normKey, err := connector.NormalizeAccount(req)
	if err != nil {
		return FlowSnapshot{}, err
	}

	waitCtx := admissionCtx
	if admissionCtx != ctx {
		var cancelWait context.CancelFunc
		waitCtx, cancelWait = context.WithCancel(admissionCtx)
		stopLink := context.AfterFunc(ctx, cancelWait)
		defer func() {
			stopLink()
			cancelWait()
		}()
	}

	key := flowKey{target: target, account: normKey}
	unlockKey, err := s.acquireKeyLock(waitCtx, key)
	if err != nil {
		return FlowSnapshot{}, err
	}
	defer unlockKey()

	if err := waitCtx.Err(); err != nil {
		return FlowSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return FlowSnapshot{}, err
	}

	if err := s.cancelAndAwaitKeyFlow(waitCtx, key, s.replaceWait); err != nil {
		return FlowSnapshot{}, err
	}

	if err := waitCtx.Err(); err != nil {
		return FlowSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return FlowSnapshot{}, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultFlowTimeout
	}
	now := s.now().UTC()
	expiresAt := now.Add(timeout)

	snapshotAccount := displayFlowAccount(req.Account, normKey)
	flowID := fmt.Sprintf("%s-%s", target, uuid.NewString())
	flowCtx, flowCancel := context.WithTimeout(ctx, timeout)

	initialSnap := FlowSnapshot{
		ID:        flowID,
		Target:    target,
		Account:   snapshotAccount,
		State:     StateStarting,
		ExpiresAt: expiresAt,
	}
	tf := &connectFlow{
		Flow: flowtrack.NewFlow(initialSnap, flowCancel, now),
		key:  key,
		done: make(chan struct{}),
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		flowCancel()
		return FlowSnapshot{}, context.Canceled
	}
	putErr := s.flows.PutWithPolicy(flowID, tf, flowtrack.PutPolicy[*connectFlow]{
		MaxActive: flowtrack.DefaultMaxConcurrent,
		CountsTowardCap: func(f *connectFlow) bool {
			return !isFlowDone(f)
		},
		TerminalInfo: connectFlowTerminalInfo,
	})
	if putErr != nil {
		s.mu.Unlock()
		flowCancel()
		return FlowSnapshot{}, putErr
	}
	s.wg.Add(1)
	s.mu.Unlock()

	workerReq := req
	workerReq.Target = target
	if snapshotAccount != "" {
		workerReq.Account = snapshotAccount
	}

	go s.runFlow(flowCtx, tf, connector, workerReq)

	return initialSnap, nil
}

// Wait blocks until flowID finishes or ctx is canceled, returning the saved
// ConnectionSummary or the flow's terminal error.
func (s *Service) Wait(ctx context.Context, flowID string) (*ConnectionSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return nil, ErrFlowNotFound
	}

	select {
	case <-tf.done:
	default:
		select {
		case <-tf.done:
		case <-ctx.Done():
			state := tf.Snapshot(nil).State
			if state != StateCommitting && state != StateCompleted {
				return nil, ctx.Err()
			}
			// A credential commit is already in progress or completed; wait (bounded
			// by commitWriteTimeout) for the detached commit write to settle rather
			// than falsely reporting cancellation after persisting credentials.
			timer := time.NewTimer(commitWriteTimeout)
			defer timer.Stop()
			select {
			case <-tf.done:
			case <-timer.C:
				return nil, ctx.Err()
			}
		}
	}

	var (
		snap    FlowSnapshot
		termErr error
	)
	tf.WithLock(func(s *FlowSnapshot, te *error, _ *func(), _ *time.Time) {
		snap = cloneFlowSnapshot(*s)
		termErr = *te
	})
	if snap.State == StateCompleted {
		return snap.Connection, nil
	}
	if termErr != nil {
		return nil, termErr
	}
	if snap.State == StateCanceled {
		return nil, context.Canceled
	}
	if snap.State == StateExpired {
		return nil, context.DeadlineExceeded
	}
	return nil, errors.New(snap.Error)
}

// FlowStatus returns a point-in-time snapshot of a tracked connect flow.
func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error) {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return FlowSnapshot{}, ErrFlowNotFound
	}
	return tf.Snapshot(cloneFlowSnapshot), nil
}

// CancelFlow cancels an active, non-committing flow by ID.
func (s *Service) CancelFlow(flowID string) error {
	tf, ok := s.flows.Get(flowID)
	if !ok {
		return ErrFlowNotFound
	}
	return s.cancelTrackedFlow(tf, context.Canceled)
}

// CancelAllFlows cancels every active non-committing flow and waits (bounded by
// ctx) for all active workers—including any currently committing flow—to finish
// cleanup before returning.
func (s *Service) CancelAllFlows(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()

	s.flows.CancelAll(func(tf *connectFlow) {
		_ = s.cancelTrackedFlow(tf, context.Canceled)
	})

	allDone := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(allDone)
	}()

	select {
	case <-allDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Disconnect serializes per normalized (target, account), rejects if a matching
// flow is committing, cancels and awaits any matching active flow, and only then
// removes the stored credentials via Connector.Disconnect.
func (s *Service) Disconnect(ctx context.Context, target, account string) (*DisconnectSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	normTarget := normalizeTarget(target)
	connector, ok := s.connector(normTarget)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTarget, strings.TrimSpace(target))
	}

	normKey, err := connector.NormalizeAccount(Request{
		Target:        normTarget,
		Account:       account,
		ForDisconnect: true,
	})
	if err != nil {
		return nil, err
	}

	key := flowKey{target: normTarget, account: normKey}
	unlockKey, err := s.acquireKeyLock(ctx, key)
	if err != nil {
		return nil, err
	}
	defer unlockKey()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := s.cancelAndAwaitKeyFlow(ctx, key, 0); err != nil {
		return nil, err
	}

	disconnectAccount := displayFlowAccount(account, normKey)
	summary, err := connector.Disconnect(ctx, disconnectAccount)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		summary = &DisconnectSummary{Target: normTarget, Account: disconnectAccount}
	} else if summary.Target == "" {
		summary.Target = normTarget
	}
	if s.logger != nil {
		s.logger.Info("disconnected target", "target", summary.Target, "account", summary.Account)
	}
	return summary, nil
}

func (s *Service) runFlow(flowCtx context.Context, tf *connectFlow, connector Connector, req Request) {
	defer s.wg.Done()
	defer s.flows.Prune(connectFlowTerminalInfo)
	defer close(tf.done)
	defer func() {
		if cancel := tf.ClearCancel(); cancel != nil {
			cancel()
		}
	}()

	emit := func(state, msg string) {
		emitted := false
		tf.WithLock(func(snap *FlowSnapshot, _ *error, _ *func(), updatedAt *time.Time) {
			if isTerminalState(snap.State) || (snap.State == StateCommitting && state != StateCommitting) {
				return
			}
			if state != "" {
				snap.State = state
			}
			snap.Message = msg
			*updatedAt = s.now().UTC()
			emitted = true
		})

		if emitted && req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: state, Message: msg})
		}
	}

	commit := func(fn func(writeCtx context.Context) error) error {
		var abortErr error
		tf.WithLock(func(snap *FlowSnapshot, te *error, _ *func(), updatedAt *time.Time) {
			switch snap.State {
			case StateCanceled:
				err := *te
				if err == nil {
					err = context.Canceled
				}
				abortErr = err
				return
			case StateExpired:
				err := *te
				if err == nil {
					err = context.DeadlineExceeded
				}
				abortErr = err
				return
			}
			if ctxErr := flowCtx.Err(); ctxErr != nil {
				if errors.Is(ctxErr, context.DeadlineExceeded) {
					snap.State = StateExpired
				} else {
					snap.State = StateCanceled
				}
				*te = ctxErr
				snap.Error = ctxErr.Error()
				*updatedAt = s.now().UTC()
				abortErr = ctxErr
				return
			}
			snap.State = StateCommitting
			snap.Message = "Saving credentials..."
			*updatedAt = s.now().UTC()
		})
		if abortErr != nil {
			return abortErr
		}

		if req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: StateCommitting, Message: "Saving credentials..."})
		}

		writeCtx, writeCancel := context.WithTimeout(context.Background(), commitWriteTimeout)
		defer writeCancel()
		return fn(writeCtx)
	}

	summary, err := connector.Connect(flowCtx, req, emit, commit)
	now := s.now().UTC()

	if err == nil {
		tf.WithLock(func(snap *FlowSnapshot, te *error, _ *func(), updatedAt *time.Time) {
			snap.State = StateCompleted
			snap.Message = "Connected"
			snap.Connection = cloneSummary(summary)
			snap.Error = ""
			*te = nil
			*updatedAt = now
		})
		if req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: StateCompleted, Message: "Connected"})
		}
		return
	}

	tf.WithLock(func(snap *FlowSnapshot, te *error, _ *func(), updatedAt *time.Time) {
		if snap.State != StateCanceled && snap.State != StateExpired {
			switch {
			case snap.State == StateCommitting:
				snap.State = StateFailed
			case errors.Is(err, context.DeadlineExceeded) || errors.Is(flowCtx.Err(), context.DeadlineExceeded):
				snap.State = StateExpired
				if !errors.Is(err, context.DeadlineExceeded) {
					err = context.DeadlineExceeded
				}
			case errors.Is(err, context.Canceled) || errors.Is(flowCtx.Err(), context.Canceled):
				snap.State = StateCanceled
			default:
				snap.State = StateFailed
			}
			*te = err
			snap.Error = err.Error()
			*updatedAt = now
		}
	})
}

func (s *Service) cancelAndAwaitKeyFlow(ctx context.Context, key flowKey, maxWait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	existing, ok := s.flows.Find(func(tf *connectFlow) bool {
		return tf.key == key && !isFlowDone(tf)
	})
	if !ok {
		return nil
	}

	state := existing.Snapshot(nil).State
	if state == StateCommitting {
		return ErrFlowCommitting
	}
	if !isTerminalState(state) {
		if err := s.cancelTrackedFlow(existing, context.Canceled); err != nil {
			if existing.Snapshot(nil).State == StateCommitting {
				return ErrFlowCommitting
			}
		}
	}

	if maxWait > 0 {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		select {
		case <-existing.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("%w: previous %s connect flow did not exit within %s", ErrFlowStillStopping, key.target, maxWait)
		}
	}

	select {
	case <-existing.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) cancelTrackedFlow(tf *connectFlow, cause error) error {
	if cause == nil {
		cause = context.Canceled
	}
	canceled := tf.Cancel(s.now().UTC(), cause, func(snap *FlowSnapshot, cause error) bool {
		if snap.State == StateCommitting || isTerminalState(snap.State) {
			return false
		}
		if errors.Is(cause, context.DeadlineExceeded) {
			snap.State = StateExpired
		} else {
			snap.State = StateCanceled
		}
		snap.Error = cause.Error()
		return true
	})
	if !canceled {
		return ErrFlowNotCancellable
	}
	return nil
}

func (s *Service) connector(target string) (Connector, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.connectors[target]
	return c, ok
}

func (s *Service) acquireKeyLock(ctx context.Context, key flowKey) (func(), error) {
	s.mu.Lock()
	sem, ok := s.keyLocks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		s.keyLocks[key] = sem
	}
	s.mu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func isFlowDone(tf *connectFlow) bool {
	select {
	case <-tf.done:
		return true
	default:
		return false
	}
}

func isTerminalState(state string) bool {
	switch state {
	case StateCompleted, StateFailed, StateCanceled, StateExpired:
		return true
	default:
		return false
	}
}

func normalizeTarget(target string) string {
	return strings.ToLower(strings.TrimSpace(target))
}

func displayFlowAccount(rawAccount, normalizedKey string) string {
	if strings.HasPrefix(normalizedKey, "file:") {
		return strings.TrimSpace(rawAccount)
	}
	return normalizedKey
}

func cloneSummary(in *ConnectionSummary) *ConnectionSummary {
	if in == nil {
		return nil
	}
	cp := *in
	if len(in.Details) > 0 {
		cp.Details = make(map[string]any, len(in.Details))
		for k, v := range in.Details {
			cp.Details[k] = v
		}
	}
	return &cp
}
