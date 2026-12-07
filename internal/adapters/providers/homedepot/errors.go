package homedepot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"strings"

	hdgo "github.com/keithah/homedepot-go"
)

// ErrorKind classifies a Home Depot failure without carrying any of the
// underlying error text.
type ErrorKind string

const (
	ErrorKindAuth        ErrorKind = "auth"
	ErrorKindRateLimited ErrorKind = "rate_limited"
	ErrorKindAPI         ErrorKind = "api"
	ErrorKindCookieFile  ErrorKind = "cookie_file"
	ErrorKindNetwork     ErrorKind = "network"
	ErrorKindCanceled    ErrorKind = "canceled"
	ErrorKindOther       ErrorKind = "other"
)

// Error is a telemetry-safe Home Depot error. homedepot-go errors can embed
// cookie file paths (which may contain a username) and API response body
// excerpts; Error keeps only the kind and HTTP status so the message is safe
// to print, log, and send to crash reporting.
//
// It deliberately does not unwrap to the original error: error reporters walk
// the Unwrap chain. The one exception is context cancellation, whose text is
// fixed and which callers need to detect with errors.Is.
type Error struct {
	Kind       ErrorKind
	StatusCode int
	msg        string
	ctxErr     error
}

func (e *Error) Error() string { return e.msg }

// Unwrap exposes context.Canceled / context.DeadlineExceeded only.
func (e *Error) Unwrap() error { return e.ctxErr }

// systemic reports whether the failure affects every request (bad auth,
// throttling, network or server outage, cancellation) rather than one order.
func (e *Error) systemic() bool {
	switch e.Kind {
	case ErrorKindAuth, ErrorKindRateLimited, ErrorKindNetwork, ErrorKindCanceled, ErrorKindCookieFile:
		return true
	case ErrorKindAPI:
		return e.StatusCode >= 500
	default:
		return false
	}
}

// SanitizeError converts any error from homedepot-go into an *Error whose
// message contains no response bodies, file paths, or other free-form text.
// It returns nil for nil and passes an existing *Error through unchanged.
func SanitizeError(err error) error {
	if err == nil {
		return nil
	}
	var already *Error
	if errors.As(err, &already) {
		return already
	}

	var authErr *hdgo.AuthError
	var apiErr *hdgo.APIError
	var pathErr *fs.PathError
	var urlErr *url.Error
	var netErr net.Error

	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		ctxErr := context.Canceled
		if errors.Is(err, context.DeadlineExceeded) {
			ctxErr = context.DeadlineExceeded
		}
		return &Error{Kind: ErrorKindCanceled, msg: "home depot request canceled: " + ctxErr.Error(), ctxErr: ctxErr}
	case errors.As(err, &authErr):
		return &Error{
			Kind:       ErrorKindAuth,
			StatusCode: authErr.StatusCode,
			msg:        fmt.Sprintf("home depot auth failed (status %d): cookies expired or need MFA re-login; re-export cookies from a fresh logged-in session", authErr.StatusCode),
		}
	case errors.Is(err, hdgo.ErrRateLimited):
		return &Error{Kind: ErrorKindRateLimited, StatusCode: 429, msg: "home depot API rate-limited the request"}
	case errors.As(err, &apiErr):
		return &Error{
			Kind:       ErrorKindAPI,
			StatusCode: apiErr.StatusCode,
			msg:        fmt.Sprintf("home depot API returned status %d", apiErr.StatusCode),
		}
	case errors.Is(err, hdgo.ErrMissingCustomerCookie):
		return &Error{Kind: ErrorKindCookieFile, msg: "home depot cookie file has no THD_CUSTOMER cookie; export cookies while logged in to homedepot.com"}
	case errors.Is(err, hdgo.ErrEmptyCookieFile):
		return &Error{Kind: ErrorKindCookieFile, msg: "home depot cookie file is empty; re-export cookies while logged in to homedepot.com"}
	case errors.As(err, &pathErr):
		if errors.Is(err, fs.ErrNotExist) {
			return &Error{Kind: ErrorKindCookieFile, msg: "home depot cookie file not found; export cookies to ~/.homedepot-api/cookies.json or set HOMEDEPOT_COOKIE_FILE"}
		}
		return &Error{Kind: ErrorKindCookieFile, msg: "home depot cookie file could not be read; check its permissions"}
	case isCookieDecodeError(err):
		return &Error{Kind: ErrorKindCookieFile, msg: "home depot cookie file is invalid; re-export cookies while logged in to homedepot.com"}
	case errors.As(err, &urlErr), errors.As(err, &netErr):
		return &Error{Kind: ErrorKindNetwork, msg: "home depot request failed: network error"}
	default:
		return &Error{Kind: ErrorKindOther, msg: "home depot request failed"}
	}
}

// isCookieDecodeError matches the fixed prefixes homedepot-go uses when the
// cookie jar or THD_CUSTOMER payload cannot be parsed. Only the prefix is
// inspected; none of the text is copied into the sanitized message.
func isCookieDecodeError(err error) bool {
	msg := err.Error()
	for _, prefix := range []string{"parse cookies", "decode THD_CUSTOMER", "parse THD_CUSTOMER", "THD_CUSTOMER payload", "resolve home dir"} {
		if strings.HasPrefix(msg, prefix) || strings.Contains(msg, ": "+prefix) {
			return true
		}
	}
	return false
}
