package dto

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestErrorConstructors(t *testing.T) {
	assert.Equal(t, APIError{Code: ErrCodeBadGateway, Message: "upstream error"}, BadGatewayError("upstream error"))
	assert.Equal(t, APIError{Code: ErrCodeServiceUnavailable, Message: "not configured"}, ServiceUnavailableError("not configured"))

	authErr := MonarchAuthFailedError("")
	assert.Equal(t, ErrCodeMonarchAuthFailed, authErr.Code)
	assert.NotEmpty(t, authErr.Message)

	customAuth := MonarchAuthFailedError("cookie expired")
	assert.Equal(t, APIError{Code: ErrCodeMonarchAuthFailed, Message: "cookie expired"}, customAuth)

	defaultNotOpen := UnmatchedNotOpenError("")
	assert.Equal(t, ErrCodeUnmatchedNotOpen, defaultNotOpen.Code)
	assert.NotEmpty(t, defaultNotOpen.Message)

	customNotOpen := UnmatchedNotOpenError("already dismissed")
	assert.Equal(t, APIError{Code: ErrCodeUnmatchedNotOpen, Message: "already dismissed"}, customNotOpen)

	defaultConflict := UndoConflictError("")
	assert.Equal(t, ErrCodeUndoConflict, defaultConflict.Code)
	assert.NotEmpty(t, defaultConflict.Message)
	assert.Equal(t, APIError{Code: ErrCodeUndoConflict, Message: "locked by walmart"}, UndoConflictError("locked by walmart"))

	defaultNotRevertible := OrderNotRevertibleError("")
	assert.Equal(t, ErrCodeOrderNotRevertible, defaultNotRevertible.Code)
	assert.NotEmpty(t, defaultNotRevertible.Message)
	assert.Equal(t, APIError{Code: ErrCodeOrderNotRevertible, Message: "dry-run order"}, OrderNotRevertibleError("dry-run order"))

	defaultAlreadyReverted := OrderAlreadyRevertedError("")
	assert.Equal(t, ErrCodeOrderAlreadyReverted, defaultAlreadyReverted.Code)
	assert.NotEmpty(t, defaultAlreadyReverted.Message)
	assert.Equal(t, APIError{Code: ErrCodeOrderAlreadyReverted, Message: "reverted earlier"}, OrderAlreadyRevertedError("reverted earlier"))
}
