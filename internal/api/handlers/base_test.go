package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/eshaffer321/itemize/internal/api/handlers"
)

func TestParseBoolParam(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		defaultVal bool
		want       bool
	}{
		{"empty uses true default", "", true, true},
		{"empty uses false default", "", false, false},
		{"true", "?flag=true", false, true},
		{"false", "?flag=false", true, false},
		{"1", "?flag=1", false, true},
		{"0", "?flag=0", true, false},
		{"TRUE uppercase", "?flag=TRUE", false, true},
		{"FALSE uppercase", "?flag=FALSE", true, false},
		{"t shorthand", "?flag=t", false, true},
		{"f shorthand", "?flag=f", true, false},
		{"trimmed whitespace", "?flag=%20false%20", true, false},
		{"garbage preserves true default", "?flag=garbage", true, true},
		{"garbage preserves false default", "?flag=garbage", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test"+tc.query, nil)
			got := handlers.ParseBoolParam(req, "flag", tc.defaultVal)
			assert.Equal(t, tc.want, got)
		})
	}
}
