package oauth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultCallbackPath = "/auth/callback"
	defaultTimeout      = 5 * time.Minute
)

// OAuthError represents an authorization error returned by the OAuth provider
// on the loopback redirect query string.
type OAuthError struct {
	Code        string
	Description string
}

func (e *OAuthError) Error() string {
	if e == nil {
		return ""
	}
	if e.Description != "" {
		return fmt.Sprintf("oauth error %s: %s", e.Code, e.Description)
	}
	return fmt.Sprintf("oauth error: %s", e.Code)
}

// CallbackConfig configures the local 127.0.0.1 OAuth callback listener.
type CallbackConfig struct {
	CallbackPath        string
	Timeout             time.Duration
	SuccessHTML         string
	ErrorHTML           string
	ExpectedState       string
	AllowStatelessError bool
}

// CallbackResult holds the validated authorization code and query parameters.
type CallbackResult struct {
	Code     string
	State    string
	ClientID string
	RawQuery url.Values
}

type waitOutcome struct {
	result CallbackResult
	err    error
}

// LoopbackListener serves a one-shot HTTP callback strictly on 127.0.0.1:<port>.
type LoopbackListener struct {
	cfg          CallbackConfig
	listener     net.Listener
	server       *http.Server
	resCh        chan waitOutcome
	once         sync.Once
	waitMu       sync.Mutex
	waited       bool
	shutdownOnce sync.Once
	shutdownErr  error
}

// StartLoopback binds a loopback TCP listener on 127.0.0.1:0 and starts
// serving the configured callback path.
func StartLoopback(_ context.Context, cfg CallbackConfig) (*LoopbackListener, error) {
	path := strings.TrimSpace(cfg.CallbackPath)
	if path == "" {
		path = defaultCallbackPath
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return nil, fmt.Errorf("callback path %q cannot contain dot segments", path)
		}
	}
	cfg.CallbackPath = path
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1: %w", err)
	}

	ll := &LoopbackListener{
		cfg:      cfg,
		listener: ln,
		resCh:    make(chan waitOutcome, 1),
	}

	ll.server = &http.Server{
		Handler:           http.HandlerFunc(ll.handleCallback),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	go func() {
		if serveErr := ll.server.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			ll.deliver(waitOutcome{err: fmt.Errorf("loopback server error: %w", serveErr)})
		}
	}()

	return ll, nil
}

// RedirectURI returns the full loopback redirect URI (http://127.0.0.1:<port><CallbackPath>).
func (l *LoopbackListener) RedirectURI() string {
	return (&url.URL{
		Scheme: "http",
		Host:   l.listener.Addr().String(),
		Path:   l.cfg.CallbackPath,
	}).String()
}

// Wait blocks until a valid callback or OAuth error arrives, the configured
// timeout elapses, or ctx is canceled. Wait may only be called once.
func (l *LoopbackListener) Wait(ctx context.Context) (CallbackResult, error) {
	l.waitMu.Lock()
	if l.waited {
		l.waitMu.Unlock()
		return CallbackResult{}, errors.New("oauth loopback Wait may only be called once")
	}
	l.waited = true
	l.waitMu.Unlock()

	timer := time.NewTimer(l.cfg.Timeout)
	defer timer.Stop()
	defer func() { _ = l.Close() }()

	select {
	case out := <-l.resCh:
		return out.result, out.err
	case <-timer.C:
		return CallbackResult{}, fmt.Errorf("oauth callback timed out after %s: %w", l.cfg.Timeout, context.DeadlineExceeded)
	case <-ctx.Done():
		return CallbackResult{}, ctx.Err()
	}
}

// Close shuts down the HTTP callback server and waits until shutdown finishes.
func (l *LoopbackListener) Close() error {
	l.deliver(waitOutcome{err: net.ErrClosed})

	l.shutdownOnce.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := l.server.Shutdown(shutdownCtx)
		if err != nil {
			_ = l.server.Close()
		}
		_ = l.listener.Close()
		l.shutdownErr = err
	})
	return l.shutdownErr
}

