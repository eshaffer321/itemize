// Package browserauth drives a user's installed Chromium-family browser over
// Chrome's --remote-debugging-pipe (FD 3/4 NUL-delimited JSON-RPC) without TCP
// debug ports, Playwright, Node.js, --enable-automation, or Runtime.enable.
package browserauth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxCDPMessageBytes caps any single NUL-delimited CDP pipe frame so a
	// misbehaving peer cannot cause unbounded memory growth.
	maxCDPMessageBytes = 64 << 20 // 64 MiB
)

// ErrFrameTooLarge indicates a CDP pipe message exceeded maxCDPMessageBytes.
var ErrFrameTooLarge = errors.New("CDP pipe message exceeds maximum size")

// ErrTransportClosed indicates the CDP debugging pipe permanently closed due to
// a non-EOF transport error (such as ErrFrameTooLarge) while the browser may
// still be running.
var ErrTransportClosed = errors.New("CDP debugging pipe closed")

// CDPError represents a protocol-level JSON-RPC error returned by Chromium.
type CDPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *CDPError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("CDP error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("CDP error %d: %s", e.Code, e.Message)
}

// BrowserVersion holds the Browser.getVersion response fields.
type BrowserVersion struct {
	ProtocolVersion string `json:"protocolVersion"`
	Product         string `json:"product"`
	Revision        string `json:"revision"`
	UserAgent       string `json:"userAgent"`
	JSVersion       string `json:"jsVersion"`
}

// TargetInfo describes an open browser target from Target.getTargets.
type TargetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	Attached         bool   `json:"attached"`
	BrowserContextID string `json:"browserContextId,omitempty"`
}

// Cookie represents a browser cookie returned by Storage.getCookies or Network.getAllCookies.
type Cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	Size     int     `json:"size,omitempty"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	Session  bool    `json:"session"`
	SameSite string  `json:"sameSite,omitempty"`
}

// DOMStorageEntry represents a key/value entry read from a target's
// localStorage or sessionStorage via DOMStorage.getDOMStorageItems.
type DOMStorageEntry struct {
	Key   string
	Value string
}

type cdpRequest struct {
	ID        int64  `json:"id"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

