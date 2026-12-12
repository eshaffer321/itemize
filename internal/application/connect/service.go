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

	DefaultFlowTimeout      = 5 * time.Minute
	maxConcurrentFlows      = 4
	maxTrackedTerminalFlows = 64
	commitWriteTimeout      = 30 * time.Second
	defaultReplaceWait      = 3 * time.Second
)

var (
	ErrUnknownTarget      = errors.New("unknown connect target")
	ErrFlowNotFound       = errors.New("connect flow not found")
	ErrFlowNotCancellable = errors.New("connect flow is not cancellable")
	ErrFlowCommitting     = errors.New("connect flow for this target is already committing")
	ErrTooManyFlows       = errors.New("too many concurrent connect flows")
	ErrPasteUnsupported   = errors.New("target does not support -paste")
	ErrAccountUnsupported = errors.New("target does not support -account")
	ErrAccountRequired    = errors.New("target requires -account")
	ErrNotConnected       = errors.New("target is not connected")
)

// Request configures a single guided connect flow.
type Request struct {
	Target         string
	Account        string        // normalized via Connector.NormalizeAccount; validated via targets.IsValidAccountName
	BrowserPath    string        // CLI-only; NEVER exposed in HTTP DTOs
	ProfileDir     string        // CLI-only (amazon -import-browser-profile); NEVER exposed in HTTP DTOs
	CookieFile     string        // CLI-only (amazon -cookie-file); NEVER exposed in HTTP DTOs
	Headless       bool          // CLI-only (amazon -import-browser-profile -headless)
	PasteInput     string        // non-empty => skip browser and parse pasted Cookie/cURL
	SkipValidation bool          // CLI-only (legacy amazon -skip-auth-check)
	ForDisconnect  bool          // internal: set by Service.Disconnect so NormalizeAccount matches Disconnect target
	Timeout        time.Duration // default 5m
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

// Connector implements target-specific login harvesting, validation, and disconnect.
type Connector interface {
	Descriptor() TargetDescriptor
	NormalizeAccount(req Request) (string, error)
	Status(ctx context.Context) (TargetStatus, error)
	Connect(ctx context.Context, req Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error)
	Disconnect(ctx context.Context, account string) error
}

type flowKey struct {
	target  string
	account string
}

type trackedFlow struct {
	key  flowKey
	done chan struct{}

	mu        sync.Mutex
	snapshot  FlowSnapshot
	cancel    context.CancelFunc
	termErr   error
	updatedAt time.Time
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
	flows        map[string]*trackedFlow
	keyLocks     map[flowKey]*sync.Mutex

	wg sync.WaitGroup
}

// NewService creates a connect Service with no registered connectors.
func NewService(logger *slog.Logger) *Service {
	return &Service{
		logger:      logger,
		replaceWait: defaultReplaceWait,
		now:         time.Now,
		connectors:  make(map[string]Connector),
		flows:       make(map[string]*trackedFlow),
		keyLocks:    make(map[flowKey]*sync.Mutex),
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

// Targets returns descriptors and live statuses for all registered targets in sorted order.
func (s *Service) Targets(ctx context.Context) []TargetDescriptor {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.RLock()
	names := make([]string, 0, len(s.connectors))
	for name := range s.connectors {
		names = append(names, name)
	}
	sort.Strings(names)
	list := make([]Connector, 0, len(names))
	for _, name := range names {
		list = append(list, s.connectors[name])
	}
	s.mu.RUnlock()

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

	key := flowKey{target: target, account: normKey}
	keyLock := s.keyLockFor(key)
	keyLock.Lock()
	defer keyLock.Unlock()

	if err := ctx.Err(); err != nil {
		return FlowSnapshot{}, err
	}

	if err := s.cancelAndAwaitKeyFlow(ctx, key, s.replaceWait); err != nil {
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
	tf := &trackedFlow{
		key:       key,
		done:      make(chan struct{}),
		snapshot:  initialSnap,
		cancel:    flowCancel,
		updatedAt: now,
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		flowCancel()
		return FlowSnapshot{}, context.Canceled
	}
	if s.countActiveFlowsLocked() >= maxConcurrentFlows {
		s.mu.Unlock()
		flowCancel()
		return FlowSnapshot{}, ErrTooManyFlows
	}
	s.flows[flowID] = tf
	s.pruneTerminalFlowsLocked()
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
	tf, ok := s.flow(flowID)
	if !ok {
		return nil, ErrFlowNotFound
	}

	select {
	case <-tf.done:
	default:
		select {
		case <-tf.done:
		case <-ctx.Done():
			tf.mu.Lock()
			state := tf.snapshot.State
			tf.mu.Unlock()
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

	tf.mu.Lock()
	defer tf.mu.Unlock()
	if tf.snapshot.State == StateCompleted {
		return cloneSummary(tf.snapshot.Connection), nil
	}
	if tf.termErr != nil {
		return nil, tf.termErr
	}
	if tf.snapshot.State == StateCanceled {
		return nil, context.Canceled
	}
	if tf.snapshot.State == StateExpired {
		return nil, context.DeadlineExceeded
	}
	return nil, errors.New(tf.snapshot.Error)
}

// FlowStatus returns a point-in-time snapshot of flowID.
func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error) {
	tf, ok := s.flow(flowID)
	if !ok {
		return FlowSnapshot{}, ErrFlowNotFound
	}
	tf.mu.Lock()
	defer tf.mu.Unlock()
	snap := tf.snapshot
	snap.Connection = cloneSummary(snap.Connection)
	return snap, nil
}

// CancelFlow cancels an active, non-committing flow by ID.
func (s *Service) CancelFlow(flowID string) error {
	tf, ok := s.flow(flowID)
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
	active := make([]*trackedFlow, 0, len(s.flows))
	for _, tf := range s.flows {
		active = append(active, tf)
	}
	s.mu.Unlock()

	for _, tf := range active {
		_ = s.cancelTrackedFlow(tf, context.Canceled)
	}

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
func (s *Service) Disconnect(ctx context.Context, target, account string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	normTarget := normalizeTarget(target)
	connector, ok := s.connector(normTarget)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownTarget, strings.TrimSpace(target))
	}

	normKey, err := connector.NormalizeAccount(Request{
		Target:        normTarget,
		Account:       account,
		ForDisconnect: true,
	})
	if err != nil {
		return err
	}

	key := flowKey{target: normTarget, account: normKey}
	keyLock := s.keyLockFor(key)
	keyLock.Lock()
	defer keyLock.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := s.cancelAndAwaitKeyFlow(ctx, key, 0); err != nil {
		return err
	}

	disconnectAccount := displayFlowAccount(account, normKey)
	if err := connector.Disconnect(ctx, disconnectAccount); err != nil {
		return err
	}
	if s.logger != nil {
		s.logger.Info("disconnected target", "target", normTarget, "account", disconnectAccount)
	}
	return nil
}

func (s *Service) runFlow(flowCtx context.Context, tf *trackedFlow, connector Connector, req Request) {
	defer s.wg.Done()
	defer s.pruneTerminalFlows()
	defer close(tf.done)
	defer func() {
		tf.mu.Lock()
		cancel := tf.cancel
		tf.cancel = nil
		tf.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()

	emit := func(state, msg string) {
		tf.mu.Lock()
		if isTerminalState(tf.snapshot.State) || (tf.snapshot.State == StateCommitting && state != StateCommitting) {
			tf.mu.Unlock()
			return
		}
		if state != "" {
			tf.snapshot.State = state
		}
		tf.snapshot.Message = msg
		tf.updatedAt = s.now().UTC()
		tf.mu.Unlock()

		if req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: state, Message: msg})
		}
	}

	commit := func(fn func(writeCtx context.Context) error) error {
		tf.mu.Lock()
		switch tf.snapshot.State {
		case StateCanceled:
			err := tf.termErr
			if err == nil {
				err = context.Canceled
			}
			tf.mu.Unlock()
			return err
		case StateExpired:
			err := tf.termErr
			if err == nil {
				err = context.DeadlineExceeded
			}
			tf.mu.Unlock()
			return err
		}
		if ctxErr := flowCtx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				tf.snapshot.State = StateExpired
			} else {
				tf.snapshot.State = StateCanceled
			}
			tf.termErr = ctxErr
			tf.snapshot.Error = ctxErr.Error()
			tf.updatedAt = s.now().UTC()
			tf.mu.Unlock()
			return ctxErr
		}
		tf.snapshot.State = StateCommitting
		tf.snapshot.Message = "Saving credentials..."
		tf.updatedAt = s.now().UTC()
		tf.mu.Unlock()

		if req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: StateCommitting, Message: "Saving credentials..."})
		}

		writeCtx, writeCancel := context.WithTimeout(context.Background(), commitWriteTimeout)
		defer writeCancel()
		return fn(writeCtx)
	}

	summary, err := connector.Connect(flowCtx, req, emit, commit)
	now := s.now().UTC()

	tf.mu.Lock()
	if err == nil {
		tf.snapshot.State = StateCompleted
		tf.snapshot.Message = "Connected"
		tf.snapshot.Connection = cloneSummary(summary)
		tf.snapshot.Error = ""
		tf.termErr = nil
		tf.updatedAt = now
		tf.mu.Unlock()
		if req.OnStatus != nil {
			req.OnStatus(StatusEvent{State: StateCompleted, Message: "Connected"})
		}
		return
	}

	if tf.snapshot.State != StateCanceled && tf.snapshot.State != StateExpired {
		switch {
		case tf.snapshot.State == StateCommitting:
			tf.snapshot.State = StateFailed
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(flowCtx.Err(), context.DeadlineExceeded):
			tf.snapshot.State = StateExpired
			if !errors.Is(err, context.DeadlineExceeded) {
				err = context.DeadlineExceeded
			}
		case errors.Is(err, context.Canceled) || errors.Is(flowCtx.Err(), context.Canceled):
			tf.snapshot.State = StateCanceled
		default:
			tf.snapshot.State = StateFailed
		}
		tf.termErr = err
		tf.snapshot.Error = err.Error()
		tf.updatedAt = now
	}
	tf.mu.Unlock()
}