func (l *LoopbackListener) deliver(out waitOutcome) bool {
	claimed := false
	l.once.Do(func() {
		claimed = true
		l.resCh <- out
	})
	return claimed
}

func (l *LoopbackListener) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != l.cfg.CallbackPath {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")

	q, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil {
		l.writeErrorHTML(w, "Invalid OAuth callback query; please restart sign-in.")
		return
	}

	for _, param := range []string{"code", "state", "error", "error_description", "client_id"} {
		if len(q[param]) > 1 {
			l.writeErrorHTML(w, "Duplicate OAuth callback parameter; please restart sign-in.")
			return
		}
	}

	state := q.Get("state")

	if errCode := sanitizeControlChars(strings.TrimSpace(q.Get("error"))); errCode != "" {
		if l.cfg.ExpectedState != "" {
			stateMatches := subtle.ConstantTimeCompare([]byte(state), []byte(l.cfg.ExpectedState)) == 1
			if !stateMatches && (!l.cfg.AllowStatelessError || state != "") {
				l.writeErrorHTML(w, "OAuth state mismatch; please restart sign-in.")
				return
			}
		}
		desc := sanitizeControlChars(strings.TrimSpace(q.Get("error_description")))
		oauthErr := &OAuthError{Code: errCode, Description: desc}
		if !l.deliver(waitOutcome{err: oauthErr}) {
			l.writeConflictHTML(w)
			return
		}
		l.writeErrorHTML(w, oauthErr.Error())
		return
	}

	if l.cfg.ExpectedState != "" {
		if subtle.ConstantTimeCompare([]byte(state), []byte(l.cfg.ExpectedState)) != 1 {
			l.writeErrorHTML(w, "OAuth state mismatch; please restart sign-in.")
			return
		}
	}

	code := q.Get("code")
	if code == "" {
		msg := "Missing authorization code in callback."
		if !l.deliver(waitOutcome{err: errors.New("oauth callback missing authorization code")}) {
			l.writeConflictHTML(w)
			return
		}
		l.writeErrorHTML(w, msg)
		return
	}

	if !l.deliver(waitOutcome{
		result: CallbackResult{
			Code:     code,
			State:    state,
			ClientID: strings.TrimSpace(q.Get("client_id")),
			RawQuery: q,
		},
	}) {
		l.writeConflictHTML(w)
		return
	}

	w.WriteHeader(http.StatusOK)
	if l.cfg.SuccessHTML != "" {
		_, _ = fmt.Fprint(w, l.cfg.SuccessHTML)
	} else {
		_, _ = fmt.Fprint(w, "<!doctype html><html><body><h1>Authorization response received</h1><p>You can close this window and return to Itemize to finish sign-in.</p></body></html>")
	}
}

func (l *LoopbackListener) writeConflictHTML(w http.ResponseWriter) {
	w.WriteHeader(http.StatusConflict)
	_, _ = fmt.Fprint(
		w,
		"<!doctype html><html><body><h1>Sign-in already handled</h1><p>This authorization session has already completed or been canceled. You can close this window.</p></body></html>",
	)
}

func (l *LoopbackListener) writeErrorHTML(w http.ResponseWriter, msg string) {
	w.WriteHeader(http.StatusBadRequest)
	escaped := html.EscapeString(msg)
	if l.cfg.ErrorHTML != "" {
		if strings.Contains(l.cfg.ErrorHTML, "%s") {
			_, _ = fmt.Fprint(w, strings.ReplaceAll(l.cfg.ErrorHTML, "%s", escaped))
			return
		}
		_, _ = fmt.Fprint(w, l.cfg.ErrorHTML)
		return
	}
	_, _ = fmt.Fprintf(
		w,
		"<!doctype html><html><body><h1>Authentication failed</h1><p>%s</p></body></html>",
		escaped,
	)
}

func sanitizeControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