type cdpEnvelope struct {
	ID     *int64          `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *CDPError       `json:"error,omitempty"`
}

type cdpResponse struct {
	Result json.RawMessage
	Error  *CDPError
	Err    error
}

// CDPClient multiplexes JSON-RPC calls over a NUL-delimited
// --remote-debugging-pipe pair.
type CDPClient struct {
	r        io.ReadCloser
	w        io.WriteCloser
	maxBytes int

	writeSem chan struct{}

	mu       sync.Mutex
	pending  map[int64]chan cdpResponse
	closed   bool
	closeErr error

	nextID    atomic.Int64
	done      chan struct{}
	closeOnce sync.Once
}

// NewCDPClient starts a pipe-framed CDP client reading from r and writing to w.
func NewCDPClient(r io.ReadCloser, w io.WriteCloser) *CDPClient {
	return newCDPClientWithLimit(r, w, maxCDPMessageBytes)
}

func newCDPClientWithLimit(r io.ReadCloser, w io.WriteCloser, maxBytes int) *CDPClient {
	if maxBytes <= 0 {
		maxBytes = maxCDPMessageBytes
	}
	c := &CDPClient{
		r:        r,
		w:        w,
		maxBytes: maxBytes,
		writeSem: make(chan struct{}, 1),
		pending:  make(map[int64]chan cdpResponse),
		done:     make(chan struct{}),
	}
	c.writeSem <- struct{}{}
	go c.readLoop()
	return c
}

// Done is closed when the pipe reader exits.
func (c *CDPClient) Done() <-chan struct{} {
	return c.done
}

// Call invokes a browser-level CDP method (without a target session).
func (c *CDPClient) Call(ctx context.Context, method string, params, result any) error {
	return c.CallSession(ctx, "", method, params, result)
}

// CallSession invokes a CDP method, optionally scoped to a flattened target sessionID.
func (c *CDPClient) CallSession(ctx context.Context, sessionID, method string, params, result any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	id := c.nextID.Add(1)
	payload, err := json.Marshal(cdpRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		return fmt.Errorf("encode CDP request %s: %w", method, err)
	}
	payload = append(payload, 0x00)

	respCh := make(chan cdpResponse, 1)
	c.mu.Lock()
	if c.closed {
		closeErr := c.effectiveCloseErrLocked()
		c.mu.Unlock()
		return closeErr
	}
	c.pending[id] = respCh
	c.mu.Unlock()

	if err := c.writeFrame(ctx, payload); err != nil {
		c.removePending(id)
		return fmt.Errorf("write CDP request %s: %w", method, err)
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return c.effectiveCloseErr()
		}
		if resp.Err != nil {
			return resp.Err
		}
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("decode CDP response %s: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	}
}

// BrowserVersion fetches browser product/version and User-Agent metadata.
func (c *CDPClient) BrowserVersion(ctx context.Context) (BrowserVersion, error) {
	var ver BrowserVersion
	if err := c.Call(ctx, "Browser.getVersion", nil, &ver); err != nil {
		return BrowserVersion{}, err
	}
	return ver, nil
}

// CloseBrowser sends a graceful Browser.close command over the debugging pipe.
func (c *CDPClient) CloseBrowser(ctx context.Context) error {
	return c.Call(ctx, "Browser.close", nil, nil)
}

// GetTargets lists currently open targets via browser-level Target.getTargets.
func (c *CDPClient) GetTargets(ctx context.Context) ([]TargetInfo, error) {
	var out struct {
		TargetInfos []TargetInfo `json:"targetInfos"`
	}
	if err := c.Call(ctx, "Target.getTargets", nil, &out); err != nil {
		return nil, err
	}
	return out.TargetInfos, nil
}

// AttachToTarget attaches to a target with optional flattened session routing,
// returning the sessionId for subsequent CallSession invocations.
func (c *CDPClient) AttachToTarget(ctx context.Context, targetID string, flatten bool) (string, error) {
	var out struct {
		SessionID string `json:"sessionId"`
	}
	err := c.Call(ctx, "Target.attachToTarget", struct {
		TargetID string `json:"targetId"`
		Flatten  bool   `json:"flatten"`
	}{
		TargetID: targetID,
		Flatten:  flatten,
	}, &out)
	if err != nil {
		return "", err
	}
	return out.SessionID, nil
}

// GetCookies retrieves browser cookies via browser-level Storage.getCookies
// without attaching to pages or enabling Runtime. If Storage.getCookies is
// rejected by an older/custom Chromium target, it falls back to flattened
// Target.attachToTarget + Network.getAllCookies on a page target.
func (c *CDPClient) GetCookies(ctx context.Context) ([]Cookie, error) {
	var out struct {
		Cookies []Cookie `json:"cookies"`
	}
	err := c.Call(ctx, "Storage.getCookies", nil, &out)
	if err == nil {
		return out.Cookies, nil
	}
	var cdpErr *CDPError
	if !errors.As(err, &cdpErr) {
		return nil, err
	}

	targets, tErr := c.GetTargets(ctx)
	if tErr != nil {
		return nil, err
	}
	for _, tgt := range targets {
		if tgt.Type != "page" || tgt.TargetID == "" {
			continue
		}
		sid, aErr := c.AttachToTarget(ctx, tgt.TargetID, true)
		if aErr != nil || sid == "" {
			continue
		}
		var netOut struct {
			Cookies []Cookie `json:"cookies"`
		}
		nErr := c.CallSession(ctx, sid, "Network.getAllCookies", nil, &netOut)
		_ = c.Call(ctx, "Target.detachFromTarget", struct {
			SessionID string `json:"sessionId"`
		}{SessionID: sid}, nil)
		if nErr == nil {
			return netOut.Cookies, nil
		}
	}
	return nil, err
}

// GetDOMStorageItems attaches to targetID with flattened session routing,
// enables DOMStorage (never Runtime or Network), reads all key/value items for
// (securityOrigin, isLocalStorage), and always detaches before returning.
func (c *CDPClient) GetDOMStorageItems(
	ctx context.Context,
	targetID, securityOrigin string,
	isLocalStorage bool,
) (entries []DOMStorageEntry, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if targetID == "" {
		return nil, errors.New("targetID is required for DOMStorage.getDOMStorageItems")
	}
	if securityOrigin == "" {
		return nil, errors.New("securityOrigin is required for DOMStorage.getDOMStorageItems")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Give Target.attachToTarget bounded time independent of caller cancellation
	// so a cancel racing with attach still resolves sessionId and detaches cleanly.
	attachCtx, attachCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer attachCancel()
	sid, err := c.AttachToTarget(attachCtx, targetID, true)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if sid == "" {
		return nil, errors.New("Target.attachToTarget returned empty sessionId")
	}
	defer func() {
		detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		detachErr := c.Call(detachCtx, "Target.detachFromTarget", struct {
			SessionID string `json:"sessionId"`
		}{SessionID: sid}, nil)
		if retErr == nil && detachErr != nil && !isIgnorableDetachErr(detachErr) {
			entries = nil
			retErr = fmt.Errorf("detach target after DOMStorage read: %w", detachErr)
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.CallSession(ctx, sid, "DOMStorage.enable", nil, nil); err != nil {
		return nil, err
	}

	var out struct {
		Entries [][]string `json:"entries"`
	}
	err = c.CallSession(ctx, sid, "DOMStorage.getDOMStorageItems", struct {
		StorageID struct {
			SecurityOrigin string `json:"securityOrigin"`
			IsLocalStorage bool   `json:"isLocalStorage"`
		} `json:"storageId"`
	}{
		StorageID: struct {
			SecurityOrigin string `json:"securityOrigin"`
			IsLocalStorage bool   `json:"isLocalStorage"`
		}{
			SecurityOrigin: securityOrigin,
			IsLocalStorage: isLocalStorage,
		},
	}, &out)
	if err != nil {
		return nil, err
	}

	entries = make([]DOMStorageEntry, 0, len(out.Entries))
	for _, pair := range out.Entries {
		if len(pair) != 2 {
			continue
		}
		entries = append(entries, DOMStorageEntry{
			Key:   pair[0],
			Value: pair[1],
		})
	}
	return entries, nil
}

func isIgnorableDetachErr(err error) bool {
	if errors.Is(err, ErrBrowserClosed) || errors.Is(err, ErrTransportClosed) {
		return true
	}
	var cdpErr *CDPError
	if errors.As(err, &cdpErr) {
		// -32000 / -32001 cover target/session already closed or not found in Chromium CDP.
		// Chromium's Target.detachFromTarget can also return -32602 ("No session with given id")
		// when the target closes right after a storage read completes.
		if cdpErr.Code == -32000 || cdpErr.Code == -32001 {
			return true
		}
		return cdpErr.Code == -32602 && strings.Contains(strings.ToLower(cdpErr.Message), "no session with given id")
	}
	return false
}

// Close closes the underlying debugging pipes and fails any in-flight calls.
func (c *CDPClient) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.failAllPending(ErrBrowserClosed)
		if c.w != nil {
			if err := c.w.Close(); err != nil && !isClosedPipeErr(err) {
				closeErr = err
			}
		}
		if c.r != nil {
			if err := c.r.Close(); err != nil && !isClosedPipeErr(err) && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (c *CDPClient) writeFrame(ctx context.Context, payload []byte) error {
	select {
	case <-c.writeSem:
	case <-c.done:
		return c.effectiveCloseErr()
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { c.writeSem <- struct{}{} }()

	if c.isClosed() || c.w == nil {
		return c.effectiveCloseErr()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type writeDeadliner interface {
		SetWriteDeadline(time.Time) error
	}
	var (
		stopWatch func() bool
		cbDone    chan struct{}
	)
	if wd, ok := c.w.(writeDeadliner); ok {
		deadlineSupported := true
		if dl, hasDL := ctx.Deadline(); hasDL {
			if err := wd.SetWriteDeadline(dl); err != nil {
				deadlineSupported = false
			}
		} else if err := wd.SetWriteDeadline(time.Time{}); err != nil {
			deadlineSupported = false
		}
		if deadlineSupported {
			cbDone = make(chan struct{})
			stopWatch = context.AfterFunc(ctx, func() {
				defer close(cbDone)
				_ = wd.SetWriteDeadline(time.Now())
			})
			defer func() {
				if !stopWatch() {
					<-cbDone
				}
				_ = wd.SetWriteDeadline(time.Time{})
			}()
		} else {
			cbDone = make(chan struct{})
			stopWatch = context.AfterFunc(ctx, func() {
				defer close(cbDone)
				_ = c.Close()
			})
			defer func() {
				if !stopWatch() {
					<-cbDone
				}
			}()
		}
	} else {
		cbDone = make(chan struct{})
		stopWatch = context.AfterFunc(ctx, func() {
			defer close(cbDone)
			_ = c.Close()
		})
		defer func() {
			if !stopWatch() {
				<-cbDone
			}
		}()
	}

	written := 0
	for len(payload) > 0 {
		n, err := c.w.Write(payload)
		written += n
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// Close the transport when cancellation interrupts a write so a
				// subsequent caller cannot splice onto a partial NUL-delimited frame.
				_ = c.Close()
				return ctxErr
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				// SetWriteDeadline(dl) can fire slightly before context's timer updates ctx.Err().
				_ = c.Close()
				return context.DeadlineExceeded
			}
			if written > 0 {
				_ = c.Close()
			}
			return err
		}
		payload = payload[n:]
	}
	return nil
}

func (c *CDPClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *CDPClient) readLoop() {
	defer close(c.done)

	br := bufio.NewReaderSize(c.r, 64*1024)
	for {
		frame, err := readNullFrame(br, c.maxBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || isClosedPipeErr(err) {
				c.failAllPending(ErrBrowserClosed)
			} else {
				c.failAllPending(fmt.Errorf("%w: %w", ErrTransportClosed, err))
			}
			return
		}
		if len(frame) == 0 {
			continue
		}

		var env cdpEnvelope
		if err := json.Unmarshal(frame, &env); err != nil {
			continue
		}
		if env.ID != nil {
			c.deliverResponse(*env.ID, cdpResponse{
				Result: env.Result,
				Error:  env.Error,
			})
		}
	}
}

func readNullFrame(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, err := br.ReadSlice(0x00)
		if err == nil {
			// Strip trailing NUL delimiter before checking message payload size.
			payloadPart := chunk[:len(chunk)-1]
			if buf.Len()+len(payloadPart) > maxBytes {
				return nil, fmt.Errorf("%w (limit %d bytes)", ErrFrameTooLarge, maxBytes)
			}
			if buf.Len() == 0 {
				out := make([]byte, len(payloadPart))
				copy(out, payloadPart)
				return out, nil
			}
			buf.Write(payloadPart)
			return buf.Bytes(), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if buf.Len()+len(chunk) > maxBytes {
				return nil, fmt.Errorf("%w (limit %d bytes)", ErrFrameTooLarge, maxBytes)
			}
			buf.Write(chunk)
			continue
		}
		if errors.Is(err, io.EOF) && buf.Len() == 0 && len(chunk) == 0 {
			return nil, io.EOF
		}
		return nil, err
	}
}

func (c *CDPClient) deliverResponse(id int64, resp cdpResponse) {
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if ok {
		ch <- resp
	}
}

func (c *CDPClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *CDPClient) failAllPending(err error) {
	if err == nil {
		err = ErrBrowserClosed
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.closeErr = err
	}
	pending := c.pending
	c.pending = make(map[int64]chan cdpResponse)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- cdpResponse{Err: err}
	}
}

func (c *CDPClient) effectiveCloseErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.effectiveCloseErrLocked()
}

func (c *CDPClient) effectiveCloseErrLocked() error {
	if c.closeErr != nil {
		return c.closeErr
	}
	return ErrBrowserClosed
}

func isClosedPipeErr(err error) bool {
	return errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}