func (s *Service) cancelAndAwaitKeyFlow(ctx context.Context, key flowKey, maxWait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	var existing *trackedFlow
	for _, tf := range s.flows {
		if tf.key != key {
			continue
		}
		if !isFlowDone(tf) {
			existing = tf
			break
		}
	}
	s.mu.RUnlock()

	if existing == nil {
		return nil
	}

	existing.mu.Lock()
	state := existing.snapshot.State
	existing.mu.Unlock()
	if state == StateCommitting {
		return ErrFlowCommitting
	}
	if !isTerminalState(state) {
		if err := s.cancelTrackedFlow(existing, context.Canceled); err != nil {
			existing.mu.Lock()
			state = existing.snapshot.State
			existing.mu.Unlock()
			if state == StateCommitting {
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
			return fmt.Errorf("previous %s connect flow did not exit within %s", key.target, maxWait)
		}
	}

	select {
	case <-existing.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) cancelTrackedFlow(tf *trackedFlow, cause error) error {
	if cause == nil {
		cause = context.Canceled
	}
	tf.mu.Lock()
	if tf.snapshot.State == StateCommitting || isTerminalState(tf.snapshot.State) {
		tf.mu.Unlock()
		return ErrFlowNotCancellable
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		tf.snapshot.State = StateExpired
	} else {
		tf.snapshot.State = StateCanceled
	}
	tf.termErr = cause
	tf.snapshot.Error = cause.Error()
	tf.updatedAt = s.now().UTC()
	cancel := tf.cancel
	tf.cancel = nil
	tf.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *Service) connector(target string) (Connector, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.connectors[target]
	return c, ok
}

func (s *Service) flow(flowID string) (*trackedFlow, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tf, ok := s.flows[strings.TrimSpace(flowID)]
	return tf, ok
}

func (s *Service) keyLockFor(key flowKey) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	mu, ok := s.keyLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.keyLocks[key] = mu
	}
	return mu
}

func (s *Service) countActiveFlowsLocked() int {
	count := 0
	for _, tf := range s.flows {
		if !isFlowDone(tf) {
			count++
		}
	}
	return count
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
		if !isFlowDone(tf) {
			continue
		}
		tf.mu.Lock()
		ts := tf.updatedAt
		tf.mu.Unlock()
		terminal = append(terminal, terminalEntry{id: id, updatedAt: ts})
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

func isFlowDone(tf *trackedFlow) bool {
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
