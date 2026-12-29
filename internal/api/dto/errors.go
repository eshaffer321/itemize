package dto

import (
	"encoding/json"
	"net/http"
)

// APIError represents a structured error response.
// All error responses from the API use this format for consistency.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Common error codes
const (
	ErrCodeNotFound               = "not_found"
	ErrCodeMethodNotAllowed       = "method_not_allowed"
	ErrCodeBadRequest             = "bad_request"
	ErrCodeForbidden              = "forbidden"
	ErrCodeUnauthorized           = "unauthorized"
	ErrCodeConflict               = "conflict"
	ErrCodeUnsupportedMediaType   = "unsupported_media_type"
	ErrCodePayloadTooLarge        = "payload_too_large"
	ErrCodeTooManyRequests        = "too_many_requests"
	ErrCodeInternalError          = "internal_error"
	ErrCodeBadGateway             = "bad_gateway"
	ErrCodeMonarchAuthFailed      = "monarch_auth_failed"
	ErrCodeServiceUnavailable     = "service_unavailable"
	ErrCodeNotConfigured          = "not_configured"
	ErrCodeValidation             = "validation_error"
	ErrCodeLocalServerUnreachable = "local_server_unreachable"
	ErrCodeModelNotFound          = "model_not_found"
	ErrCodeUnmatchedNotOpen       = "unmatched_not_open"
	ErrCodeUndoConflict           = "undo_conflict"
	ErrCodeOrderNotRevertible     = "order_not_revertible"
	ErrCodeOrderAlreadyReverted   = "order_already_reverted"
	ErrCodeProposalNotStaged      = "proposal_not_staged"
	ErrCodeProposalExpired        = "proposal_expired"
	ErrCodeProposalAlreadyApplied = "proposal_already_applied"
	ErrCodeProposalStale          = "proposal_stale"
)

// NewAPIError creates a new APIError with the given code and message.
func NewAPIError(code, message string) APIError {
	return APIError{
		Code:    code,
		Message: message,
	}
}

// NotFoundError creates a not found error response.
func NotFoundError(resource string) APIError {
	return NewAPIError(ErrCodeNotFound, resource+" not found")
}

// MethodNotAllowedError creates a method not allowed error response.
func MethodNotAllowedError(message string) APIError {
	return NewAPIError(ErrCodeMethodNotAllowed, message)
}

// PayloadTooLargeError creates a payload too large error response.
func PayloadTooLargeError(message string) APIError {
	return NewAPIError(ErrCodePayloadTooLarge, message)
}

// BadRequestError creates a bad request error response.
func BadRequestError(message string) APIError {
	return NewAPIError(ErrCodeBadRequest, message)
}

// ForbiddenError creates a forbidden error response.
func ForbiddenError(message string) APIError {
	return NewAPIError(ErrCodeForbidden, message)
}

// UnauthorizedError creates an unauthorized (401) error response.
func UnauthorizedError(message string) APIError {
	return NewAPIError(ErrCodeUnauthorized, message)
}

// ConflictError creates a conflict (409) error response.
func ConflictError(message string) APIError {
	return NewAPIError(ErrCodeConflict, message)
}

// TooManyRequestsError creates a rate-limit / concurrency-cap (429) error response.
func TooManyRequestsError(message string) APIError {
	return NewAPIError(ErrCodeTooManyRequests, message)
}

// UnsupportedMediaTypeError creates an unsupported media type error response.
func UnsupportedMediaTypeError(message string) APIError {
	return NewAPIError(ErrCodeUnsupportedMediaType, message)
}

// InternalError creates an internal server error response.
func InternalError() APIError {
	return NewAPIError(ErrCodeInternalError, "an internal error occurred")
}

// BadGatewayError creates a bad gateway (502) error response for upstream failures.
func BadGatewayError(message string) APIError {
	return NewAPIError(ErrCodeBadGateway, message)
}

// MonarchAuthFailedError creates a bad gateway (502) error response for
// upstream Monarch authentication or expired-session failures. Intentionally
// distinct from 401 Unauthorized (local API bearer auth).
func MonarchAuthFailedError(message string) APIError {
	if message == "" {
		message = "Monarch session expired or rejected; reconnect Monarch and try again"
	}
	return NewAPIError(ErrCodeMonarchAuthFailed, message)
}

// ServiceUnavailableError creates a service unavailable (503) error response.
func ServiceUnavailableError(message string) APIError {
	return NewAPIError(ErrCodeServiceUnavailable, message)
}

// NotConfiguredError creates a 503 error response when a required subsystem
// (such as Monarch or an LLM provider for sync) is not configured yet.
func NotConfiguredError(message string) APIError {
	return NewAPIError(ErrCodeNotConfigured, message)
}

// ValidationError creates a validation error response.
func ValidationError(message string) APIError {
	return NewAPIError(ErrCodeValidation, message)
}

// UnmatchedNotOpenError creates a conflict (409) error response when attempting
// to dismiss an unmatched order that is already dismissed or resolved.
func UnmatchedNotOpenError(message string) APIError {
	if message == "" {
		message = "unmatched order is not open"
	}
	return NewAPIError(ErrCodeUnmatchedNotOpen, message)
}

// UndoConflictError creates a conflict (409) error response when another
// process or in-process undo holds the exclusive database mutation lock.
func UndoConflictError(message string) APIError {
	if message == "" {
		message = "another operation is currently holding the database lock"
	}
	return NewAPIError(ErrCodeUndoConflict, message)
}

// OrderNotRevertibleError creates a conflict (409) error response when an
// order's current status (such as dry-run, failed, or pending) cannot be undone.
func OrderNotRevertibleError(message string) APIError {
	if message == "" {
		message = "order cannot be reverted"
	}
	return NewAPIError(ErrCodeOrderNotRevertible, message)
}

// OrderAlreadyRevertedError creates a conflict (409) error response when an
// order has already been reverted.
func OrderAlreadyRevertedError(message string) APIError {
	if message == "" {
		message = "order has already been reverted"
	}
	return NewAPIError(ErrCodeOrderAlreadyReverted, message)
}

// WriteJSON writes a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// WriteError writes a structured APIError JSON response with the given status code.
func WriteError(w http.ResponseWriter, status int, err APIError) {
	WriteJSON(w, status, err)
}
