package dto

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestErrorConstructors(t *testing.T) {
	assert.Equal(t, APIError{Code: ErrCodeConflict, Message: "lock held"}, ConflictError("lock held"))
	assert.Equal(t, APIError{Code: ErrCodeBadGateway, Message: "upstream error"}, BadGatewayError("upstream error"))
	assert.Equal(t, APIError{Code: ErrCodeServiceUnavailable, Message: "not configured"}, ServiceUnavailableError("not configured"))

	authErr := MonarchAuthFailedError("")
	assert.Equal(t, ErrCodeMonarchAuthFailed, authErr.Code)
	assert.NotEmpty(t, authErr.Message)

	customAuth := MonarchAuthFailedError("cookie expired")
	assert.Equal(t, APIError{Code: ErrCodeMonarchAuthFailed, Message: "cookie expired"}, customAuth)
}
